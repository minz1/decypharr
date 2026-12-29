package reader

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sirrobot01/decypharr/internal/nntp"
)

const demandFetchTimeout = 60 * time.Second

var errDemandTimeout = fmt.Errorf("segment fetch took longer than %s: %w", demandFetchTimeout, context.DeadlineExceeded)

type fetchLease struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	unpace context.CancelFunc
	urgent bool
	ended  bool
	timer  *time.Timer
}

func newFetchLease(parent context.Context) *fetchLease {
	ctx, cancel := context.WithCancelCause(parent)
	pace, unpace := context.WithCancel(ctx)
	return &fetchLease{ctx: nntp.WithPace(ctx, pace), cancel: cancel, unpace: unpace}
}

func (l *fetchLease) raiseLocked() {
	l.urgent = true
	l.unpace()
}

func (l *fetchLease) armLocked() {
	if l.urgent && !l.ended && l.timer == nil {
		l.timer = time.AfterFunc(demandFetchTimeout, func() { l.cancel(errDemandTimeout) })
	}
}

func (l *fetchLease) endLocked() {
	l.ended = true
	if l.timer != nil {
		l.timer.Stop()
	}
	l.cancel(nil)
}

func endedErr(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), errDemandTimeout) {
		return errDemandTimeout
	}
	return ctx.Err()
}

type fetchPromise struct {
	done  chan struct{}
	err   error
	lease *fetchLease
}

func newFetchPromise(lease *fetchLease) *fetchPromise {
	return &fetchPromise{done: make(chan struct{}), lease: lease}
}

type demandFetch struct {
	segIdx   int
	workload nntp.Workload
	promise  *fetchPromise
	waiters  int
	started  bool
	settled  bool
}

type segmentWait struct {
	segIdx  int
	promise *fetchPromise
	fetch   *demandFetch
}

type requiredSegments struct {
	sf     *SegmentFetcher
	waits  []segmentWait
	urgent bool
}

func (sf *SegmentFetcher) require(ctx context.Context, startSeg, endSeg int) *requiredSegments {
	workload := PriorityFrom(ctx).workload()
	required := &requiredSegments{sf: sf, urgent: workload == nntp.WorkloadStreamDemand}
	sf.inFlightMu.Lock()
	defer sf.inFlightMu.Unlock()
	for segIdx := startSeg; segIdx <= endSeg; segIdx++ {
		if sf.cache.GetState(segIdx) != StateOnDisk {
			required.waits = append(required.waits, sf.joinLocked(segIdx, workload))
		}
	}
	return required
}

func (sf *SegmentFetcher) joinLocked(segIdx int, workload nntp.Workload) segmentWait {
	urgent := workload == nntp.WorkloadStreamDemand
	fetch := sf.demand[segIdx]
	if fetch == nil {
		if promise := sf.inFlight[segIdx]; promise != nil {
			if urgent {
				promise.lease.raiseLocked()
				promise.lease.armLocked()
			}
			return segmentWait{segIdx: segIdx, promise: promise}
		}
		fetch = sf.queueDemandLocked(segIdx, workload)
	} else if urgent {
		sf.promoteLocked(fetch)
	}
	fetch.waiters++
	return segmentWait{segIdx: segIdx, promise: fetch.promise, fetch: fetch}
}

func (sf *SegmentFetcher) queueDemandLocked(segIdx int, workload nntp.Workload) *demandFetch {
	lease := newFetchLease(sf.ctx)
	fetch := &demandFetch{segIdx: segIdx, workload: workload, promise: newFetchPromise(lease)}
	sf.demand[segIdx] = fetch
	priority := priorityBulk
	if workload == nntp.WorkloadStreamDemand {
		lease.raiseLocked()
		priority = priorityDemand
	}
	sf.submitDemandLocked(fetch, priority)
	return fetch
}

