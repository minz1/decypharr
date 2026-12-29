package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/store"
)

var ErrRepairRunning = errors.New("a repair run is already running")

type RepairRun struct {
	ID        string
	Source    store.SightingSource
	StartedAt time.Time
}

type repairs struct {
	slot chan struct{}

	mu        sync.Mutex
	active    *RepairRun
	stop      context.CancelFunc
	cancelled bool
}

func newRepairs() *repairs { return &repairs{slot: make(chan struct{}, 1)} }

func (s *repairs) try(run RepairRun) bool {
	select {
	case s.slot <- struct{}{}:
		s.occupy(run)
		return true
	default:
		return false
	}
}

func (s *repairs) wait(ctx context.Context, run RepairRun) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.slot <- struct{}{}:
		s.occupy(run)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *repairs) occupy(run RepairRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active, s.stop, s.cancelled = &run, nil, false
}

func (s *repairs) start(stop context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop = stop
	if s.cancelled {
		stop()
	}
}

func (s *repairs) release() {
	s.mu.Lock()
	s.active, s.stop, s.cancelled = nil, nil, false
	s.mu.Unlock()
	<-s.slot
}

func (s *repairs) cancel() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return false
	}
	s.cancelled = true
	if s.stop != nil {
		s.stop()
	}
	return true
}

func (s *repairs) running() (RepairRun, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return RepairRun{}, false
	}
	return *s.active, true
}

type RepairReservation struct {
	runtime *Runtime
	run     RepairRun
	once    sync.Once
}

func (r *Runtime) ReserveRepair(source store.SightingSource) (*RepairReservation, error) {
	run := r.newRepairRun(source)
	if !r.repairs.try(run) {
		return nil, ErrRepairRunning
	}
	return &RepairReservation{runtime: r, run: run}, nil
}

func (r *RepairReservation) ID() string { return r.run.ID }

func (r *RepairReservation) Release() { r.once.Do(r.runtime.repairs.release) }

func (r *RepairReservation) Run(ctx context.Context, itemIDs ...string) (RepairReport, error) {
	defer r.Release()
	return r.runtime.runRepair(ctx, r.run, itemIDs)
}

func (r *Runtime) ActiveRepair() (RepairRun, bool) { return r.repairs.running() }

func (r *Runtime) CancelRepair() bool { return r.repairs.cancel() }
