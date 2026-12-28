package reader

import (
	"testing"
	"testing/synctest"
	"time"
)

func segmentRange(first, last int) []int {
	var out []int
	for i := first; i <= last; i++ {
		out = append(out, i)
	}
	return out
}

func readSegment(t *testing.T, c *Cursor, seg int) {
	t.Helper()
	if _, err := c.ReadAtContext(t.Context(), make([]byte, 1000), int64(seg)*1000); err != nil {
		t.Fatal(err)
	}
}

func TestReadAheadRampsWithSequentialRun(t *testing.T) {
	t.Parallel()
	sr := newTestReader(t, 300)
	sr.config.PrefetchAhead = 64
	prefillSegments(t, sr, append(segmentRange(100, 110), 250)...)
	cur := sr.newCursor()
	defer cur.Close()

	readSegment(t, cur, 100)
	if got := pendingPrefetch(sr.fetcher); got != minReadAheadSegments-10 {
		t.Fatalf("after one read: %d hints, want %d", got, minReadAheadSegments-10)
	}
	for seg := 101; seg <= 110; seg++ {
		readSegment(t, cur, seg)
	}
	if got := pendingPrefetch(sr.fetcher); got != 44 {
		t.Fatalf("after an 11-segment run: %d hints, want 44", got)
	}
	readSegment(t, cur, 250)
	if got := pendingPrefetch(sr.fetcher); got != minReadAheadSegments {
		t.Fatalf("after a seek: %d hints, want %d", got, minReadAheadSegments)
	}
}

func TestReadAheadHoldsTimeAtTheConsumeRate(t *testing.T) {
	t.Parallel()
	sr := newTestReader(t, 300)
	sr.config.PrefetchAhead = 64
	prefillSegments(t, sr, segmentRange(100, 110)...)
	cur := sr.newCursor()
	defer cur.Close()
	for seg := 100; seg <= 109; seg++ {
		readSegment(t, cur, seg)
	}
	sr.cache.consumeRate.Store(500)
	sr.fetcher.CancelPendingPrefetch()
	sr.forgetQueuedHints()
	readSegment(t, cur, 110)
	if got := pendingPrefetch(sr.fetcher); got != 30 {
		t.Fatalf("hints = %d, want 30 segments, 60s at 500 B/s", got)
	}
}

func TestDownstreamReadAheadReplacesTheWindow(t *testing.T) {
	t.Parallel()
	sr := newTestReader(t, 300)
	sr.config.PrefetchAhead = 64
	prefillSegments(t, sr, 100)
	cur := sr.newCursor()
	ahead := &ReadAhead{}
	cur.FollowReadAhead(ahead)

	ahead.Set(100*1000, 131*1000, 2000)
	readSegment(t, cur, 100)
	if got := pendingPrefetch(sr.fetcher); got != 30 {
		t.Fatalf("hints = %d, want the 30 segments up to the downstream end", got)
	}
	if got := sr.fetcher.lead(130); got != 15*time.Second {
		t.Fatalf("lead of segment 130 = %s, want 15s, 30KB at 2KB/s", got)
	}
	ahead.Set(100*1000, 141*1000, 2000)
	readSegment(t, cur, 100)
	if got := pendingPrefetch(sr.fetcher); got != 40 {
		t.Fatalf("hints after the downstream end moved = %d, want 40", got)
	}
	cur.Close()
	if sr.cache.playback.Load() != nil {
		t.Fatal("a closed cursor still reports its playback position")
	}
}

func TestCursorPrefetchStaysInsideTheFirstWindow(t *testing.T) {
	t.Parallel()
	sr := newTestReader(t, 300)
	sr.config.PrefetchAhead = 64
	cur := sr.newCursor()
	cur.Prefetch(t.Context(), 100*1000, 100*1000)
	if got := pendingPrefetch(sr.fetcher); got != minReadAheadSegments {
		t.Fatalf("hints = %d, want %d", got, minReadAheadSegments)
	}
	cur.Close()

	cur = sr.newCursor()
	defer cur.Close()
	ahead := &ReadAhead{}
	ahead.Set(0, 104*1000, 0)
	cur.FollowReadAhead(ahead)
	cur.Prefetch(t.Context(), 100*1000, 100*1000)
	if got := pendingPrefetch(sr.fetcher); got != 4 {
		t.Fatalf("hints with a downstream end = %d, want 4", got)
	}
	cur.Prefetch(t.Context(), 200*1000, 100*1000)
	if got := pendingPrefetch(sr.fetcher); got != 4 {
		t.Fatalf("hints past the downstream end = %d, want 4", got)
	}
}

