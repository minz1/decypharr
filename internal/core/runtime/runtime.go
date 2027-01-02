package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/fsutil"
	"github.com/sirrobot01/decypharr/internal/state"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/task/keyed"
)

type stage uint32

const (
	stageNew stage = iota + 1
	stageRunning
	stageStopped
)

func stageSuccessors(from stage) []stage {
	switch from {
	case stageNew:
		return []stage{stageRunning, stageStopped}
	case stageRunning:
		return []stage{stageStopped}
	case stageStopped:
	}
	return nil
}

type grabActors = keyed.Runner[string, message, flight]

type Runtime struct {
	config    Config
	store     *store.Store
	log       zerolog.Logger
	now       func() time.Time
	timing    Timing
	commander *api.StoreCommander
	executor  *outbox.Executor
	clients   []provider.Client
	stage     *state.Atomic[stage]
	timetable timetable
	accounts  accounts
	refusals  refusals
	items     itemLocks
	mounts    mounts
	parsing   chan struct{}
	fetching  chan struct{}
	changes   changes
	pruning   sync.Mutex
	repairs   *repairs

	begun chan struct{}

	mu        sync.Mutex
	abort     context.CancelFunc
	group     *task.Group
	actors    *grabActors
	startedAt time.Time
}

func New(config Config) (*Runtime, error) {
	config, err := config.withDefaults()
	if err != nil {
		return nil, fmt.Errorf("core runtime: %w", err)
	}
	r := &Runtime{
		config: config, store: config.Store, log: config.Logger, now: config.Now, timing: config.Timing,
		clients: config.Providers, stage: state.NewAtomic(stageNew, stageSuccessors),
		timetable: timetable{entries: map[string]appointment{}},
		accounts:  accounts{until: map[string]time.Time{}},
		refusals:  refusals{buckets: map[string]map[string]bool{}},
		items:     itemLocks{held: map[string]*itemLock{}},
		mounts:    mounts{held: map[string]mountHold{}},
		parsing:   make(chan struct{}, config.Limits.UsenetRuns),
		fetching:  make(chan struct{}, config.Limits.Downloads),
		changes:   changes{listeners: map[int]chan LibraryChange{}},
		repairs:   newRepairs(),
		begun:     make(chan struct{}),
	}
	r.commander, err = api.NewStoreCommander(api.CommanderConfig{
		Store: config.Store, Profiles: config.Profiles, DownloadRoot: config.DownloadRoot, Stager: config.Stager,
		Wake: r.woken, Now: config.Now, NewID: config.NewID, Logger: config.CommandLogger,
	})
	if err != nil {
		return nil, fmt.Errorf("core runtime: %w", err)
	}
	deleters := make([]outbox.ProviderClient, 0, len(config.Providers))
	for _, client := range config.Providers {
		deleters = append(deleters, client)
	}
	r.executor, err = outbox.New(outbox.Config{
		Store: config.Store, Profiles: config.Profiles, Arrs: config.Arrs, Providers: deleters,
		DownloadsRoot: config.DownloadRoot, Breaker: config.Outbox.Breaker, Backoff: config.Outbox.Backoff,
		MaxAttempts: config.Outbox.MaxAttempts, BatchSize: config.Outbox.BatchSize,
		PollInterval: config.Outbox.PollInterval, HandlerTimeout: config.Outbox.HandlerTimeout,
		Now: config.Now, Logger: config.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("core runtime: %w", err)
	}
	return r, nil
}

func (r *Runtime) Commander() *api.StoreCommander { return r.commander }

func (r *Runtime) Breaker() *outbox.Breaker { return r.executor.Breaker() }

func (r *Runtime) Run(ctx context.Context) error {
	if err := r.Start(ctx); err != nil {
		return err
	}
	return r.Wait(ctx)
}

func (r *Runtime) Wait(ctx context.Context) error {
	if r.running() == nil {
		return errors.New("wait for the core runtime: it is not running")
	}
	select {
	case <-ctx.Done():
	case <-r.running().Failed():
	case <-r.running().Context().Done():
	}
	bounded, cancel := task.Detached(ctx, r.timing.StopTimeout)
	defer cancel()
	err := r.Stop(bounded)
	if err != nil {
		r.log.Error().Err(err).Msg("The core did not stop cleanly; waiting for what still runs")
	}
	r.Drain()
	return err
}

func (r *Runtime) Drain() {
	<-r.begun
	if group := r.running(); group != nil {
		<-group.Done()
	}
}

func (r *Runtime) Start(ctx context.Context) error {
	starting, cancel := context.WithCancel(ctx)
	defer cancel()
	r.mu.Lock()
	first := r.stage.Transition(stageNew, stageRunning)
	if first {
		r.abort = cancel
	}
	r.mu.Unlock()
	if !first {
		return errors.New("start the core runtime: it was started before")
	}
	err := r.start(ctx, starting)
	close(r.begun)
	if err == nil && r.stage.Load() != stageRunning {
		err = errors.New("it was stopped while it started")
	}
	if err != nil {
		bounded, release := task.Detached(ctx, r.timing.StopTimeout)
		defer release()
		return fmt.Errorf("start the core runtime: %w", errors.Join(err, r.Stop(bounded)))
	}
	return nil
}

func (r *Runtime) start(living, ctx context.Context) error {
	if err := fsutil.MkdirShared(r.config.DownloadRoot, r.config.DirMode); err != nil {
		return fmt.Errorf("make the download root: %w", err)
	}
	root, err := r.openDownloadRoot()
	if err != nil {
		return err
	}
	if err = root.Close(); err != nil {
		return err
	}
	if err = r.executor.Recover(ctx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	group := task.NewRoot(living, "core", r.log)
	actors := keyed.New(group, "grabs", keyed.Handler[string, message, flight](&grabHandler{runtime: r}),
		keyed.Options[message]{Logger: r.log, Class: message.class, CoalesceKey: message.coalesceKey})
	r.mu.Lock()
	r.group, r.actors, r.startedAt = group, actors, r.now()
	r.mu.Unlock()
	if err = group.GoCritical("outbox", r.executor.Run); err != nil {
		return err
	}
	if err = r.wakeUnfinished(ctx); err != nil {
		return err
	}
	return r.schedulePasses(group)
}

func (r *Runtime) Stop(ctx context.Context) error {
	r.mu.Lock()
	stopping := r.stage.Transition(stageRunning, stageStopped) || r.stage.Load() == stageStopped
	abort := r.abort
	r.mu.Unlock()
	if !stopping || abort == nil {
		return errors.New("stop the core runtime: it is not running")
	}
	abort()
	select {
	case <-r.begun:
	case <-ctx.Done():
		return fmt.Errorf("stop the core runtime: it is still starting: %w", ctx.Err())
	}
	defer r.changes.close()
	group := r.running()
	if group == nil {
		return nil
	}
	return errors.Join(group.Stop(ctx), group.Err())
}

func (r *Runtime) running() *task.Group {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.group
}

func (r *Runtime) Actors() []keyed.Info {
	r.mu.Lock()
	actors := r.actors
	r.mu.Unlock()
	if actors == nil {
		return nil
	}
	return []keyed.Info{actors.Snapshot()}
}

func (r *Runtime) heldSince() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.startedAt
}

func (r *Runtime) woken(grabID string) {
	r.executor.Wake()
	r.send(grabID, message{signal: signalWake})
}

func (r *Runtime) send(grabID string, sent message) {
	r.mu.Lock()
	actors := r.actors
	r.mu.Unlock()
	if actors == nil {
		return
	}
	if err := actors.Send(grabID, sent); err != nil && !errors.Is(err, keyed.ErrStopped) {
		r.log.Warn().Err(err).Str("grab_id", grabID).Msg("Could not wake a grab; housekeeping wakes it again")
	}
}

func unfinished() []grab.Phase {
	return []grab.Phase{
		grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting, grab.PhaseProvider, grab.PhaseAwaitingLinks,
		grab.PhaseActing, grab.PhaseDeleting,
	}
}

func (r *Runtime) wakeUnfinished(ctx context.Context) error {
	held, err := r.store.ListGrabs(ctx, store.GrabFilter{Phases: unfinished()})
	if err != nil {
		return err
	}
	for _, snapshot := range held {
		if !r.timetable.booked(snapshot.State.ID) {
			r.send(snapshot.State.ID, message{signal: signalWake})
		}
	}
	return nil
}
