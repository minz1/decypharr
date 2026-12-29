package replay_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	tripThreshold = 3
	tripWindow    = time.Hour
	keepFailed    = 48 * time.Hour
	breakerOpen   = "The circuit breaker is open"
)

func TestARejectedTorrentReachesSonarrExactlyOnceAcrossACrash(t *testing.T) {
	t.Parallel()
	for name, route := range map[string]string{
		"before Sonarr read its history":    historyRoute,
		"after Sonarr recorded the failure": failedRoute,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			replay(t, nil, func(t *testing.T, s *stack) {
				replayRejectedAcrossCrash(t, s, route)
			})
		})
	}
}

func replayRejectedAcrossCrash(t *testing.T, s *stack, route string) {
	t.Helper()
	hash := infohash(1)
	s.rd.script(hash, release{reject: true})
	hanging := s.arr.hold(route)
	s.submit(hash, showName, tvCategory)
	<-hanging

	failed := s.grabOf(hash).State
	if failed.Phase != grab.PhaseFailed {
		t.Fatalf("the rejected grab is %s, want failed", failed.Phase)
	}
	s.stop()
	s.arr.release()
	s.arr.answer(http.StatusInternalServerError)
	s.start()

	s.await("the arr_fail is delivered", time.Hour, func() bool {
		owed := s.intents(grab.IntentArrFail)
		return len(owed) == 1 && owed[0].State == store.IntentDone
	})
	pass(keepFailed)
	assertRejectedDeliveredOnce(t, s, hash, failed.ID)
}

func assertRejectedDeliveredOnce(t *testing.T, s *stack, hash, grabID string) {
	t.Helper()
	if told := s.arr.allFailed(); len(told) != 1 || told[hash] != 1 {
		t.Errorf("Sonarr was told %v failed, want %s exactly once", told, hash)
	}
	if rejected := s.rd.rejections(); len(rejected) != 1 {
		t.Errorf("Real-Debrid refused %d adds, want one", len(rejected))
	}
	if row, listed := s.listing(hash); !listed || row.State != "error" {
		t.Errorf("qBittorrent lists %+v (listed %t) %s after the failure, want it failed",
			row, listed, keepFailed)
	}
	s.remove(hash)
	s.await("the failed grab is gone", time.Minute, func() bool {
		_, found := s.grab(grabID)
		return !found
	})
	if _, listed := s.listing(hash); listed {
		t.Error("qBittorrent still lists the failed grab Sonarr deleted")
	}
	if told := s.arr.failed(hash); told != 1 {
		t.Errorf("Sonarr was told %d times, want once", told)
	}
}

// tripLog is the part of the breaker's structured log line that names what tripped it.
type tripLog struct {
	Message   string `json:"message"`
	Bucket    string `json:"bucket"`
	Sightings []struct {
		Source      string `json:"source"`
		RunID       string `json:"run_id"`
		ItemID      string `json:"item_id"`
		Provider    string `json:"provider"`
		PlacementID string `json:"placement_id"`
	} `json:"sightings"`
}

func (s *stack) trips() []tripLog {
	s.tb.Helper()
	var out []tripLog
	for line := range strings.Lines(s.logs.String()) {
		var entry tripLog
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Message == breakerOpen {
			out = append(out, entry)
		}
	}
	return out
}

func TestEverySightingThatTripsTheBreakerIsTraced(t *testing.T) {
	t.Parallel()
	setup := func(s *stack) { s.breaker = outbox.BreakerConfig{Window: tripWindow, Threshold: tripThreshold} }
	replay(t, setup, func(t *testing.T, s *stack) {
		hashes := []string{infohash(1), infohash(2), infohash(3), infohash(4)}
		for _, hash := range hashes {
			s.submit(hash, showName+"."+hash[len(hash)-1:], tvCategory)
		}
		s.await("every grab completes", time.Hour, s.completes(hashes...))
		for _, hash := range hashes {
			s.rd.kill(hash)
		}
		since := time.Now()

		runs, bucket := triggerBreakerRepairs(t, s, hashes)
		sightings := loadAndVerifySightings(t, s, bucket, since, len(hashes), runs)
		verifyBreakerTripLog(t, s, bucket, sightings)
	})
}

func triggerBreakerRepairs(t *testing.T, s *stack, hashes []string) (map[string]store.SightingSource, string) {
	t.Helper()
	runs := map[string]store.SightingSource{}
	var tripped []string
	for i, source := range []store.SightingSource{store.SightingAdmit, store.SightingSweep} {
		report, err := s.runtime.Repair(t.Context(), source, hashes[2*i], hashes[2*i+1])
		if err != nil {
			t.Fatalf("the %s repair: %v", source, err)
		}
		runs[report.RunID] = source
		tripped = append(tripped, report.Tripped...)
	}
	if len(tripped) != 1 {
		t.Fatalf("the repairs tripped %q, want one bucket", tripped)
	}
	return runs, tripped[0]
}

func loadAndVerifySightings(
	t *testing.T, s *stack, bucket string, since time.Time, wantCount int, runs map[string]store.SightingSource,
) []store.BreakerSighting {
	t.Helper()
	sightings, err := s.store.ListBreakerSightings(t.Context(), bucket, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(sightings) != wantCount {
		t.Fatalf("the store holds %d sightings, want %d: %+v", len(sightings), wantCount, sightings)
	}
	for _, sighting := range sightings {
		placement := s.rd.idsOf(sighting.ItemID)
		if runs[sighting.RunID] != sighting.Source || sighting.Provider != rdName ||
			len(placement) != 1 || sighting.PlacementID != placement[0] {
			t.Errorf("the sighting %+v lost its provenance (runs %v, placements %q)", sighting, runs, placement)
		}
	}
	return sightings
}

func verifyBreakerTripLog(t *testing.T, s *stack, bucket string, sightings []store.BreakerSighting) {
	t.Helper()
	trips := s.trips()
	if len(trips) == 0 {
		t.Fatalf("no structured log says the breaker opened\n%s", s.logs)
	}
	first := trips[0]
	sources := map[string]bool{}
	for _, logged := range first.Sightings {
		sources[logged.Source] = true
		if !slices.ContainsFunc(sightings, func(held store.BreakerSighting) bool {
			return string(held.Source) == logged.Source && held.RunID == logged.RunID &&
				held.ItemID == logged.ItemID && held.Provider == logged.Provider &&
				held.PlacementID == logged.PlacementID
		}) {
			t.Errorf("the trip log names a sighting the store does not hold: %+v", logged)
		}
	}
	if first.Bucket != bucket || len(first.Sightings) < tripThreshold || len(sources) != 2 {
		t.Errorf("the trip log = %+v, want %d sightings from both sources in %s", first, tripThreshold, bucket)
	}
}
