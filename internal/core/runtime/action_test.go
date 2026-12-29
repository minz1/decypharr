package runtime_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func TestEachActionWritesOnlyItsOwnDirectory(t *testing.T) {
	t.Parallel()
	for action, want := range map[profile.DownloadAction][]string{
		profile.ActionSymlink:  {"Season 1/Show.S01E01.mkv", "Season 1/Show.S01E01.srt"},
		profile.ActionDownload: {"Season 1/Show.S01E01.mkv", "Season 1/Show.S01E01.srt"},
		profile.ActionSTRM:     {"Season 1/Show.S01E01.srt", "Season 1/Show.S01E01.strm"},
		profile.ActionNone:     nil,
	} {
		t.Run(string(action), func(t *testing.T) {
			t.Parallel()
			simulate(t, nil, func(t *testing.T, h *harness) {
				request := torrentOf(hash)
				request.DownloadAction = action
				id := h.add(request)
				settle()
				dir := h.expect(id, grab.PhaseComplete).State.Admission.DownloadDir
				got := h.tree(h.downloads)
				for i := range want {
					want[i] = filepath.Join("tv", id, want[i])
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("wrote %q, want %q", got, want)
				}
				if len(h.item(hash).Files) != 2 {
					t.Error("the release was not published")
				}
				checkContent(h, action, dir)
			})
		})
	}
}

func checkContent(h *harness, action profile.DownloadAction, dir string) {
	h.tb.Helper()
	switch action {
	case profile.ActionSTRM:
		text, err := os.ReadFile(filepath.Join(dir, "Season 1", "Show.S01E01.strm"))
		want := "http://decypharr/stream/" + hash + "/" + h.item(hash).Files[0].ID + "\n"
		if err != nil || string(text) != want {
			h.tb.Errorf("the stream file holds %q, %v; want %q", text, err, want)
		}
	case profile.ActionDownload:
		text, err := os.ReadFile(filepath.Join(dir, "Season 1", "Show.S01E01.mkv"))
		if err != nil || string(text) != strings.Repeat("x", 11) {
			h.tb.Errorf("the download holds %q, %v", text, err)
		}
		if asked := h.links.requests(); len(asked) != 2 || asked[0].Link != "https://cdn.example/one" {
			h.tb.Errorf("asked for %+v", asked)
		}
	case profile.ActionSymlink, profile.ActionNone:
	}
}

func TestAHostilePathStaysInTheGrabDirectory(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		text := filesJSON(t, []provider.File{
			{
				Name: "../../evil.mkv",
				Path: "../../../evil.mkv",
				Size: 1,
			},
			{Name: "/etc/b.mkv", Path: "/etc/b.mkv", Size: 1},
			{Name: "b.mkv", Path: "b.mkv", Size: 2},
			{Name: "", Path: "", Size: 3},
		})
		h.rd.onPoll = func(placement outcome.PlacementContext) provider.PollResult {
			return provider.PollResult{Observation: outcome.Ready(placement), FilesJSON: text}
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		dir := h.expect(id, grab.PhaseComplete).State.Admission.DownloadDir
		if got := h.tree(h.downloads); len(got) != 4 || len(h.tree(dir)) != 4 {
			t.Errorf("the downloads hold %q", got)
		}
		for _, file := range h.item(hash).Files {
			if file.Name != filepath.Base(file.Name) || !filepath.IsLocal(file.RelPath) {
				t.Errorf("published %+v", file)
			}
		}
	})
}

func TestAFailingDownloadIsRetriedThenFailsPlainly(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Limits.ActionAttempts = 3
		h.links.answer = func(_ context.Context, _ runtime.DownloadRequest, into io.Writer) error {
			_, err := io.WriteString(into, "short")
			return err
		}
	}, func(t *testing.T, h *harness) {
		request := torrentOf(hash)
		request.DownloadAction = profile.ActionDownload
		id := h.add(request)
		after(time.Second)
		held := h.expect(id, grab.PhaseActing)
		if got := h.tree(held.State.Admission.DownloadDir); len(got) != 0 {
			t.Errorf("a short download left %q", got)
		}
		after(time.Minute)
		if st := h.expect(id, grab.PhaseFailed).State; st.FailureVerdict.Kind() != outcome.VerdictNone {
			t.Errorf("the verdict is %s", st.FailureVerdict)
		}
		if asked := len(h.links.requests()); asked != 3 {
			t.Errorf("tried %d times", asked)
		}
		h.noItem(hash)
	})
}

