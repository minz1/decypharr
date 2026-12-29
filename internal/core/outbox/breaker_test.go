package outbox_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const breakerOpen = "The circuit breaker is open"

func sighting(source store.SightingSource, run, item string) store.BreakerSighting {
	return store.BreakerSighting{
		Bucket: reacquireOf("f1").TargetBucket(), Source: source, RunID: run, ItemID: item,
		Provider: providerName, PlacementID: "T-" + item, Reason: "missing " + item,
	}
}

func tripAt3(c *outbox.Config) {
	c.Breaker = outbox.BreakerConfig{Window: time.Hour, Threshold: 3}
	c.PollInterval = 24 * time.Hour
}

func (h *harness) sight(e *outbox.Executor, seen store.BreakerSighting) outbox.BreakerState {
	h.tb.Helper()
	state, err := e.Breaker().Record(h.tb.Context(), seen)
	if err != nil {
		h.tb.Fatal(err)
	}
	return state
}

func TestTheBreakerPausesReacquireUntilTheWindowSlides(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.clock = &clock{now: time.Now()}
		h.publish(itemID, episode("f1", "e01.mkv"))
		h.arr.imports = []arr.ImportedFile{imported(1, 31, 1, "/dl/e01.mkv")}
		first := h.executor(h.live, tripAt3)
		start := time.Now()
		h.sight(first, sighting(store.SightingAdmit, "run-1", "a"))
		after(10 * time.Minute)
		h.sight(first, sighting(store.SightingSweep, "run-2", "b"))
		if state := h.sight(first, sighting(store.SightingSweep, "run-3", "b")); state.Tripped || state.Distinct != 2 {
			t.Fatalf("one item sighted twice tripped: %+v", state)
		}
		after(10 * time.Minute)
		h.reopen()
		second := h.executor(h.live, tripAt3)
		state := h.sight(second, sighting(store.SightingStream, "run-4", "c"))
		if !state.Tripped || state.Distinct != 3 || !state.ClearsAt.Equal(start.Add(time.Hour+time.Nanosecond)) {
			t.Fatalf("state = %+v, want open until an hour after the first sighting", state)
		}
		h.expectProvenance(1)

		h.enqueue(reacquireOf("f1"))
		stop := h.run(second)
		defer stop()
		synctest.Wait()
		waiting := h.expectState(grab.IntentArrReacquire, store.IntentPending)
		if !waiting.NextAttemptAt.Equal(state.ClearsAt) || len(h.arr.reacquisitions()) != 0 {
			t.Fatalf("intent = %+v, reacquired %v", waiting, h.arr.reacquisitions())
		}
		h.expectProvenance(2)
		after(39 * time.Minute)
		h.expectState(grab.IntentArrReacquire, store.IntentPending)
		after(2 * time.Minute)
		h.expectState(grab.IntentArrReacquire, store.IntentDone)
		if got := h.arr.reacquisitions(); len(got) != 1 {
			t.Errorf("reacquired %v", got)
		}
	})
}

func (h *harness) expectProvenance(reports int) {
	h.tb.Helper()
	entries := h.logs.entries(h.tb, breakerOpen)
	if len(entries) != reports {
		h.tb.Fatalf("breaker reports = %d, want %d", len(entries), reports)
	}
	listed, ok := entries[reports-1]["sightings"].([]any)
	if !ok || len(listed) != 4 {
		h.tb.Fatalf("sightings = %v, want four", entries[reports-1]["sightings"])
	}
	want := []struct{ source, run, item string }{
		{"admit", "run-1", "a"}, {"sweep", "run-2", "b"}, {"sweep", "run-3", "b"}, {"stream", "run-4", "c"},
	}
	for i, expected := range want {
		got, isObject := listed[i].(map[string]any)
		if !isObject || got["source"] != expected.source || got["run_id"] != expected.run ||
			got["item_id"] != expected.item || got["provider"] != providerName ||
			got["placement_id"] != "T-"+expected.item || got["reason"] != "missing "+expected.item ||
			got["seen_at"] == nil {
			h.tb.Errorf("sighting %d = %v, want %+v", i, listed[i], expected)
		}
	}
}

func TestTheBreakerCountsDistinctSubjects(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	e := h.executor(tripAt3)
	bare := store.BreakerSighting{Bucket: "b", Source: store.SightingManual, Reason: "x"}
	placed := bare
	placed.Provider, placed.PlacementID = providerName, "T1"
	for _, step := range []struct {
		seen     store.BreakerSighting
		distinct int
	}{{placed, 1}, {placed, 1}, {bare, 2}, {bare, 3}} {
		if got := h.sight(e, step.seen); got.Distinct != step.distinct || got.Tripped != (step.distinct >= 3) {
			t.Errorf("state = %+v, want %d distinct", got, step.distinct)
		}
	}
	if other, err := e.Breaker().Check(t.Context(), "elsewhere"); err != nil || other.Tripped {
		t.Errorf("another bucket = %+v, %v", other, err)
	}
}

func TestTheBreakerHasDefaults(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	e := h.executor()
	for i := range outbox.DefaultBreakerThreshold {
		state := h.sight(e, sighting(store.SightingSweep, "run", string(rune('a'+i))))
		if state.Tripped != (i == outbox.DefaultBreakerThreshold-1) {
			t.Fatalf("sighting %d: %+v", i, state)
		}
	}
	h.clock.Advance(outbox.DefaultBreakerWindow + time.Second)
	if state, err := e.Breaker().Check(t.Context(), reacquireOf("f1").TargetBucket()); err != nil || state.Tripped {
		t.Errorf("an hour later = %+v, %v", state, err)
	}
}
