package outbox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	defaultBatchSize      = 16
	defaultPollInterval   = 30 * time.Second
	defaultHandlerTimeout = 2 * time.Minute
	reasonShuttingDown    = "the executor is shutting down"
)

type ProviderClient interface {
	Provider() string
	AccountID() string
	DeleteTorrent(ctx context.Context, placement outcome.PlacementContext) outcome.Observation
}

type Config struct {
	Store          *store.Store
	Profiles       profile.Registry
	Arrs           map[string]ArrClient
	Providers      []ProviderClient
	DownloadsRoot  string
	Breaker        BreakerConfig
	Backoff        Backoff
	MaxAttempts    MaxAttempts
	BatchSize      int
	PollInterval   time.Duration
	HandlerTimeout time.Duration
	Now            func() time.Time
	Logger         zerolog.Logger
}

type Executor struct {
	store     *store.Store
	profiles  profile.Registry
	arrs      map[string]ArrClient
	providers map[string]ProviderClient
	root      string
	breaker   *Breaker
	backoff   Backoff
	attempts  MaxAttempts
	batch     int
	poll      time.Duration
	timeout   time.Duration
	now       func() time.Time
	log       zerolog.Logger
	wake      chan struct{}
	driving   chan struct{}
	orphaning sync.Mutex
	orphans   map[int64]struct{}
}

func New(config Config) (*Executor, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	driving := make(chan struct{}, 1)
	driving <- struct{}{}
	e := &Executor{
		store: config.Store, profiles: config.Profiles, arrs: map[string]ArrClient{},
		providers: map[string]ProviderClient{}, root: filepath.Clean(config.DownloadsRoot),
		batch: config.BatchSize, poll: config.PollInterval, timeout: config.HandlerTimeout,
		now: config.Now, log: config.Logger, wake: make(chan struct{}, 1), driving: driving,
		orphans: map[int64]struct{}{},
	}
	if err := e.configure(config); err != nil {
		return nil, fmt.Errorf("outbox executor: %w", err)
	}
	return e, nil
}

func (e *Executor) configure(config Config) error {
	if e.store == nil {
		return errors.New("no store")
	}
	if !filepath.IsAbs(config.DownloadsRoot) || filepath.Dir(e.root) == e.root {
		return fmt.Errorf("the downloads root %q is not an absolute directory below /", config.DownloadsRoot)
	}
	if e.batch < 0 || e.poll < 0 || e.timeout < 0 {
		return errors.New("the batch size, poll interval and handler timeout are not negative")
	}
	if e.batch == 0 {
		e.batch = defaultBatchSize
	}
	if e.poll == 0 {
		e.poll = defaultPollInterval
	}
	if e.timeout == 0 {
		e.timeout = defaultHandlerTimeout
	}
	maps.Copy(e.arrs, config.Arrs)
	for _, client := range config.Providers {
		if client == nil {
			return errors.New("a provider client is nil")
		}
		bucket := grab.PlacementKey{Provider: client.Provider(), AccountID: client.AccountID()}.Bucket()
		if _, taken := e.providers[bucket]; taken {
			return fmt.Errorf("two provider clients for %q", bucket)
		}
		e.providers[bucket] = client
	}
	var breakerErr, backoffErr, attemptsErr error
	e.breaker, breakerErr = newBreaker(e.store, config.Breaker, e.now, e.log)
	e.backoff, backoffErr = config.Backoff.withDefaults()
	e.attempts, attemptsErr = config.MaxAttempts.withDefaults()
	return errors.Join(breakerErr, backoffErr, attemptsErr)
}

func (e *Executor) Breaker() *Breaker { return e.breaker }

