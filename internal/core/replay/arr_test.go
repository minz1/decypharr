package replay_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	tripThreshold  = 3
	tripWindow     = time.Hour
	keepFailed     = 48 * time.Hour
	repairInterval = 5 * time.Minute
	signalLimit    = time.Minute
	breakerOpen    = "The circuit breaker is open"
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
	waitSignal(t, "Sonarr held on "+route, signalLimit, hanging)
	if route == failedRoute && s.arr.failed(hash) != 1 {
		t.Fatalf("Sonarr recorded %d failures before crash, want 1", s.arr.failed(hash))
	}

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

func waitSignal(t *testing.T, what string, limit time.Duration, ch <-chan struct{}) {
	t.Helper()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("%s did not happen within %s", what, limit)
	case <-t.Context().Done():
		t.Fatalf("%s cancelled: %v", what, t.Context().Err())
	}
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

type recordedRepair struct {
	run    runtime.RepairRun
	report runtime.RepairReport
	err    error
}

type repairObserver struct {
	mu      sync.Mutex
	records []recordedRepair
}

func (o *repairObserver) onRepair(run runtime.RepairRun, report runtime.RepairReport, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.records = append(o.records, recordedRepair{run: run, report: report, err: err})
}

func (o *repairObserver) findSource(source store.SightingSource) (recordedRepair, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, rec := range o.records {
		if rec.run.Source == source {
			return rec, true
		}
	}
	return recordedRepair{}, false
}

func TestEverySightingThatTripsTheBreakerIsTraced(t *testing.T) {
	t.Parallel()
	observer := &repairObserver{}
	setup := func(s *stack) {
		s.breaker = outbox.BreakerConfig{Window: tripWindow, Threshold: tripThreshold}
		s.timing.RepairInterval = repairInterval
		s.adjust = func(cfg *runtime.Config) {
			cfg.OnRepair = observer.onRepair
		}
	}
	replay(t, setup, func(t *testing.T, s *stack) {
		hashes := []string{infohash(1), infohash(2), infohash(3), infohash(4)}
		for _, hash := range hashes {
			s.submit(hash, showName+"."+hash[len(hash)-1:], tvCategory)
		}
		s.await("every grab completes", time.Hour, s.completes(hashes...))
		since := time.Now()

		runs, bucket := triggerBreakerThroughEntryPoints(t, s, observer, hashes)
		sightings := loadAndVerifySightings(t, s, bucket, since, hashes, runs)
		verifyBreakerTripLog(t, s, bucket, hashes, sightings)
	})
}

func triggerBreakerThroughEntryPoints(
	t *testing.T, s *stack, observer *repairObserver, hashes []string,
) (map[string]store.SightingSource, string) {
	t.Helper()
	runs := map[string]store.SightingSource{}

	// Entry point 1: manual repair via ReserveRepair(SightingManual), matching StartRepair/CheckItem.
	s.rd.kill(hashes[0])
	s.rd.kill(hashes[1])
	reserved, err := s.runtime.ReserveRepair(store.SightingManual)
	if err != nil {
		t.Fatalf("reserve manual repair: %v", err)
	}
	manualReport, err := reserved.Run(t.Context(), hashes[0], hashes[1])
	if err != nil {
		t.Fatalf("manual repair: %v", err)
	}
	if manualReport.RunID != reserved.ID() || len(manualReport.Tripped) != 0 {
		t.Fatalf("manual repair report = %+v (reserved %s), want untripped run", manualReport, reserved.ID())
	}
	runs[manualReport.RunID] = store.SightingManual

	// Entry point 2: scheduled housekeeping sweep (Timing.RepairInterval -> SightingSweep).
	s.rd.kill(hashes[2])
	s.rd.kill(hashes[3])
	var sweep recordedRepair
	s.await("scheduled repair sweep trips the breaker", 2*repairInterval, func() bool {
		rec, found := observer.findSource(store.SightingSweep)
		if found {
			sweep = rec
		}
		return found
	})
	if sweep.err != nil {
		t.Fatalf("scheduled sweep repair failed: %v", sweep.err)
	}
	if len(sweep.report.Tripped) != 1 {
		t.Fatalf("scheduled sweep tripped %q, want one bucket", sweep.report.Tripped)
	}
	runs[sweep.report.RunID] = store.SightingSweep
	return runs, sweep.report.Tripped[0]
}

