package manager

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
	"github.com/sirrobot01/decypharr/pkg/manager/grab"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet"
)

func recordPosted(t *testing.T, m *Manager, posted time.Time) {
	t.Helper()
	m.pruneNow = causeNow
	if err := m.usenet.NZBStorage().AddNZB(&storage.NZB{
		ID: "nzb-1", Name: "Show.S01", Status: usenet.NZBStatusCompleted, DatePosted: posted, TotalSize: 64,
		Files: []storage.NZBFile{{
			NzbID: "nzb-1", Name: "a.mkv", Size: 64, SegmentSize: 64, FileType: storage.NZBFileTypeMedia,
			Segments: []storage.NZBSegment{{Number: 1, MessageID: "a@example", Bytes: 64, EndOffset: 63}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

func downloadingNZB(t *testing.T, hash, packKey string, posted time.Time) (*Manager, entryChildCall, *nntpd.Server) {
	t.Helper()
	m, _ := newParseChildCallWith(t, nil, oneFile(0))
	srv := serveUsenet(t, m, nil)
	recordPosted(t, m, posted)
	m.storage = m.queue.storage
	m.entry = NewEntryCache(m)
	m.entries = stoppedManager(t).entries
	m.downloader = &Downloader{manager: m, logger: zerolog.Nop(), seasons: newSeasonParser()}
	entry := &storage.Entry{
		InfoHash: hash, Name: "Show", Protocol: config.ProtocolNZB, Action: config.DownloadActionDownload,
		SavePath: t.TempDir(), SkipMultiSeason: true,
		Files: map[string]*storage.File{"a.mkv": {Name: "a.mkv", Size: 64, InfoHash: hash}},
	}
	entry.AddUsenetProvider(&storage.NZB{ID: "nzb-1"})
	entry.SetActive(usenetProvider, true)
	return m, entryChildCall{
		kind: grab.ChildAction,
		grab: grab.Grab{State: grab.State{Key: hash, PackKey: packKey, NZB: true}, Entry: entry},
	}, srv
}

func TestASeasonDownloadsFromItsPacksNZB(t *testing.T) {
	t.Parallel()
	m, call, srv := downloadingNZB(t, "season-1", "nzb-1", causeNow().Add(-48*time.Hour))
	want := nntpd.Pattern(0, 64)
	srv.AddArticle("<a@example>", nntpd.Encode(want, "a.mkv", 1, 64, 0))

	msg := m.actionChild(t.Context(), call)

	if msg.ev == nil || msg.ev.Kind != grab.EvActionDone {
		t.Fatalf("result = %+v, want the season downloaded", msg.ev)
	}
	got, err := os.ReadFile(filepath.Join(call.grab.Entry.DownloadPath(m.folderNaming()), "a.mkv"))
	if err != nil || string(got) != string(want) {
		t.Fatalf("downloaded %d bytes, %v; want the posted file", len(got), err)
	}
}

func TestADownloadBlamesTheReleaseOnlyOnceThePostIsOld(t *testing.T) {
	t.Parallel()
	const hour = time.Hour
	for name, tc := range map[string]struct {
		hash, packKey string
		posted        time.Time
		blamed        bool
	}{
		"old post":               {"nzb-1", "", causeNow().Add(-48 * hour), true},
		"at the window":          {"nzb-1", "", causeNow().Add(-nzbFreshnessWindow), true},
		"fresh post":             {"nzb-1", "", causeNow().Add(-5 * hour), false},
		"post from the future":   {"nzb-1", "", causeNow().Add(hour), false},
		"post far in the future": {"nzb-1", "", causeNow().Add(8 * hour), false},
		"undated post":           {"nzb-1", "", time.Unix(0, 0), false},
		"date never recorded":    {"nzb-1", "", time.Time{}, false},
		"old post, own hash":     {"other", "", causeNow().Add(-48 * hour), true},
		"season of an old post":  {"season-1", "nzb-1", causeNow().Add(-48 * hour), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, call, _ := downloadingNZB(t, tc.hash, tc.packKey, tc.posted)

			msg := m.actionChild(t.Context(), call)

			want := grab.Event{Fail: grab.FailEntry}
			if tc.blamed {
				want = grab.Event{Fail: grab.FailBadRelease, Cause: grab.CauseArticlesMissing}
			}
			if msg.ev == nil || msg.ev.Kind != grab.EvActionFailed || !strings.Contains(msg.ev.Reason, "430") {
				t.Fatalf("result = %+v, want an action failed on the provider's 430", msg.ev)
			}
			if msg.ev.Fail != want.Fail || msg.ev.Cause != want.Cause {
				t.Fatalf("fail %v cause %q, want %v %q", msg.ev.Fail, msg.ev.Cause, want.Fail, want.Cause)
			}
		})
	}
}

func TestADownloadWhoseRecordIsGoneDoesNotBlameTheRelease(t *testing.T) {
	t.Parallel()
	m, call, _ := downloadingNZB(t, "nzb-1", "", causeNow().Add(-48*time.Hour))
	err := m.usenet.Download(t.Context(), "nzb-1", "a.mkv", &strings.Builder{}, nil)
	if !m.releaseIsDead(call.grab, err) {
		t.Fatalf("a proven missing article of an old post is not blamed: %v", err)
	}
	if deleteErr := m.usenet.NZBStorage().DeleteNZB("nzb-1"); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if m.releaseIsDead(call.grab, err) {
		t.Fatal("the release is blamed though its post date cannot be read")
	}
}
