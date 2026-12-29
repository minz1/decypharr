package reader

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/task"
)

// newTestRoot makes a root group that the test stops on cleanup.
func newTestRoot(t testing.TB) *task.Group {
	t.Helper()
	root := task.NewRoot(t.Context(), "test", zerolog.Nop())
	t.Cleanup(func() { stopTestGroup(t, root) })
	return root
}

// newTestScheduler starts a scheduler with the given workers on a child of
// root, and returns it with its group and a separate owner group that
// closures run under. root stops the owner last, after the scheduler.
func newTestScheduler(t testing.TB, root *task.Group, workers int) (*FetchScheduler, *task.Group, *task.Group) {
	t.Helper()
	owner := root.Child("owner")
	schedGroup := root.Child("scheduler")
	scheduler, err := NewFetchScheduler(schedGroup, workers)
	if err != nil {
		t.Fatalf("NewFetchScheduler: %v", err)
	}
	return scheduler, schedGroup, owner
}

func zeroLead(int) time.Duration { return 0 }

func parkWorker(t testing.TB, scheduler *FetchScheduler, owner *task.Group) func() {
	t.Helper()
	parked := make(chan struct{})
	release := make(chan struct{})
	if !scheduler.submit(nil, priorityDemand, scheduledFetch{owner: owner, run: func() {
		close(parked)
		<-release
	}}) {
		t.Fatal("submit the parking closure")
	}
	<-parked
	return sync.OnceFunc(func() { close(release) })
}

// newParkedScheduler returns a one-worker scheduler whose worker is parked in
// a closure until the test ends, so submitted work stays queued and never
// reaches the (absent) NNTP client.
func newParkedScheduler(t testing.TB) *FetchScheduler {
	t.Helper()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 1)
	t.Cleanup(parkWorker(t, scheduler, owner))
	return scheduler
}

func TestNewFetchSchedulerNeedsWorkers(t *testing.T) {
	t.Parallel()
	root := newTestRoot(t)
	if _, err := NewFetchScheduler(root.Child("scheduler"), 0); err == nil {
		t.Fatal("NewFetchScheduler(0) succeeded")
	}
}

func TestFetchSchedulerRunsDemandBeforeQueuedPrefetch(t *testing.T) {
	t.Parallel()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 1)
	q := scheduler.newQueue(zeroLead)
	release := parkWorker(t, scheduler, owner)
	order := make(chan string, 2)
	if !scheduler.submit(q, priorityPrefetch, scheduledFetch{owner: owner, run: func() { order <- "prefetch" }}) {
		t.Fatal("submit prefetch")
	}
	if !scheduler.submit(nil, priorityDemand, scheduledFetch{owner: owner, run: func() { order <- "demand" }}) {
		t.Fatal("submit demand")
	}
	release()
	if got := []string{<-order, <-order}; !slices.Equal(got, []string{"demand", "prefetch"}) {
		t.Fatalf("execution order = %v, want [demand prefetch]", got)
	}
}

func TestFetchSchedulerServesTheReaderNearestAStallFirst(t *testing.T) {
	t.Parallel()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 1)
	full := scheduler.newQueue(func(seg int) time.Duration { return time.Minute + time.Duration(seg) })
	starving := scheduler.newQueue(func(seg int) time.Duration { return time.Second + time.Duration(seg) })
	release := parkWorker(t, scheduler, owner)
	order := make(chan string, 4)
	for seg := range 2 {
		run := func() { order <- "full" }
		scheduler.submit(full, priorityPrefetch, scheduledFetch{owner: owner, run: run, seg: seg})
	}
	for seg := range 2 {
		run := func() { order <- "starving" }
		scheduler.submit(starving, priorityPrefetch, scheduledFetch{owner: owner, run: run, seg: seg})
	}
	release()
	got := []string{<-order, <-order, <-order, <-order}
	if want := []string{"starving", "starving", "full", "full"}; !slices.Equal(got, want) {
		t.Fatalf("execution order = %v, want %v", got, want)
	}
}