func loadAndVerifySightings(
	t *testing.T, s *stack, bucket string, since time.Time, hashes []string, runs map[string]store.SightingSource,
) []store.BreakerSighting {
	t.Helper()
	sightings, err := s.store.ListBreakerSightings(t.Context(), bucket, since)
	if err != nil {
		t.Fatal(err)
	}
	seenBySource := make(map[store.SightingSource]map[string]bool)
	for _, sighting := range sightings {
		placement := s.rd.idsOf(sighting.ItemID)
		if runs[sighting.RunID] != sighting.Source || sighting.Provider != rdName ||
			len(placement) != 1 || sighting.PlacementID != placement[0] {
			t.Errorf("the sighting %+v lost its provenance (runs %v, placements %q)", sighting, runs, placement)
		}
		if seenBySource[sighting.Source] == nil {
			seenBySource[sighting.Source] = map[string]bool{}
		}
		seenBySource[sighting.Source][sighting.ItemID] = true
	}
	for _, hash := range hashes[:2] {
		if !seenBySource[store.SightingManual][hash] {
			t.Errorf("manual item %s has no manual breaker sighting in %+v", hash, sightings)
		}
	}
	for _, hash := range hashes[2:] {
		if !seenBySource[store.SightingSweep][hash] {
			t.Errorf("sweep item %s has no sweep breaker sighting in %+v", hash, sightings)
		}
	}
	return sightings
}

type sightingIdentity struct {
	source      string
	runID       string
	itemID      string
	provider    string
	placementID string
}

func verifyBreakerTripLog(
	t *testing.T, s *stack, bucket string, hashes []string, sightings []store.BreakerSighting,
) {
	t.Helper()
	trips := s.trips()
	if len(trips) == 0 {
		t.Fatalf("no structured log says the breaker opened\n%s", s.logs)
	}
	first := trips[0]
	storedByIdentity := make(map[sightingIdentity]int64, len(sightings))
	for _, held := range sightings {
		key := sightingIdentity{
			source:      string(held.Source),
			runID:       held.RunID,
			itemID:      held.ItemID,
			provider:    held.Provider,
			placementID: held.PlacementID,
		}
		storedByIdentity[key] = held.ID
	}
	matchedIDs := map[int64]bool{}
	loggedBySource := map[string]map[string]bool{}
	var maxLoggedID int64
	for _, logged := range first.Sightings {
		key := sightingIdentity{
			source:      logged.Source,
			runID:       logged.RunID,
			itemID:      logged.ItemID,
			provider:    logged.Provider,
			placementID: logged.PlacementID,
		}
		id, ok := storedByIdentity[key]
		if !ok {
			t.Errorf("the trip log names a sighting the store does not hold: %+v", logged)
			continue
		}
		if matchedIDs[id] {
			t.Errorf("the trip log repeated sighting id %d: %+v", id, logged)
			continue
		}
		matchedIDs[id] = true
		maxLoggedID = max(maxLoggedID, id)
		if loggedBySource[logged.Source] == nil {
			loggedBySource[logged.Source] = map[string]bool{}
		}
		loggedBySource[logged.Source][logged.ItemID] = true
	}
	for _, held := range sightings {
		if held.ID <= maxLoggedID && !matchedIDs[held.ID] {
			t.Errorf("the trip log omitted sighting %+v that existed when the breaker opened", held)
		}
	}
	for _, hash := range hashes[:2] {
		if !loggedBySource[string(store.SightingManual)][hash] {
			t.Errorf("the trip log omitted manual sighting for %s: %+v", hash, first.Sightings)
		}
	}
	if first.Bucket != bucket || len(loggedBySource[string(store.SightingSweep)]) == 0 ||
		len(matchedIDs) < tripThreshold {
		t.Errorf("the trip log = %+v (matched %d, bySource %v), want complete trip set in %s",
			first, len(matchedIDs), loggedBySource, bucket)
	}
}
