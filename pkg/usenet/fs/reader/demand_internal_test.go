package reader

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

func demandCount(sf *SegmentFetcher) int {
	sf.inFlightMu.Lock()
	defer sf.inFlightMu.Unlock()
	return len(sf.demand)
}

func TestDemandFetchEndsAtItsDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		scheduler, _, _ := newTestScheduler(t, newTestRoot(t), 1)
		sf, _ := newTestFetcherOn(t, 4, scheduler)
		sf.cache.MarkFetching(0)

		start := time.Now()
		err := sf.Fetch(t.Context(), 0)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("fetch behind a provider that never finishes = %v, want a deadline error", err)
		}
		if got := time.Since(start); got != demandFetchTimeout {
			t.Fatalf("fetch gave up after %s, want %s", got, demandFetchTimeout)
		}
		synctest.Wait()
		if got := demandCount(sf); got != 0 {
			t.Fatalf("fetches left after the deadline = %d, want 0", got)
		}
	})
}

func TestDemandFetchEndsWhenItsLastWaiterLeaves(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 1)
		sf, _ := newTestFetcherOn(t, 4, scheduler)
		sf.cache.MarkFetching(0)
		firstCtx, leaveFirst := context.WithCancel(t.Context())
		secondCtx, leaveSecond := context.WithCancel(t.Context())
		defer leaveSecond()
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { first <- sf.Fetch(firstCtx, 0) }()
		synctest.Wait()
		go func() { second <- sf.Fetch(secondCtx, 0) }()
		synctest.Wait()

		var freed atomic.Bool
		scheduler.submit(nil, priorityDemand, scheduledFetch{owner: owner, run: func() { freed.Store(true) }})
		leaveFirst()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled fetch = %v", err)
		}
		synctest.Wait()
		if freed.Load() || demandCount(sf) != 1 {
			t.Fatal("the fetch ended while a reader still waited for it")
		}
		leaveSecond()
		<-second
		synctest.Wait()
		if !freed.Load() {
			t.Fatal("an abandoned fetch kept its worker")
		}
		if got := demandCount(sf); got != 0 {
			t.Fatalf("fetches left with no waiter = %d, want 0", got)
		}
	})
}

func TestQueuedDemandIsDroppedWithItsLastWaiter(t *testing.T) {
	t.Parallel()
	sf := newTestFetcher(t, 4)
	ctx, cancel := context.WithCancel(t.Context())
	wait := sf.PrepareSegments(ctx, 0, 2)
	if got := demandCount(sf); got != 3 {
		t.Fatalf("queued fetches = %d, want 3", got)
	}
	cancel()
	if err := wait(); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read = %v", err)
	}
	if got := demandCount(sf); got != 0 {
		t.Fatalf("fetches left with no waiter = %d, want 0", got)
	}
}

type cappedRig struct {
	srv     *nntpd.Server
	sf      *SegmentFetcher
	limiter *bandwidth.Limiter
}

