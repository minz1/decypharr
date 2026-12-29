package repair

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	debridTypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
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

func (f *outageFixture) addToFolder(t *testing.T, i int, provider, file string) {
	t.Helper()
	hash, name := outageHash(i), f.entries[0].Name
	entry := &storage.Entry{
		InfoHash: hash, Name: name, Protocol: config.ProtocolTorrent, ActiveProvider: provider,
		Files: map[string]*storage.File{file: {ID: "id-" + file, Name: file, InfoHash: hash}},
		Providers: map[string]*storage.ProviderEntry{
			provider: {
				Provider: provider, ID: provider + "-" + name, Status: debridTypes.TorrentStatusDownloaded,
				Files: map[string]*storage.ProviderFile{file: {Link: "https://" + provider + "/" + file}},
			},
		},
	}
	if err := f.store.AddOrUpdate(entry); err != nil {
		t.Fatal(err)
	}
}

func TestADeferredProviderInAMixedFolderIsNotCountedForAnother(t *testing.T) {
	t.Parallel()
	f := newOutageFixture(t, 1, config.RepairConfig{})
	f.addToFolder(t, 100, "broken", "broken.mkv")
	f.addToFolder(t, 101, "fine", "fine.mkv")
	f.client.set(false, outageHash(0), outageHash(100))
	f.deferReinserts(outageHash(0))
	candidates, err := f.service.enumerateCandidates(t.Context(), f.service.cfg())
	if err != nil {
		t.Fatal(err)
	}

	batch, err := f.service.probeCandidates(t.Context(), &storage.RepairRun{ID: "run"}, candidates,
		[]string{f.entries[0].Name}, newErrorCache(), RunOptions{}, true, healPolicy{confirm: true, sweep: true})
	if err != nil {
		t.Fatal(err)
	}

	if h := f.health(t, 0); h.FileCount != 3 || h.Status != storage.HealthBroken {
		t.Fatalf("setup: health = %+v, want a broken folder of three files", h)
	}
	for provider, want := range map[string]struct {
		probed int
		sample sweepSample
	}{
		"rd":     {},
		"broken": {probed: 1, sample: sweepSample{probed: 1, broken: 1}},
		"fine":   {probed: 1, sample: sweepSample{probed: 1}},
	} {
		if batch.probed[provider] != want.probed || batch.samples[provider] != want.sample {
			t.Errorf("%s: probed = %d, sample = %+v; want %d, %+v",
				provider, batch.probed[provider], batch.samples[provider], want.probed, want.sample)
		}
	}
}

func TestJudgedProvidersSkipsInconclusiveProvider(t *testing.T) {
	t.Parallel()
	results := []fileResult{
		{provider: "broken", broken: true},
		{provider: "timedout"},
		{provider: "healthy", healthy: true},
	}
	got := judgedProviders(results)
	if !slices.Equal(got, []string{"broken", "healthy"}) {
		t.Fatalf("judgedProviders = %v, want [broken healthy]", got)
	}
}
