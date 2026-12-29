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
	draining  sync.Mutex
	orphaned  atomic.Bool
}

func New(config Config) (*Executor, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Executor{
		store: config.Store, profiles: config.Profiles, arrs: map[string]ArrClient{},
		providers: map[string]ProviderClient{}, root: filepath.Clean(config.DownloadsRoot),
		batch: config.BatchSize, poll: config.PollInterval, timeout: config.HandlerTimeout,
		now: config.Now, log: config.Logger, wake: make(chan struct{}, 1),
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

func (e *Executor) Run(ctx context.Context) error {
	if err := e.Recover(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	for ctx.Err() == nil {
		wait := e.poll
		if err := e.Drain(ctx); err == nil {
			wait = e.untilDue(ctx)
		} else if ctx.Err() == nil {
			e.log.Error().Err(err).Msg("Could not drain the outbox")
		}
		e.sleep(ctx, wait)
	}
	return nil
}

func (e *Executor) Recover(ctx context.Context) error {
	e.draining.Lock()
	defer e.draining.Unlock()
	return e.recover(ctx)
}

func (e *Executor) Drain(ctx context.Context) error {
	e.draining.Lock()
	defer e.draining.Unlock()
	if e.orphaned.Swap(false) {
		if err := e.recover(ctx); err != nil {
			e.orphaned.Store(true)
			return err
		}
	}
	for ctx.Err() == nil {
		leased, err := e.store.LeaseDueIntents(ctx, e.now(), e.batch)
		if err != nil {
			return fmt.Errorf("lease due intents: %w", err)
		}
		if len(leased) == 0 {
			return nil
		}
		e.deliver(ctx, leased)
	}
	return ctx.Err()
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
	due, found, err := e.store.NextIntentDueAt(ctx)
	if err != nil || !found {
		return e.poll
	}
	return max(0, min(e.poll, due.Sub(e.now())))
}

func (e *Executor) deliver(ctx context.Context, leased []store.OutboxIntent) {
	lanes := map[string][]store.OutboxIntent{}
	for _, held := range leased {
		lanes[lane(held.Intent)] = append(lanes[lane(held.Intent)], held)
	}
	var running sync.WaitGroup
	for _, queued := range lanes {
		running.Go(func() {
			for _, held := range queued {
				e.dispatch(ctx, held)
			}
		})
	}
	running.Wait()
}

func lane(intent grab.Intent) string {
	switch intent.Kind {
	case grab.IntentArrFail, grab.IntentArrReacquire:
		return "arr:" + intent.Arr
	case grab.IntentProviderDelete:
		return "provider:" + intent.Target().Bucket()
	case grab.IntentDirCleanup:
	}
	return "filesystem"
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
	if stopping && chosen.action != actAck && chosen.action != actCancel {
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
	case actRetry, actDefer:
		_, _, err = e.store.RetryIntent(ctx, held.ID, next, chosen.reason, now)
	}
	e.report(held, chosen, next)
	if err != nil {
		e.orphaned.Store(true)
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