func newCappedRig(t *testing.T) cappedRig {
	t.Helper()
	const capBytes = 64 << 10
	srv := newTestNNTPServer(t)
	segments := pipelineIntegritySegments(holeTestSegSize, 0)
	for i, seg := range segments {
		srv.AddArticle(seg.MessageID, nntpd.Encode(
			nntpd.Pattern(seg.StartOffset, holeTestSegSize), "capped.bin", i+1, 2*holeTestSegSize, seg.StartOffset))
	}
	host, port := srv.Addr()
	limiter := bandwidth.New(capBytes)
	limiter.Take(1 << 30)
	client, err := nntp.NewClient(newClientGroup(t), &config.Config{Usenet: config.Usenet{
		Providers: []config.UsenetProvider{{Host: host, Port: port, MaxConnections: 2}},
	}}, zerolog.Nop(), nntp.WithBandwidth(limiter))
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	stats := &Stats{}
	cache, err := newTestSegmentCache(t, segments, cfg, stats, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	root := newTestRoot(t)
	cfg.Scheduler, _, _ = newTestScheduler(t, root, 2)
	fetcher := NewSegmentFetcher(root.Child("fetcher"), client, cache, cfg, stats, zerolog.Nop())
	return cappedRig{srv: srv, sf: fetcher, limiter: limiter}
}

func (r cappedRig) assertHeldByTheCap(t *testing.T, done <-chan error) {
	t.Helper()
	waitForCondition(t, func() bool { return r.srv.CompletedBodies.Load() > 0 })
	select {
	case err := <-done:
		t.Fatalf("the read did not wait for the speed cap: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func (r cappedRig) assertEnds(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a read somebody waits for was held by the speed cap")
	}
	got := make([]byte, holeTestSegSize)
	if _, ok := r.sf.cache.ReadRangeInto(0, 0, holeTestSegSize, got); !ok ||
		!bytes.Equal(got, nntpd.Pattern(0, holeTestSegSize)) {
		t.Fatal("the read returned the wrong bytes")
	}
}

func TestPlaybackReadReleasesAReadAheadHeldByTheCap(t *testing.T) {
	t.Parallel()
	rig := newCappedRig(t)
	rig.sf.QueuePrefetch(0)
	rig.assertHeldByTheCap(t, nil)
	if got := rig.sf.cache.GetState(0); got != StateFetching {
		t.Fatalf("read-ahead state under the cap = %s, want %s", got, StateFetching)
	}
	done := make(chan error, 1)
	go func() { done <- rig.sf.EnsureSegments(t.Context(), 0, 0) }()
	rig.assertEnds(t, done)
	if got := rig.srv.Bodies.Load(); got != 1 {
		t.Fatalf("article requests = %d, want the one already in flight", got)
	}
}

func TestOnlyAWaitedReadSkipsTheCap(t *testing.T) {
	t.Parallel()
	for name, newPriority := range map[string]func() *Priority{
		"window fill": NewReadAheadPriority,
		"download":    NewDownloadPriority,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newCappedRig(t)
			priority := newPriority()
			ctx := WithPriority(t.Context(), priority)
			done := make(chan error, 1)
			go func() { done <- rig.sf.EnsureSegments(ctx, 0, 0) }()
			rig.assertHeldByTheCap(t, done)
			priority.SetWaiting(true)
			rig.assertEnds(t, done)
		})
	}
}

func TestPlaybackPromotesAQueuedBackgroundRead(t *testing.T) {
	t.Parallel()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 2)
	busy, release := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	defer free()
	scheduler.submit(nil, priorityBulk, scheduledFetch{owner: owner, run: func() {
		close(busy)
		<-release
	}})
	<-busy
	sf, _ := newTestFetcherOn(t, 4, scheduler)
	notFound := &nntp.Error{Type: nntp.ErrorTypeArticleNotFound}
	sf.cache.MarkFetching(0)
	sf.cache.MarkFailed(0, notFound)

	background := make(chan error, 1)
	backgroundCtx := WithPriority(t.Context(), NewReadAheadPriority())
	go func() { background <- sf.EnsureSegments(backgroundCtx, 0, 0) }()
	waitForCondition(t, func() bool { return demandCount(sf) == 1 })
	if err := sf.EnsureSegments(t.Context(), 0, 0); !nntp.IsArticleNotFoundError(err) {
		t.Fatalf("playback behind a queued background read = %v, want the segment's answer", err)
	}
	if err := <-background; !nntp.IsArticleNotFoundError(err) {
		t.Fatalf("background read = %v, want the shared answer", err)
	}
}

func TestFetchSchedulerKeepsProbesOffTheDemandWorker(t *testing.T) {
	t.Parallel()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 2)
	q := scheduler.newQueue(zeroLead)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	defer close(release)
	for range 2 {
		scheduler.submit(q, priorityProbe, scheduledFetch{owner: owner, run: func() {
			started <- struct{}{}
			<-release
		}})
	}
	<-started
	ran := make(chan struct{})
	scheduler.submit(nil, priorityDemand, scheduledFetch{owner: owner, run: func() { close(ran) }})
	<-ran
	if len(started) != 0 {
		t.Fatal("a tail probe took the worker kept for demand")
	}
}

