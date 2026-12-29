package reader

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/task"
)

type fetchPriority uint8

const (
	priorityPrefetch fetchPriority = iota
	priorityProbe
	priorityBulk
	priorityDemand
)

// scheduledFetch is one queued closure. owner is the group whose lease the
// closure runs under; drop settles the closure when it never runs.
type scheduledFetch struct {
	owner *task.Group
	run   func()
	drop  func()
	seg   int
}

// errSchedulerRequired is returned by NewStreamingReader without a shared
// scheduler: readers do not own workers.
var errSchedulerRequired = errors.New("streaming reader needs the service's fetch scheduler")

// errFetchClosurePanicked reports a scheduled closure that panicked; the
// scheduler's group logs it with the stack.
var errFetchClosurePanicked = errors.New("scheduled fetch closure panicked")

type prefetchQueue struct {
	tasks      []scheduledFetch
	probes     []scheduledFetch
	lead       func(seg int) time.Duration
	lastServed uint64
	removed    bool
}

// FetchScheduler bounds NNTP work across every reader sharing a client. Its
// workers are tasks of the group it was made on; the group's owner stops it.
type FetchScheduler struct {
	g          *task.Group
	mu         sync.Mutex
	demandWake sync.Cond
	anyWake    sync.Cond
	demand     []scheduledFetch
	bulk       []scheduledFetch
	queues     []*prefetchQueue
	served     uint64
	closed     bool
	workers    int
}

// NewFetchScheduler starts workers tasks on g, matching the real provider
// concurrency. It returns an error if workers < 1 or g refuses tasks.
func NewFetchScheduler(g *task.Group, workers int) (*FetchScheduler, error) {
	if workers < 1 {
		return nil, fmt.Errorf("fetch scheduler needs at least one worker, got %d", workers)
	}
	s := &FetchScheduler{g: g, workers: workers}
	s.demandWake.L = &s.mu
	s.anyWake.L = &s.mu
	if err := g.Go("closer", s.closeWhenStopped); err != nil {
		return nil, fmt.Errorf("start fetch scheduler closer: %w", err)
	}
	for i := range workers {
		allowPrefetch := workers == 1 || i > 0
		if err := g.Go("worker", func(ctx context.Context) error {
			return s.worker(ctx, allowPrefetch)
		}); err != nil {
			return nil, fmt.Errorf("start fetch worker: %w", err)
		}
	}
	return s, nil
}

func (s *FetchScheduler) closeWhenStopped(ctx context.Context) error {
	<-ctx.Done()
	s.mu.Lock()
	s.closed = true
	pending := slices.Concat(s.demand, s.bulk)
	s.demand, s.bulk = nil, nil
	for _, q := range s.queues {
		pending = append(pending, q.takeAll()...)
	}
	s.demandWake.Broadcast()
	s.anyWake.Broadcast()
	s.mu.Unlock()
	settleAll(pending)
	return nil
}

func (s *FetchScheduler) worker(ctx context.Context, allowPrefetch bool) error {
	for {
		f, ok := s.next(allowPrefetch)
		if !ok {
			return nil
		}
		s.execute(ctx, f)
	}
}

func (s *FetchScheduler) next(allowPrefetch bool) (scheduledFetch, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.closed {
		if len(s.demand) > 0 {
			return popFront(&s.demand), true
		}
		if !allowPrefetch {
			s.demandWake.Wait()
			continue
		}
		if len(s.bulk) > 0 {
			return popFront(&s.bulk), true
		}
		if q := s.probingLocked(); q != nil {
			return popFront(&q.probes), true
		}
		if q := s.mostUrgentLocked(); q != nil {
			s.served++
			q.lastServed = s.served
			return popFront(&q.tasks), true
		}
		s.anyWake.Wait()
	}
	return scheduledFetch{}, false
}

func (q *prefetchQueue) takeAll() []scheduledFetch {
	pending := slices.Concat(q.probes, q.tasks)
	q.probes, q.tasks = nil, nil
	return pending
}

func popFront(tasks *[]scheduledFetch) scheduledFetch {
	f := (*tasks)[0]
	(*tasks)[0] = scheduledFetch{}
	*tasks = (*tasks)[1:]
	return f
}

func (s *FetchScheduler) probingLocked() *prefetchQueue {
	for _, q := range s.queues {
		if len(q.probes) > 0 {
			return q
		}
	}
	return nil
}

func (s *FetchScheduler) mostUrgentLocked() *prefetchQueue {
	var best *prefetchQueue
	var bestLead time.Duration
	for _, q := range s.queues {
		if len(q.tasks) == 0 {
			continue
		}
		lead := q.lead(q.tasks[0].seg)
		if best == nil || lead < bestLead || (lead == bestLead && q.lastServed < best.lastServed) {
			best, bestLead = q, lead
		}
	}
	return best
}

// execute runs f under a lease on its owner, or drops it when the scheduler
// or the owner has stopped. A panic is logged with its stack and the closure
// is dropped, so the worker survives.
func (s *FetchScheduler) execute(ctx context.Context, f scheduledFetch) {
	if ctx.Err() != nil {
		f.settle()
		return
	}
	leave, err := f.owner.Enter("fetch")
	if err != nil {
		f.settle()
		return
	}
	defer leave()
	defer func() {
		if recovered := recover(); recovered != nil {
			stack := debug.Stack()
			failure := fmt.Errorf("%w: %v\n%s", errFetchClosurePanicked, recovered, stack)
			// The group logs a task's error; if it is stopping the log is lost.
			_ = s.g.Go("fetch-panic", func(context.Context) error { return failure })
			f.settle()
		}
	}()
	f.run()
}

func (f scheduledFetch) settle() {
	if f.drop != nil {
		f.drop()
	}
}

func settleAll(tasks []scheduledFetch) {
	for _, f := range tasks {
		f.settle()
	}
}

func (s *FetchScheduler) submit(q *prefetchQueue, priority fetchPriority, f scheduledFetch) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || (q != nil && q.removed) {
		return false
	}
	switch priority {
	case priorityDemand:
		s.demand = append(s.demand, f)
		s.demandWake.Signal()
	case priorityBulk:
		s.bulk = append(s.bulk, f)
	case priorityProbe:
		q.probes = append(q.probes, f)
	case priorityPrefetch:
		q.tasks = append(q.tasks, f)
	}
	s.anyWake.Signal()
	return true
}

func (s *FetchScheduler) newQueue(lead func(seg int) time.Duration) *prefetchQueue {
	q := &prefetchQueue{lead: lead}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queues = append(s.queues, q)
	return q
}

func (s *FetchScheduler) clearQueue(q *prefetchQueue) {
	s.mu.Lock()
	pending := q.takeAll()
	s.mu.Unlock()
	settleAll(pending)
}

func (s *FetchScheduler) removeQueue(q *prefetchQueue) {
	s.mu.Lock()
	q.removed = true
	s.queues = slices.DeleteFunc(s.queues, func(queued *prefetchQueue) bool { return queued == q })
	s.mu.Unlock()
	s.clearQueue(q)
}