func TestAStalledDownloadIsAbandoned(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.links.answer = func(ctx context.Context, _ runtime.DownloadRequest, into io.Writer) error {
			for range 3 {
				select {
				case <-time.After(90 * time.Second):
				case <-ctx.Done():
					return ctx.Err()
				}
				if _, err := io.WriteString(into, "."); err != nil {
					return err
				}
			}
			<-ctx.Done()
			return ctx.Err()
		}
	}, func(t *testing.T, h *harness) {
		request := torrentOf(hash)
		request.DownloadAction = profile.ActionDownload
		h.add(request)
		after(6 * time.Minute)
		if asked := len(h.links.requests()); asked != 1 {
			t.Errorf("a moving download was started %d times", asked)
		}
		after(2 * time.Minute)
		if asked := len(h.links.requests()); asked != 2 {
			t.Errorf("a stalled download was started %d times", asked)
		}
	})
}

func TestDeletingAGrabStopsItsDownload(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.DownloadStall = time.Hour
		h.links.answer = func(ctx context.Context, _ runtime.DownloadRequest, _ io.Writer) error {
			<-ctx.Done()
			return ctx.Err()
		}
	}, func(t *testing.T, h *harness) {
		request := torrentOf(hash)
		request.DownloadAction = profile.ActionDownload
		id := h.add(request)
		after(time.Minute)
		dir := h.expect(id, grab.PhaseActing).State.Admission.DownloadDir
		h.remove(id, true)
		after(10 * time.Second)
		if !h.gone(id) || exists(t, dir) || !slices.Equal(h.rd.deletes(), []string{"R1"}) {
			t.Errorf("gone %v, directory %v, deleted %q", h.gone(id), exists(t, dir), h.rd.deletes())
		}
		h.noItem(hash)
	})
}

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(request *http.Request) (*http.Response, error) { return f(request) }

func TestTheLinkDownloaderKeepsTheLinkOutOfItsErrors(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/file" {
			w.WriteHeader(http.StatusGone)
			return
		}
		_, _ = io.WriteString(w, "content")
	}))
	defer server.Close()
	var into strings.Builder
	fetch := runtime.NewHTTPDownloader(server.Client())
	err := fetch.Download(t.Context(), runtime.DownloadRequest{Link: server.URL + "/file"}, &into)
	if err != nil || into.String() != "content" {
		t.Errorf("downloaded %q, %v", into.String(), err)
	}
	broken := runtime.NewHTTPDownloader(doerFunc(func(r *http.Request) (*http.Response, error) {
		return http.DefaultTransport.RoundTrip(r)
	}))
	for name, attempt := range map[string]error{
		"gone": fetch.Download(t.Context(), runtime.DownloadRequest{Link: server.URL + "/token"}, io.Discard),
		"unreachable": broken.Download(
			t.Context(), runtime.DownloadRequest{Link: "http://127.0.0.1:1/token"}, io.Discard),
		"nonsense": fetch.Download(t.Context(), runtime.DownloadRequest{Link: "http://\x7f/token"}, io.Discard),
	} {
		if attempt == nil || strings.Contains(attempt.Error(), "token") {
			t.Errorf("%s = %v", name, attempt)
		}
	}
	if errors.Is(err, io.EOF) {
		t.Error(err)
	}
}

func TestAnActionNeedsItsDownloader(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.LinkDownloader, h.config.Limits.ActionAttempts = nil, 1
	}, func(t *testing.T, h *harness) {
		request := torrentOf(hash)
		request.DownloadAction = profile.ActionDownload
		id := h.add(request)
		settle()
		h.expect(id, grab.PhaseFailed)
		request = torrentOf(otherHash)
		request.DownloadAction = profile.ActionSTRM
		streamed := h.add(request)
		settle()
		held := h.expect(streamed, grab.PhaseComplete)
		want := []string{
			filepath.Join("Season 1", "Show.S01E01.srt.strm"), filepath.Join("Season 1", "Show.S01E01.strm"),
		}
		if got := h.tree(held.State.Admission.DownloadDir); !slices.Equal(got, want) {
			t.Errorf("wrote %q, want %q", got, want)
		}
		h.wantIntents(store.OutboxFilter{GrabID: streamed})
	})
}
