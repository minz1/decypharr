package store

import (
	"slices"
	"testing"
	"time"
)

func TestBreakerSightings(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	record := func(bucket, item string, second int) BreakerSighting {
		t.Helper()
		given := BreakerSighting{
			Bucket: bucket, Source: SightingSweep, RunID: "run", ItemID: item, Provider: "realdebrid",
			PlacementID: torrent, Reason: why, SeenAt: clockAt(second),
		}
		kept, err := s.RecordBreakerSighting(t.Context(), given)
		given.ID = kept.ID
		if err != nil || kept != given || kept.ID <= 0 {
			t.Fatalf("recorded %+v, %v; want %+v", kept, err, given)
		}
		return kept
	}
	late, early := record("a", "late", 9), record("a", "early", 5)
	tied := record("a", "tied", 5)
	record("a", "old", 4)
	record("b", "other", 9)
	got, err := s.ListBreakerSightings(t.Context(), "a", clockAt(5))
	if want := []BreakerSighting{early, tied, late}; err != nil || !slices.Equal(got, want) {
		t.Errorf("sightings = %+v, %v; want %+v", got, err, want)
	}
	if all, listErr := s.ListBreakerSightings(t.Context(), "a", time.Time{}); listErr != nil || len(all) != 4 {
		t.Errorf("all sightings = %+v, %v", all, listErr)
	}
	for name, given := range map[string]BreakerSighting{
		"no bucket": {Source: SightingAdmit, Reason: why, SeenAt: clockAt(1)},
		"no source": {Bucket: "a", Reason: why, SeenAt: clockAt(1)},
		"no reason": {Bucket: "a", Source: SightingStream, SeenAt: clockAt(1)},
		"no time":   {Bucket: "a", Source: SightingManual, Reason: why},
	} {
		if kept, recordErr := s.RecordBreakerSighting(t.Context(), given); recordErr == nil {
			t.Errorf("%s was recorded: %+v", name, kept)
		}
	}
}

func TestPruneLedger(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	for _, id := range []string{"b", "a", "c"} {
		publish(t, s, published(id))
	}
	mark := func(id string, second, since, seen int) {
		t.Helper()
		entry, err := s.MarkUnreferenced(t.Context(), id, clockAt(second))
		if want := (PruneLedgerEntry{id, clockAt(since), clockAt(seen)}); err != nil || entry != want {
			t.Errorf("marked %+v, %v; want %+v", entry, err, want)
		}
	}
	mark("c", 4, 4, 4)
	mark("b", 5, 5, 5)
	mark("a", 5, 5, 5)
	mark("b", 9, 5, 9)
	mark("b", 7, 5, 9)
	mark("b", 2, 5, 9)
	ledger, err := s.ListPruneLedger(t.Context())
	want := []PruneLedgerEntry{
		{"c", clockAt(4), clockAt(4)}, {"a", clockAt(5), clockAt(5)}, {"b", clockAt(5), clockAt(9)},
	}
	if err != nil || !slices.Equal(ledger, want) {
		t.Errorf("ledger = %+v, %v; want %+v", ledger, err, want)
	}
	for _, cleared := range []bool{true, false} {
		if got, clearErr := s.ClearUnreferenced(t.Context(), "b"); clearErr != nil || got != cleared {
			t.Errorf("ClearUnreferenced = %v, %v; want %v", got, clearErr, cleared)
		}
	}
	mark("b", 20, 20, 20)
	_, err = s.MarkUnreferenced(t.Context(), "missing", clockAt(5))
	wantMissing(t, err, "marking an unknown item")
	if _, err = s.MarkUnreferenced(t.Context(), "a", time.Time{}); err == nil {
		t.Error("marked without a time")
	}
}
