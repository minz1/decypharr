package repair

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

func (f *outageFixture) deferReinserts(hashes ...string) {
	backend, ok := f.service.backend.(*removedProviderBackend)
	if !ok {
		panic("outage fixture without its backend")
	}
	backend.reinsert = func(entry *storage.Entry) error {
		if slices.Contains(hashes, entry.InfoHash) {
			return &DeferredError{Until: time.Now().Add(time.Hour), Refusal: errors.New("another refused")}
		}
		return errors.New("no replacement")
	}
}

func allHashes(size int) []string {
	hashes := make([]string, size)
	for i := range hashes {
		hashes[i] = outageHash(i)
	}
	return hashes
}

func hosterBucket() Bucket { return Bucket{Provider: "rd", Class: ClassHosterLink} }

func TestADeferredSweepLeavesTheBreakerAndTheArrAlone(t *testing.T) {
	t.Parallel()
	const size = 20
	f := newOutageFixture(t, size, config.RepairConfig{})
	f.downRange(0, size)
	f.deferReinserts(allHashes(size)...)

	for range 2 {
		run := f.sweep(t.Context(), nil)
		if run.Stats.Broken != 0 || run.Stats.Unknown != size || run.Stats.Held != 0 {
			t.Fatalf("stats = %+v, want every entry unknown", run.Stats)
		}
	}

	if f.requests() != 0 {
		t.Fatalf("reacquisitions = %#v, want none", f.reacquirer.requests)
	}
	if status := f.service.BreakerStatus(); len(status) != 0 {
		t.Fatalf("breaker = %+v, want every bucket closed", status)
	}
	if n := f.service.breaker.windowCount(hosterBucket()); n != 0 {
		t.Fatalf("failure samples = %d, want 0", n)
	}
	h := f.health(t, 0)
	if h.Status != storage.HealthUnknown || h.FailureReason != reasonReinsertDeferred || len(h.BrokenFiles) != 0 {
		t.Fatalf("health = %+v, want unknown and reinsert_deferred", h)
	}
}

func TestADeferredEntryIsOutOfTheBreakersScale(t *testing.T) {
	t.Parallel()
	f := newOutageFixture(t, 5, config.RepairConfig{})
	f.downRange(0, 3)
	f.deferReinserts(outageHash(0), outageHash(1))
	candidates, err := f.service.enumerateCandidates(t.Context(), f.service.cfg())
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(f.entries))
	for _, entry := range f.entries {
		names = append(names, entry.Name)
	}

	batch, err := f.service.probeCandidates(t.Context(), &storage.RepairRun{ID: "run"}, candidates, names,
		newErrorCache(), RunOptions{}, true, healPolicy{confirm: true, sweep: true})
	if err != nil {
		t.Fatal(err)
	}

	if batch.probed["rd"] != 3 || batch.samples["rd"] != (sweepSample{probed: 3, broken: 1}) {
		t.Fatalf("probed = %d, sample = %+v; want the two deferred entries left out",
			batch.probed["rd"], batch.samples["rd"])
	}
}

func sweepHeldEntry(t *testing.T, deferred bool) (*storage.EntryHealth, *storage.EntryHealth, []BucketStatus) {
	t.Helper()
	f := newOutageFixture(t, 100, config.RepairConfig{})
	f.trip(t)
	before := f.health(t, 0)
	if before.Status != storage.HealthHeld {
		t.Fatalf("setup: health = %+v, want held", before)
	}
	f.downRange(0, 2)
	if deferred {
		f.deferReinserts(outageHash(0))
	}
	f.markUpDirty(t)

	f.sweep(t.Context(), nil)

	return before, f.health(t, 0), f.service.BreakerStatus()
}

func TestAHeldEntryWhoseReinsertWaitsStaysInTheBacklog(t *testing.T) {
	t.Parallel()
	_, drained, closed := sweepHeldEntry(t, false)
	if drained.Status == storage.HealthHeld || len(closed) != 0 {
		t.Fatalf("control: health = %s, breaker = %+v; want the drain over", drained.Status, closed)
	}

	before, h, status := sweepHeldEntry(t, true)

	if h.Status != storage.HealthHeld || h.HeldBucket != hosterBucket().String() {
		t.Fatalf("health = %+v, want it still held", h)
	}
	if !h.HeldAt.Equal(before.HeldAt) || len(h.BrokenFiles) != 1 {
		t.Fatalf("health = %+v, want the hold as it was", h)
	}
	if len(status) != 1 || status[0].State != string(breakerReleasing) {
		t.Fatalf("breaker = %+v, want the bucket still releasing", status)
	}
}