func TestColdHeadReadQueuesItsSegmentsBeforeTheTailProbe(t *testing.T) {
	t.Parallel()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 2)
	sr := newTestReaderOn(t, 100, scheduler)
	release := make(chan struct{})
	t.Cleanup(sync.OnceFunc(func() { close(release) }))
	parked := make(chan struct{}, 2)
	for range 2 {
		scheduler.submit(nil, priorityDemand, scheduledFetch{owner: owner, run: func() {
			parked <- struct{}{}
			<-release
		}})
		<-parked
	}
	cur := sr.newCursor()
	defer cur.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := cur.ReadAtContext(ctx, make([]byte, 500), 0)
		done <- err
	}()
	var queued int
	waitForCondition(t, func() bool {
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		queued = len(scheduler.demand)
		return len(cur.queue.probes) > 0
	})
	if queued != 1 {
		t.Fatalf("demand fetches queued with the tail probe = %d, want only the head", queued)
	}
	cancel()
	<-done
}

func TestCursorOpenedDuringTheLastCloseKeepsItsReadAhead(t *testing.T) {
	t.Parallel()
	sr := newTestReader(t, 300)
	sr.config.PrefetchAhead = 64
	prefillSegments(t, sr, 100, 200)
	for range 200 {
		closing := sr.newCursor()
		readSegment(t, closing, 100)
		var opened *Cursor
		var race sync.WaitGroup
		race.Go(closing.Close)
		race.Go(func() {
			opened = sr.newCursor()
			if _, err := opened.ReadAtContext(t.Context(), make([]byte, 1000), 200*1000); err != nil {
				t.Error(err)
			}
		})
		race.Wait()
		if got := pendingPrefetch(sr.fetcher); got != minReadAheadSegments {
			t.Fatalf("hints of the cursor opened during a close = %d, want %d", got, minReadAheadSegments)
		}
		opened.Close()
		if got := pendingPrefetch(sr.fetcher); got != 0 {
			t.Fatalf("hints after the last close = %d, want 0", got)
		}
	}
}

func TestLastCloseHoldsOffNewCursorsUntilItsAbortEnds(t *testing.T) {
	t.Parallel()
	sr := newTestReader(t, 10)
	first, last := sr.newCursor(), sr.newCursor()
	aborts := 0
	abort := sr.fetcher.prefetchCancel
	sr.fetcher.prefetchCancel = func() {
		aborts++
		if sr.cursorMu.TryLock() {
			sr.cursorMu.Unlock()
			t.Error("a cursor could register while the last close aborted read-ahead")
		}
		abort()
	}
	first.Close()
	if aborts != 0 {
		t.Fatalf("aborts after a close that left a cursor open = %d, want 0", aborts)
	}
	last.Close()
	if aborts != 1 {
		t.Fatalf("aborts after the last close = %d, want 1", aborts)
	}
}

func TestCursorsRankHintsByTheirOwnPosition(t *testing.T) {
	t.Parallel()
	sr := newTestReader(t, 300)
	prefillSegments(t, sr, 10, 250)
	near, far := sr.newCursor(), sr.newCursor()
	defer near.Close()
	defer far.Close()
	near.FollowReadAhead(&ReadAhead{})
	readSegment(t, near, 10)
	ahead := &ReadAhead{}
	ahead.Set(250*1000, 270*1000, 1000)
	far.FollowReadAhead(ahead)
	readSegment(t, far, 250)
	sr.cache.consumeRate.Store(1000)
	if got := near.lead(12); got != 2*time.Second {
		t.Fatalf("lead of the near cursor = %s, want 2s", got)
	}
	if got := far.lead(255); got != 5*time.Second {
		t.Fatalf("lead of the far cursor = %s, want 5s", got)
	}
}