func (e *Executor) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Executor) acquire(ctx context.Context) error {
	select {
	case <-e.driving:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Executor) release() { e.driving <- struct{}{} }

func (e *Executor) Run(ctx context.Context) error {
	if err := e.acquire(ctx); err != nil {
		return nil
	}
	defer e.release()
	if err := e.recover(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	if err := e.schedule(ctx, false); ctx.Err() == nil {
		return err
	}
	return nil
}

func (e *Executor) Recover(ctx context.Context) error {
	if err := e.acquire(ctx); err != nil {
		return err
	}
	defer e.release()
	return e.recover(ctx)
}

func (e *Executor) Drain(ctx context.Context) error {
	if err := e.acquire(ctx); err != nil {
		return err
	}
	defer e.release()
	return e.schedule(ctx, true)
}

func (e *Executor) schedule(ctx context.Context, untilIdle bool) error {
	var (
		workers sync.WaitGroup
		running atomic.Int64
	)
	defer workers.Wait()
	for ctx.Err() == nil {
		busy := running.Load()
		leased, err := e.lease(ctx)
		if err != nil && (untilIdle || ctx.Err() != nil) {
			return err
		}
		for _, held := range leased {
			running.Add(1)
			workers.Go(func() {
				defer e.Wake()
				defer running.Add(-1)
				e.dispatch(ctx, held)
			})
		}
		switch {
		case err != nil:
			e.log.Error().Err(err).Msg("Could not drain the outbox")
			e.sleep(ctx, e.poll)
		case len(leased) == e.batch:
		case untilIdle && busy == 0 && len(leased) == 0:
			return nil
		default:
			e.sleep(ctx, e.untilDue(ctx))
		}
	}
	return ctx.Err()
}

func (e *Executor) lease(ctx context.Context) ([]store.OutboxIntent, error) {
	if err := e.requeueOrphans(ctx); err != nil {
		return nil, fmt.Errorf("requeue unsettled intents: %w", err)
	}
	leased, err := e.store.LeaseDuePerBucket(ctx, e.now(), e.batch)
	if err != nil {
		return nil, fmt.Errorf("lease due intents: %w", err)
	}
	return leased, nil
}

func (e *Executor) orphan(id int64) {
	e.orphaning.Lock()
	defer e.orphaning.Unlock()
	e.orphans[id] = struct{}{}
}

func (e *Executor) requeueOrphans(ctx context.Context) error {
	e.orphaning.Lock()
	defer e.orphaning.Unlock()
	now := e.now()
	for id := range e.orphans {
		next := now.Add(e.backoff.Base)
		if _, _, err := e.store.RetryIntent(ctx, id, next, "the decision could not be stored", now); err != nil {
			return err
		}
		delete(e.orphans, id)
	}
	return nil
}

func (e *Executor) recover(ctx context.Context) error {
	recovered, err := e.store.RecoverRunningIntents(ctx, e.now())
	if err != nil {
		return fmt.Errorf("recover running intents: %w", err)
	}
	for _, held := range recovered {
		e.describe(e.log.Info(), held).Str("state", string(held.State)).Msg("Recovered an interrupted intent")
	}
	return nil
}

func (e *Executor) sleep(ctx context.Context, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-e.wake:
	case <-timer.C:
	}
}

func (e *Executor) untilDue(ctx context.Context) time.Duration {
	due, found, err := e.store.NextBucketDueAt(ctx)
	if err != nil || !found {
		return e.poll
	}
	return max(0, min(e.poll, due.Sub(e.now())))
}

func (e *Executor) dispatch(ctx context.Context, held store.OutboxIntent) {
	if ctx.Err() != nil {
		e.settle(ctx, held, retry(reasonShuttingDown))
		return
	}
	bounded, stop := context.WithTimeout(ctx, e.timeout)
	defer stop()
	e.settle(ctx, held, e.decide(bounded, held))
}

func (e *Executor) decide(ctx context.Context, held store.OutboxIntent) decision {
	switch held.Intent.Kind {
	case grab.IntentArrFail:
		return e.arrFail(ctx, held)
	case grab.IntentProviderDelete:
		return e.providerDelete(ctx, held)
	case grab.IntentDirCleanup:
		return e.dirCleanup(held)
	case grab.IntentArrReacquire:
		return e.reacquire(ctx, held)
	}
	return dead("unknown intent kind")
}

func (e *Executor) settle(ctx context.Context, held store.OutboxIntent, chosen decision) {
	stopping := ctx.Err() != nil
	ctx = context.WithoutCancel(ctx)
	now := e.now()
	next := now
	switch chosen.action {
	case actRetry:
		if !stopping && held.Attempts >= e.attempts.of(held.Intent.Kind) {
			chosen.action, chosen.reason = actDead, "out of attempts, last: "+chosen.reason
		}
		next = now.Add(e.backoff.Delay(held.Attempts))
	case actDefer:
		next = chosen.until
		if !next.After(now) {
			next = now.Add(e.backoff.Base)
		}
	case actAck, actCancel, actDead:
	}
	if stopping && chosen.action != actAck && chosen.action != actCancel && chosen.action != actDefer {
		chosen.action, next = actRetry, now
	}
	var err error
	switch chosen.action {
	case actAck:
		_, _, err = e.store.AckIntent(ctx, held.ID, now)
	case actCancel:
		_, _, err = e.store.CancelIntent(ctx, held.ID, chosen.reason, now)
	case actDead:
		_, _, err = e.store.DeadLetterIntent(ctx, held.ID, chosen.reason, now)
	case actDefer:
		_, _, err = e.store.DeferIntent(ctx, held.ID, next, chosen.reason, now)
	case actRetry:
		_, _, err = e.store.RetryIntent(ctx, held.ID, next, chosen.reason, now)
	}
	e.report(held, chosen, next)
	if err != nil {
		e.orphan(held.ID)
		e.describe(e.log.WithLevel(zerolog.ErrorLevel), held).Err(err).Str("decision", chosen.action.String()).
			Msg("Could not store an outbox decision; the intent will be recovered and run again")
	}
}

func (e *Executor) report(held store.OutboxIntent, chosen decision, next time.Time) {
	level := zerolog.InfoLevel
	switch chosen.action {
	case actRetry, actDefer:
		level = zerolog.WarnLevel
	case actDead:
		level = zerolog.ErrorLevel
	case actAck, actCancel:
	}
	event := e.describe(e.log.WithLevel(level), held).
		Str("decision", chosen.action.String()).
		Str("detail", chosen.reason)
	if chosen.action == actRetry || chosen.action == actDefer {
		event = event.Time("next_attempt", next)
	}
	event.Msg("Outbox decision")
}

func (e *Executor) describe(event *zerolog.Event, held store.OutboxIntent) *zerolog.Event {
	intent := held.Intent
	target := intent.Target()
	provider := intent.Provider
	if provider == "" {
		provider = target.Provider
	}
	return event.Int64("intent_id", held.ID).
		Str("kind", string(intent.Kind)).
		Str("grab_id", intent.GrabID).
		Str("item_id", intent.ItemID).
		Str("arr", intent.Arr).
		Str("provider", provider).
		Str("placement_id", target.ProviderTorrentID).
		Stringer("verdict", intent.Verdict).
		Str("reason", intent.Reason).
		Int("attempts", held.Attempts)
}
