package reader

import (
	"errors"
	"fmt"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

const (
	holeTestSegSize  = 64 * 1024
	holeTestSegCount = 400
)

func newHoleTestFetcher(t *testing.T, client *nntp.Client, opts ...Option) (*SegmentFetcher, *Stats) {
	t.Helper()
	segments := make([]SegmentMeta, holeTestSegCount)
	for i := range segments {
		offset := int64(i * holeTestSegSize)
		segments[i] = SegmentMeta{
			MessageID:   holeTestMessageID(i),
			Number:      i + 1,
			Bytes:       holeTestSegSize,
			StartOffset: offset,
			EndOffset:   offset + holeTestSegSize - 1,
		}
	}
	cfg := DefaultConfig()
	cfg.DiskPath = t.TempDir()
	for _, opt := range opts {
		opt(&cfg)
	}
	stats := &Stats{}
	cache, err := newTestSegmentCache(t, segments, cfg, stats, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	root := newTestRoot(t)
	cfg.Scheduler, _, _ = newTestScheduler(t, root, 2)
	return NewSegmentFetcher(root.Child("fetcher"), client, cache, cfg, stats, zerolog.Nop()), stats
}

func holeTestMessageID(i int) string { return fmt.Sprintf("<hole-%d@nntpd>", i) }

func newHoleTestClient(t *testing.T, present ...int) *nntp.Client {
	t.Helper()
	srv := newTestNNTPServer(t)
	for _, i := range present {
		offset := int64(i * holeTestSegSize)
		srv.AddArticle(holeTestMessageID(i), nntpd.Encode(
			nntpd.Pattern(offset, holeTestSegSize), "hole.bin", i+1, holeTestSegCount*holeTestSegSize, offset))
	}
	host, port := srv.Addr()
	client, err := nntp.NewClient(newClientGroup(t), &config.Config{Usenet: config.Usenet{
		Providers: []config.UsenetProvider{{Host: host, Port: port, MaxConnections: 2}},
	}}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func assertZeroSegment(t *testing.T, sf *SegmentFetcher, segIdx int) {
	t.Helper()
	buf := nntpd.Pattern(1, holeTestSegSize)
	if n, ok := sf.cache.ReadRangeInto(segIdx, 0, holeTestSegSize, buf); !ok || n != holeTestSegSize {
		t.Fatalf("read filled segment %d = %d, %v", segIdx, n, ok)
	}
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("filled segment %d byte %d = %d, want 0", segIdx, i, b)
		}
	}
}

func TestFillHoleLimits(t *testing.T) {
	t.Parallel()
	sf, _ := newHoleTestFetcher(t, nil)
	notFound := &nntp.Error{Type: nntp.ErrorTypeArticleNotFound}
	fill := func(seg int) bool {
		sf.cache.MarkFetching(seg)
		return sf.fillHole(seg, answertest.Missing(t), notFound)
	}

	if fill(10) || fill(390) {
		t.Fatal("filled a segment in the head or tail")
	}
	if sf.fillHole(200, nntp.Failed(), errors.New("connection reset")) {
		t.Fatal("filled a segment that failed for another reason")
	}
	for seg := 150; seg < 154; seg++ {
		if !fill(seg) {
			t.Fatalf("segment %d refused inside the limits", seg)
		}
	}
	if fill(154) {
		t.Fatal("filled a fifth missing segment in a row")
	}
	for _, seg := range []int{170, 180, 190, 200} {
		if !fill(seg) {
			t.Fatalf("segment %d refused inside the limits", seg)
		}
	}
	if fill(210) {
		t.Fatal("filled past 2% of the file")
	}
	if got := sf.cache.GetState(150); got != StateOnDisk {
		t.Fatalf("filled segment state = %s, want %s", got, StateOnDisk)
	}
	sf.cache.invalidateForRefetch(150)
	if !fill(150) {
		t.Fatal("refused to fill a dropped hole again")
	}
}

func TestMissingArticleIsFilledInTheMiddleOnly(t *testing.T) {
	t.Parallel()
	for _, retention := range []Retention{RetentionWindow, RetentionRewind} {
		t.Run(fmt.Sprint(retention), func(t *testing.T) {
			t.Parallel()
			sf, stats := newHoleTestFetcher(t, newHoleTestClient(t, 199, 201), WithRetention(retention))
			if err := sf.EnsureSegments(t.Context(), 199, 201); err != nil {
				t.Fatalf("read across a missing middle article: %v", err)
			}
			if got := stats.FilledHoles.Load(); got != 1 {
				t.Fatalf("filled holes = %d, want 1", got)
			}
			assertZeroSegment(t, sf, 200)

			sf.QueuePrefetch(220)
			waitForSegmentState(t, sf.cache, 220, StateOnDisk)
			assertZeroSegment(t, sf, 220)

			if err := sf.EnsureSegments(t.Context(), 5, 5); !nntp.IsArticleNotFoundError(err) {
				t.Fatalf("missing head article error = %v, want article not found", err)
			}
		})
	}
}

func TestFailOnMissingFillsNothing(t *testing.T) {
	t.Parallel()
	sf, stats := newHoleTestFetcher(t, newHoleTestClient(t), WithFailOnMissing())
	if err := sf.EnsureSegments(t.Context(), 200, 200); !nntp.IsArticleNotFoundError(err) {
		t.Fatalf("missing article error = %v, want article not found", err)
	}
	if got := stats.FilledHoles.Load(); got != 0 {
		t.Fatalf("filled holes = %d, want 0", got)
	}
}
