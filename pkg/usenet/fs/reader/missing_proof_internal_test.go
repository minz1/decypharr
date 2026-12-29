package reader

import (
	"bytes"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

func holeTestPayload(segIdx int) []byte {
	return nntpd.Pattern(int64(segIdx*holeTestSegSize), holeTestSegSize)
}

func addHoleTestArticle(srv *nntpd.Server, segIdx int) {
	srv.AddArticle(holeTestMessageID(segIdx), nntpd.Encode(
		holeTestPayload(segIdx), "hole.bin", segIdx+1, holeTestSegCount*holeTestSegSize, int64(segIdx*holeTestSegSize)))
}

func newProofClient(t *testing.T, primary, backup *nntpd.Server) *nntp.Client {
	t.Helper()
	backupHost, backupPort := backup.Addr()
	client, err := nntp.NewClient(newClientGroup(t), &config.Config{Usenet: config.Usenet{
		Providers: primaryAndBackup(primary, backupHost, backupPort, "proof"),
	}}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func assertHoleTestSegment(t *testing.T, sf *SegmentFetcher, segIdx int) {
	t.Helper()
	got := make([]byte, holeTestSegSize)
	if _, ok := sf.cache.ReadRangeInto(segIdx, 0, holeTestSegSize, got); !ok {
		t.Fatalf("segment %d is not readable: state %s", segIdx, sf.cache.GetState(segIdx))
	}
	if !bytes.Equal(got, holeTestPayload(segIdx)) {
		t.Fatalf("segment %d does not hold its article", segIdx)
	}
}

func TestCorruptThenMissingIsNotFilled(t *testing.T) {
	t.Parallel()
	const segIdx = 200
	newRig := func(t *testing.T) (*SegmentFetcher, *Stats) {
		t.Helper()
		primary := newTestNNTPServer(t)
		primary.AddArticle(holeTestMessageID(segIdx), corruptPipelineIntegrityBody(
			t, holeTestPayload(segIdx), segIdx+1, holeTestSegCount*holeTestSegSize, segIdx*holeTestSegSize))
		return newHoleTestFetcher(t, newProofClient(t, primary, newTestNNTPServer(t)))
	}
	t.Run("read", func(t *testing.T) {
		t.Parallel()
		sf, stats := newRig(t)
		if err := sf.EnsureSegments(t.Context(), segIdx, segIdx); err == nil {
			t.Fatal("a corrupt article was served as zeros")
		}
		if got := stats.FilledHoles.Load(); got != 0 {
			t.Fatalf("filled holes = %d, want 0", got)
		}
	})
	t.Run("read-ahead", func(t *testing.T) {
		t.Parallel()
		sf, stats := newRig(t)
		if err := sf.fetchPrefetchBatch(t.Context(), []int{segIdx}); err == nil {
			t.Fatal("a corrupt article was read ahead as zeros")
		}
		if got := stats.FilledHoles.Load(); got != 0 {
			t.Fatalf("filled holes = %d, want 0", got)
		}
	})
}

func TestPipelinedMissIsAskedForAgainOnItsOwn(t *testing.T) {
	t.Parallel()
	const segIdx = 200
	var asked atomic.Int32
	primary, err := nntpd.New(nntpd.Config{Reply: func(command, messageID string) string {
		if command == "BODY" && messageID == holeTestMessageID(segIdx) && asked.Add(1) == 1 {
			return "430 no such article"
		}
		return ""
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(primary.Close)
	addHoleTestArticle(primary, segIdx)
	addHoleTestArticle(primary, segIdx+1)
	backup := newTestNNTPServer(t)
	client := newProofClient(t, primary, backup)
	backup.Close()

	sf, stats := newHoleTestFetcher(t, client)
	if batchErr := sf.fetchPrefetchBatch(t.Context(), []int{segIdx, segIdx + 1}); batchErr != nil {
		t.Fatalf("batch with an unproven miss: %v", batchErr)
	}
	assertHoleTestSegment(t, sf, segIdx)
	assertHoleTestSegment(t, sf, segIdx+1)
	if got := stats.FilledHoles.Load(); got != 0 {
		t.Fatalf("filled holes = %d, want 0", got)
	}
	if got := asked.Load(); got != 2 {
		t.Fatalf("requests for the missed article = %d, want 2", got)
	}
}

func TestPipelinedMissProvenAloneIsFilled(t *testing.T) {
	t.Parallel()
	const segIdx = 200
	primary := newTestNNTPServer(t)
	addHoleTestArticle(primary, segIdx+1)
	sf, stats := newHoleTestFetcher(t, newProofClient(t, primary, newTestNNTPServer(t)))
	if err := sf.fetchPrefetchBatch(t.Context(), []int{segIdx, segIdx + 1}); err != nil {
		t.Fatalf("batch with a proven miss: %v", err)
	}
	assertZeroSegment(t, sf, segIdx)
	assertHoleTestSegment(t, sf, segIdx+1)
	if got := stats.FilledHoles.Load(); got != 1 {
		t.Fatalf("filled holes = %d, want 1", got)
	}
}
func TestArticleWithoutDataIsNeitherMissingNorFilled(t *testing.T) {
	t.Parallel()
	const segIdx = 200
	const wholeSize = holeTestSegCount * holeTestSegSize
	for name, fetch := range map[string]func(*SegmentFetcher, *testing.T) error{
		"read": func(sf *SegmentFetcher, t *testing.T) error {
			t.Helper()
			return sf.EnsureSegments(t.Context(), segIdx, segIdx)
		},
		"read-ahead": func(sf *SegmentFetcher, t *testing.T) error {
			t.Helper()
			return sf.fetchPrefetchBatch(t.Context(), []int{segIdx, segIdx + 1})
		},
	} {
		for body, encoded := range map[string][]byte{
			"empty yEnc": nntpd.Encode(nil, "hole.bin", segIdx+1, wholeSize, segIdx*holeTestSegSize),
			"no yEnc":    []byte("plain text\r\n"),
		} {
			t.Run(name+" "+body, func(t *testing.T) {
				t.Parallel()
				primary := newTestNNTPServer(t)
				primary.AddArticle(holeTestMessageID(segIdx), encoded)
				addHoleTestArticle(primary, segIdx+1)

				alone, stats := newHoleTestFetcher(t, newProofClient(t, primary, newTestNNTPServer(t)))
				if err := fetch(alone, t); err == nil {
					t.Fatal("an article without data was served")
				}
				if got := stats.FilledHoles.Load(); got != 0 {
					t.Fatalf("filled holes = %d, want 0", got)
				}

				backup := newTestNNTPServer(t)
				addHoleTestArticle(backup, segIdx)
				healed, _ := newHoleTestFetcher(t, newProofClient(t, primary, backup))
				if err := fetch(healed, t); err != nil {
					t.Fatalf("the backup provider was not asked: %v", err)
				}
				assertHoleTestSegment(t, healed, segIdx)
			})
		}
	}
}

func TestArticleWithoutDataKeepsItsOwnError(t *testing.T) {
	t.Parallel()
	const segIdx = 200
	primary := newTestNNTPServer(t)
	primary.AddArticle(holeTestMessageID(segIdx), []byte("plain text\r\n"))
	backup := newTestNNTPServer(t)
	backup.AddArticle(holeTestMessageID(segIdx), []byte("plain text\r\n"))
	sf, _ := newHoleTestFetcher(t, newProofClient(t, primary, backup))
	err := sf.EnsureSegments(t.Context(), segIdx, segIdx)
	var missing *MissingSegmentError
	if !errors.Is(err, nntp.ErrNoDecodedData) || !nntp.IsYencDecodeError(err) ||
		nntp.IsArticleNotFoundError(err) || errors.As(err, &missing) {
		t.Fatalf("error = %v, want only a decode error", err)
	}
}