func TestClosingACursorDropsItsHints(t *testing.T) {
	t.Parallel()
	sr := newTestReader(t, 300)
	sr.config.PrefetchAhead = 64
	prefillSegments(t, sr, 100, 200)
	a, b := sr.newCursor(), sr.newCursor()
	readSegment(t, a, 100)
	readSegment(t, b, 200)
	b.Close()
	if got := pendingPrefetch(sr.fetcher); got != 0 {
		t.Fatalf("hints after a close = %d, want 0", got)
	}
	inFlight := sr.fetcher.prefetchCtx
	if inFlight.Err() != nil {
		t.Fatal("closing one of two cursors aborted the batches in flight")
	}
	readSegment(t, a, 100)
	if got := pendingPrefetch(sr.fetcher); got != minReadAheadSegments {
		t.Fatalf("the open cursor hinted %d segments again, want %d", got, minReadAheadSegments)
	}
	a.Close()
	if got := pendingPrefetch(sr.fetcher); got != 0 {
		t.Fatalf("hints after the last close = %d, want 0", got)
	}
	if inFlight.Err() == nil {
		t.Fatal("closing the last cursor left the batches in flight running")
	}
	if sr.fetcher.prefetchCtx.Err() != nil {
		t.Fatal("read-ahead stays off after the last cursor closed")
	}
}

func TestStopPrefetchReleasesSegmentsInFlight(t *testing.T) {
	t.Parallel()
	srv := startStallingBodyServer(t)
	st := newLifecycleStack(t, srv.port, mkSegs(2, 1000))
	sr, err := st.open()
	if err != nil {
		t.Fatal(err)
	}
	sr.fetcher.QueuePrefetchRange(0, 1)
	<-srv.arrived
	sr.fetcher.StopPrefetch()
	waitForSegmentState(t, sr.cache, 0, StateEmpty)
	waitForSegmentState(t, sr.cache, 1, StateEmpty)
	st.stopAndCheckEmpty(t)
}

func TestLeadUsesConsumeRate(t *testing.T) {
	t.Parallel()
	slow, fast := newTestFetcher(t, 10), newTestFetcher(t, 10)
	slow.cache.consumeRate.Store(1000)
	fast.cache.consumeRate.Store(4000)
	if got, want := slow.lead(4), 4*time.Second; got != want {
		t.Fatalf("slow lead = %s, want %s", got, want)
	}
	if got, want := fast.lead(4), time.Second; got != want {
		t.Fatalf("fast lead = %s, want %s", got, want)
	}
}

func TestConsumedFloorMeasuresRate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sc := &SegmentCache{}
		sc.SetConsumedFloor(0)
		time.Sleep(2 * time.Second)
		sc.SetConsumedFloor(4000)
		if got := sc.consumeRate.Load(); got != 2000 {
			t.Fatalf("rate = %d B/s, want 2000", got)
		}
		time.Sleep(time.Second)
		sc.SetConsumedFloor(10000)
		if got := sc.consumeRate.Load(); got != 3000 {
			t.Fatalf("smoothed rate = %d B/s, want 3000", got)
		}
		sc.SetConsumedFloor(1000)
		if got := sc.consumeRate.Load(); got != 3000 {
			t.Fatalf("rate after a seek back = %d B/s, want it kept", got)
		}
	})
}

func TestReadRecoversFromAFailedPrefetch(t *testing.T) {
	t.Parallel()
	_, cache, sf, _, _ := newPipelineStack(t, 2, 1, func(int) bool { return true })
	sr := &StreamingReader{cache: cache, fetcher: sf}
	cache.MarkFetching(0)
	cache.MarkFailed(0, errFetchAborted)
	if err := sr.ensureSegmentReady(t.Context(), 0); err != nil {
		t.Fatalf("read after a failed read-ahead: %v", err)
	}
	if got := cache.GetState(0); got != StateOnDisk {
		t.Fatalf("segment state = %s, want %s", got, StateOnDisk)
	}
}
