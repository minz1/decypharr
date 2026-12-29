package outbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	DefaultBreakerWindow    = time.Hour
	DefaultBreakerThreshold = 5
)

type BreakerConfig struct {
	Window    time.Duration
	Threshold int
}

type BreakerState struct {
	Tripped   bool
	Distinct  int
	ClearsAt  time.Time
	Sightings []store.BreakerSighting
}

type Breaker struct {
	store     *store.Store
	window    time.Duration
	threshold int
	now       func() time.Time
	log       zerolog.Logger
}

func newBreaker(held *store.Store, config BreakerConfig, now func() time.Time, log zerolog.Logger) (*Breaker, error) {
	if config.Window < 0 || config.Threshold < 0 {
		return nil, errors.New("the breaker window and threshold are not negative")
	}
	if config.Window == 0 {
		config.Window = DefaultBreakerWindow
	}
	if config.Threshold == 0 {
		config.Threshold = DefaultBreakerThreshold
	}
	return &Breaker{store: held, window: config.Window, threshold: config.Threshold, now: now, log: log}, nil
}

func bucketKey(bucket string) string {
	parts := strings.Split(bucket, ":")
	for i := range parts {
		parts[i] = strings.ToLower(strings.TrimSpace(parts[i]))
	}
	return strings.Join(parts, ":")
}

func (b *Breaker) Record(ctx context.Context, sighting store.BreakerSighting) (BreakerState, error) {
	sighting.Bucket = bucketKey(sighting.Bucket)
	if sighting.SeenAt.IsZero() {
		sighting.SeenAt = b.now()
	}
	if _, err := b.store.RecordBreakerSighting(ctx, sighting); err != nil {
		return BreakerState{}, err
	}
	return b.Check(ctx, sighting.Bucket)
}

func (b *Breaker) Check(ctx context.Context, bucket string) (BreakerState, error) {
	bucket = bucketKey(bucket)
	sightings, err := b.store.ListBreakerSightings(ctx, bucket, b.now().Add(-b.window))
	if err != nil {
		return BreakerState{}, fmt.Errorf("check the breaker of %q: %w", bucket, err)
	}
	state := b.judge(sightings)
	if state.Tripped {
		b.report(bucket, state)
	}
	return state, nil
}

func (b *Breaker) judge(sightings []store.BreakerSighting) BreakerState {
	latest := map[string]time.Time{}
	for _, sighting := range sightings {
		key := subject(sighting)
		if sighting.SeenAt.After(latest[key]) {
			latest[key] = sighting.SeenAt
		}
	}
	state := BreakerState{Distinct: len(latest), Sightings: sightings, Tripped: len(latest) >= b.threshold}
	if !state.Tripped {
		return state
	}
	seen := make([]time.Time, 0, len(latest))
	for _, at := range latest {
		seen = append(seen, at)
	}
	slices.SortFunc(seen, time.Time.Compare)
	state.ClearsAt = seen[len(seen)-b.threshold].Add(b.window + time.Nanosecond)
	return state
}

func subject(sighting store.BreakerSighting) string {
	switch {
	case sighting.ItemID != "":
		return "item:" + sighting.ItemID
	case sighting.PlacementID != "":
		return "placement:" + sighting.Provider + "/" + sighting.PlacementID
	}
	return "sighting:" + strconv.FormatInt(sighting.ID, 10)
}

func (b *Breaker) report(bucket string, state BreakerState) {
	event := b.log.Warn()
	listed := event.CreateArray()
	for _, sighting := range state.Sightings {
		listed = listed.Dict(event.CreateDict().
			Str("source", string(sighting.Source)).
			Str("run_id", sighting.RunID).
			Str("item_id", sighting.ItemID).
			Str("provider", sighting.Provider).
			Str("placement_id", sighting.PlacementID).
			Str("reason", sighting.Reason).
			Time("seen_at", sighting.SeenAt))
	}
	event.Str("bucket", bucket).
		Int("distinct", state.Distinct).
		Int("threshold", b.threshold).
		Dur("window", b.window).
		Time("clears_at", state.ClearsAt).
		Array("sightings", listed).
		Msg("The circuit breaker is open")
}