func (sf *SegmentFetcher) submitDemandLocked(fetch *demandFetch, priority fetchPriority) {
	run := func() { sf.runDemand(fetch) }
	drop := func() { sf.settleDemand(fetch, ErrCacheClosed) }
	if sf.submit(nil, priority, fetch.segIdx, run, drop) {
		return
	}
	err := sf.ctx.Err()
	if err == nil {
		err = ErrCacheClosed
	}
	sf.settleDemandLocked(fetch, err)
}

func (sf *SegmentFetcher) promoteLocked(fetch *demandFetch) {
	lease := fetch.promise.lease
	if lease.urgent || fetch.settled {
		return
	}
	lease.raiseLocked()
	if fetch.started {
		lease.armLocked()
		return
	}
	sf.submitDemandLocked(fetch, priorityDemand)
}

func (sf *SegmentFetcher) runDemand(fetch *demandFetch) {
	lease := fetch.promise.lease
	sf.inFlightMu.Lock()
	if fetch.started || fetch.settled {
		sf.inFlightMu.Unlock()
		return
	}
	fetch.started = true
	lease.armLocked()
	sf.inFlightMu.Unlock()

	err := sf.fetchWithRetryDirect(lease.ctx, fetch.segIdx, fetch.workload)
	if err != nil && lease.ctx.Err() != nil {
		err = endedErr(lease.ctx)
	}
	sf.settleDemand(fetch, err)
}

func (sf *SegmentFetcher) settleDemand(fetch *demandFetch, err error) {
	sf.inFlightMu.Lock()
	defer sf.inFlightMu.Unlock()
	sf.settleDemandLocked(fetch, err)
}

func (sf *SegmentFetcher) settleDemandLocked(fetch *demandFetch, err error) {
	if fetch.settled {
		return
	}
	fetch.settled = true
	fetch.promise.err = err
	fetch.promise.lease.endLocked()
	if sf.demand[fetch.segIdx] == fetch {
		delete(sf.demand, fetch.segIdx)
	}
	close(fetch.promise.done)
}

func (sf *SegmentFetcher) leaveLocked(fetch *demandFetch) {
	fetch.waiters--
	if fetch.waiters > 0 || fetch.settled {
		return
	}
	if !fetch.started {
		sf.settleDemandLocked(fetch, context.Canceled)
		return
	}
	delete(sf.demand, fetch.segIdx)
	fetch.promise.lease.cancel(nil)
}

func (r *requiredSegments) wait(ctx context.Context) error {
	defer r.leave()
	for _, w := range r.waits {
		if err := r.waitOne(ctx, w); err != nil {
			return err
		}
	}
	return nil
}

func (r *requiredSegments) waitOne(ctx context.Context, w segmentWait) error {
	for {
		var raised <-chan struct{}
		if !r.urgent {
			raised = PriorityFrom(ctx).raised()
		}
		select {
		case <-w.promise.done:
			return r.outcome(ctx, w)
		case <-raised:
			r.promote()
		case <-ctx.Done():
			return ctx.Err()
		case <-r.sf.ctx.Done():
			return r.sf.ctx.Err()
		}
	}
}

func (r *requiredSegments) outcome(ctx context.Context, w segmentWait) error {
	err := w.promise.err
	if err == nil || w.fetch != nil || errors.Is(err, errDemandTimeout) {
		return err
	}
	return r.sf.Fetch(ctx, w.segIdx)
}

func (r *requiredSegments) promote() {
	r.urgent = true
	r.sf.inFlightMu.Lock()
	defer r.sf.inFlightMu.Unlock()
	for _, w := range r.waits {
		if w.fetch != nil {
			r.sf.promoteLocked(w.fetch)
			continue
		}
		w.promise.lease.raiseLocked()
		w.promise.lease.armLocked()
	}
}

func (r *requiredSegments) leave() {
	r.sf.inFlightMu.Lock()
	defer r.sf.inFlightMu.Unlock()
	for _, w := range r.waits {
		if w.fetch != nil {
			r.sf.leaveLocked(w.fetch)
		}
	}
}