func TestFetchSchedulerAlternatesEqualLeads(t *testing.T) {
	t.Parallel()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 1)
	a, b := scheduler.newQueue(zeroLead), scheduler.newQueue(zeroLead)
	release := parkWorker(t, scheduler, owner)
	order := make(chan string, 6)
	for range 3 {
		scheduler.submit(a, priorityPrefetch, scheduledFetch{owner: owner, run: func() { order <- "a" }})
		scheduler.submit(b, priorityPrefetch, scheduledFetch{owner: owner, run: func() { order <- "b" }})
	}
	release()
	got := make([]string, 6)
	for i := range got {
		got[i] = <-order
	}
	for i := 1; i < len(got); i++ {
		if got[i] == got[i-1] {
			t.Fatalf("execution order = %v, want the queues to alternate", got)
		}
	}
}

func TestFetchSchedulerBoundsConcurrency(t *testing.T) {
	t.Parallel()
	const workers = 3
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), workers)

	var active, peak atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 12)
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		if !scheduler.submit(nil, priorityDemand, scheduledFetch{owner: owner, run: func() {
			n := active.Add(1)
			for old := peak.Load(); n > old; old = peak.Load() {
				if peak.CompareAndSwap(old, n) {
					break
				}
			}
			started <- struct{}{}
			<-release
			active.Add(-1)
			wg.Done()
		}, drop: wg.Done}) {
			t.Fatal("submit demand")
		}
	}
	for range workers {
		<-started
	}
	close(release)
	wg.Wait()
	if got := peak.Load(); got != workers {
		t.Fatalf("peak concurrency = %d, want %d", got, workers)
	}
}

func TestFetchSchedulerKeepsOneWorkerForDemand(t *testing.T) {
	t.Parallel()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 2)
	q := scheduler.newQueue(zeroLead)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	defer close(release)
	for range 2 {
		scheduler.submit(q, priorityPrefetch, scheduledFetch{owner: owner, run: func() {
			started <- struct{}{}
			<-release
		}})
	}
	<-started
	ran := make(chan struct{})
	if !scheduler.submit(nil, priorityDemand, scheduledFetch{owner: owner, run: func() { close(ran) }}) {
		t.Fatal("submit demand")
	}
	<-ran
	if len(started) != 0 {
		t.Fatal("read-ahead took the worker kept for demand")
	}
}

func TestFetchSchedulerKeepsAllQueuedPrefetch(t *testing.T) {
	t.Parallel()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 1)
	q := scheduler.newQueue(zeroLead)
	release := parkWorker(t, scheduler, owner)
	var ran sync.WaitGroup
	for seg := range 4096 {
		ran.Add(1)
		if !scheduler.submit(q, priorityPrefetch, scheduledFetch{owner: owner, run: ran.Done, seg: seg}) {
			t.Fatalf("prefetch %d rejected", seg)
		}
	}
	release()
	ran.Wait()
}

func TestFetchSchedulerRemoveQueueDropsPending(t *testing.T) {
	t.Parallel()
	scheduler, _, owner := newTestScheduler(t, newTestRoot(t), 1)
	q := scheduler.newQueue(zeroLead)
	release := parkWorker(t, scheduler, owner)
	defer release()
	var dropped atomic.Int32
	for range 3 {
		scheduler.submit(q, priorityPrefetch, scheduledFetch{
			owner: owner,
			run:   func() { t.Error("a removed closure ran") },
			drop:  func() { dropped.Add(1) },
		})
	}
	scheduler.removeQueue(q)
	if got := dropped.Load(); got != 3 {
		t.Fatalf("dropped = %d, want 3", got)
	}
	if scheduler.submit(q, priorityPrefetch, scheduledFetch{owner: owner, run: func() {}}) {
		t.Fatal("a removed queue accepted a closure")
	}
}

func TestFetchSchedulerStopSettlesAcceptedTasks(t *testing.T) {
	t.Parallel()
	root := newTestRoot(t)
	scheduler, _, owner := newTestScheduler(t, root, 2)
	q := scheduler.newQueue(zeroLead)
	var accepted, settled atomic.Int64
	start := make(chan struct{})
	var submitters sync.WaitGroup
	for i := range 256 {
		submitters.Go(func() {
			<-start
			if submitEither(scheduler, q, i%2 == 0, scheduledFetch{
				owner: owner,
				run:   func() { settled.Add(1) },
				drop:  func() { settled.Add(1) },
			}) {
				accepted.Add(1)
			}
		})
	}
	close(start)
	stopped := make(chan error, 1)
	go func() { stopped <- root.Stop(context.WithoutCancel(t.Context())) }()
	submitters.Wait()
	if err := <-stopped; err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got, want := settled.Load(), accepted.Load(); got != want {
		t.Fatalf("settled tasks = %d, accepted = %d", got, want)
	}
}

func submitEither(s *FetchScheduler, q *prefetchQueue, demand bool, f scheduledFetch) bool {
	if demand {
		return s.submit(nil, priorityDemand, f)
	}
	return s.submit(q, priorityPrefetch, f)
}

// TestSchedulerRushedStopDropsQueued proves a stop whose budget is already
// spent still reaches Done and drops every queued closure unrun.
func TestSchedulerRushedStopDropsQueued(t *testing.T) {
	t.Parallel()
	root := task.NewRoot(t.Context(), "test", zerolog.Nop())
	scheduler, schedGroup, owner := newTestScheduler(t, root, 1)
	q := scheduler.newQueue(zeroLead)

	started := make(chan struct{})
	if !scheduler.submit(nil, priorityDemand, scheduledFetch{owner: owner, run: func() {
		close(started)
		<-schedGroup.Context().Done()
	}}) {
		t.Fatal("submit the blocking closure")
	}
	<-started
	const queued = 10
	var dropped, ran atomic.Int64
	for i := range queued {
		if !submitEither(scheduler, q, i%2 == 0, scheduledFetch{
			owner: owner,
			run:   func() { ran.Add(1) },
			drop:  func() { dropped.Add(1) },
		}) {
			t.Fatal("queue a closure")
		}
	}

	expired, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	cancel()
	_ = root.Stop(expired) // may report the rush; Done is what matters
	select {
	case <-root.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the root did not reach Done after a rushed stop")
	}
	if got := dropped.Load(); got != queued {
		t.Errorf("dropped = %d, want %d", got, queued)
	}
	if got := ran.Load(); got != 0 {
		t.Errorf("%d queued closures ran after the stop", got)
	}
	if snap := root.Snapshot(); len(snap) != 0 {
		t.Errorf("tasks left: %v", snap)
	}
}

// TestCloseWhileSubmittingRace stops the scheduler while submitters hammer it:
// every accepted closure is settled, and later submits are refused.
func TestCloseWhileSubmittingRace(t *testing.T) {
	t.Parallel()
	root := task.NewRoot(t.Context(), "test", zerolog.Nop())
	scheduler, schedGroup, owner := newTestScheduler(t, root, 2)
	q := scheduler.newQueue(zeroLead)

	var accepted, settled atomic.Int64
	var submitters sync.WaitGroup
	for i := range 8 {
		submitters.Go(func() {
			for schedGroup.Context().Err() == nil {
				if submitEither(scheduler, q, i%2 == 0, scheduledFetch{
					owner: owner,
					run:   func() { settled.Add(1) },
					drop:  func() { settled.Add(1) },
				}) {
					accepted.Add(1)
				}
			}
		})
	}
	stopped := make(chan error, 1)
	go func() { stopped <- root.Stop(context.WithoutCancel(t.Context())) }()
	submitters.Wait()
	if err := <-stopped; err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got, want := settled.Load(), accepted.Load(); got != want {
		t.Fatalf("settled = %d, accepted = %d", got, want)
	}
	if scheduler.submit(nil, priorityDemand, scheduledFetch{owner: owner, run: func() {}}) {
		t.Error("submit after stop was accepted")
	}
	if snap := root.Snapshot(); len(snap) != 0 {
		t.Errorf("tasks left: %v", snap)
	}
}
