package outbox_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
	"github.com/sirrobot01/decypharr/internal/core/provider/torbox"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func (h *harness) link(target, name string) {
	h.tb.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		h.tb.Fatal(err)
	}
	if err := os.Symlink(target, name); err != nil {
		h.tb.Fatal(err)
	}
}

func (h *harness) expectFile(path string) {
	h.tb.Helper()
	if _, err := os.Stat(path); err != nil {
		h.tb.Errorf("%s was removed: %v", path, err)
	}
}

func TestDirCleanupNeverLeavesTheRootThroughASymlink(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		arrange func(h *harness, outside string)
	}{
		"a linked category": {func(h *harness, outside string) { h.link(outside, filepath.Join(h.root, "tv")) }},
		"a relative linked category": {func(h *harness, _ string) {
			h.link("../outside", filepath.Join(h.root, "tv"))
		}},
		"a linked grab directory": {func(h *harness, outside string) {
			h.link(filepath.Join(outside, "g1"), filepath.Join(h.root, "tv", "g1"))
		}},
		"a linked root": {func(h *harness, outside string) { h.link(outside, h.root) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			outside := filepath.Join(filepath.Dir(h.root), "outside")
			kept := h.files(filepath.Join(outside, "g1"))
			test.arrange(h, outside)
			dir := filepath.Join(h.root, "tv", "g1")
			if name == "a linked root" {
				dir = filepath.Join(h.root, "g1")
			}
			h.enqueue(cleanupOf("g1", dir))
			h.drain(h.executor())
			h.expectState(grab.IntentDirCleanup, store.IntentDead)
			h.expectFile(kept)
		})
	}
}

func TestDirCleanupRemovesLinksWithoutFollowingThem(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	kept := h.files(filepath.Join(filepath.Dir(h.root), "mount"))
	dir := filepath.Join(h.root, "shows", "g1")
	h.link(kept, filepath.Join(dir, "episode.mkv"))
	h.link("shows", filepath.Join(h.root, "tv"))
	h.enqueue(cleanupOf("g1", filepath.Join(h.root, "tv", "g1")))
	h.drain(h.executor())
	h.expectState(grab.IntentDirCleanup, store.IntentDone)
	h.expectFile(kept)
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("the grab directory remains: %v", err)
	}
}

func TestDirCleanupOfAMissingDirectoryIsDone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.files(h.root)
	h.enqueue(cleanupOf("g1", filepath.Join(h.root, "tv", "g1")))
	h.drain(h.executor())
	h.expectState(grab.IntentDirCleanup, store.IntentDone)
}

func TestARetryDuringTheHistoryLookupStopsTheBlocklist(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	st := h.rejected("g1")
	var posts int
	remote := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			return
		}
		h.clock.Advance(time.Second)
		h.step(st, grab.RetryRequested{At: h.clock.Now()})
		_, _ = io.WriteString(w, `{"totalRecords":1,"records":[{"id":4,"downloadId":"hash-g1","eventType":"grabbed"}]}`)
	})
	h.drain(h.executor(func(c *outbox.Config) {
		c.Arrs = map[string]outbox.ArrClient{sonarr: arrClient(t, "http://sonarr", inProcess{remote})}
	}))
	if posts != 0 {
		t.Errorf("blocklisted a retried grab with %d posts", posts)
	}
	h.expectState(grab.IntentArrFail, store.IntentCancelled)
}

func (h *harness) torbox(routes providertest.Routes) (*providertest.Wire, outbox.ProviderClient) {
	h.tb.Helper()
	wire := providertest.Serve(h.tb, routes)
	config := wire.Config()
	config.Name, config.AccountID, config.Now = providerName, account, h.clock.Now
	client, err := torbox.New(config)
	if err != nil {
		h.tb.Fatal(err)
	}
	return wire, client
}

const (
	torboxQueue          = "GET /api/queued/getqueued"
	torboxList           = "GET /api/torrents/mylist"
	torboxDelete         = "POST /api/torrents/controltorrent"
	torboxQueueControl   = "POST /api/queued/controlqueued"
	promotedHash         = "0123456789abcdef0123456789abcdef01234567"
	torboxEmpty          = `{"success":true,"error":null,"detail":"","data":[]}`
	torboxAccepted       = `{"success":true,"error":null,"detail":"","data":null}`
	torboxPromotedListed = `{"success":true,"error":null,"detail":"","data":[` +
		`{"id":77,"hash":"0123456789ABCDEF0123456789ABCDEF01234567","name":"a","size":1},` +
		`{"id":88,"hash":"0123456789abcdef0123456789abcdef01234567","name":"b","size":1},` +
		`{"id":99,"hash":"ffff","name":"c","size":1}]}`
)

func TestAQueuedHashDeleteNeverTakesAReferencedTorrent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	wire, client := h.torbox(providertest.Routes{
		torboxQueue:  {providertest.OK(torboxEmpty)},
		torboxList:   {providertest.OK(torboxPromotedListed), providertest.OK(torboxEmpty)},
		torboxDelete: {providertest.OK(torboxAccepted)},
	})
	h.attach("keeper", "88")
	h.admit("ghost", grab.ProtocolTorrent)
	abandoned := grab.PlacementKey{
		Provider: providerName, AccountID: account, ProviderTorrentID: "queued-hash:" + promotedHash,
	}
	h.enqueue(grab.DeleteOrphanPlacement("ghost", abandoned, "abandoned"))
	h.clock.Advance(time.Hour)
	h.drain(h.executor(func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{client} }))

	sent := wire.Requests(torboxDelete)
	if len(sent) != 1 || sent[0].Body != `{"all":false,"operation":"delete","torrent_id":77}` {
		t.Errorf("active deletes = %+v, want only torrent 77", sent)
	}
	if got := wire.Requests(torboxQueueControl); len(got) != 0 {
		t.Errorf("withdrew %+v", got)
	}
	got := map[string]store.IntentState{}
	for _, intent := range h.intents(grab.IntentProviderDelete) {
		got[intent.Intent.Target().ProviderTorrentID] = intent.State
	}
	want := map[string]store.IntentState{"queued-hash:" + promotedHash: store.IntentDone, "77": store.IntentDone}
	if len(got) != len(want) || got["77"] != want["77"] ||
		got["queued-hash:"+promotedHash] != store.IntentDone {
		t.Errorf("deletes = %v, want %v", got, want)
	}
}

func TestAQueuedHashDeleteWaitsForACompleteListing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, client := h.torbox(providertest.Routes{
		torboxQueue: {providertest.OK(torboxEmpty)},
		torboxList:  {providertest.Status(http.StatusBadGateway, "")},
	})
	abandoned := grab.PlacementKey{
		Provider: providerName, AccountID: account, ProviderTorrentID: "queued-hash:" + promotedHash,
	}
	h.enqueue(grab.DeleteOrphanPlacement("ghost", abandoned, "abandoned"))
	h.clock.Advance(time.Hour)
	h.drain(h.executor(func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{client} }))
	h.expectState(grab.IntentProviderDelete, store.IntentPending)
}

func TestSuccessfulTorBoxQueueWithdrawalLeavesActiveTorrentsAlone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	queued := `{"success":true,"error":null,"detail":"","data":[{"id":55,"hash":"` + promotedHash + `","name":"q"}]}`
	wire, client := h.torbox(providertest.Routes{
		torboxQueue:        {providertest.OK(queued)},
		torboxQueueControl: {providertest.OK(torboxAccepted)},
		torboxList:         {providertest.OK(torboxPromotedListed)},
		torboxDelete:       {providertest.OK(torboxAccepted)},
	})
	abandoned := grab.PlacementKey{
		Provider: providerName, AccountID: account, ProviderTorrentID: "queued-hash:" + promotedHash,
	}
	h.enqueue(grab.DeleteOrphanPlacement("ghost", abandoned, "abandoned"))
	h.drain(h.executor(func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{client} }))

	h.expectState(grab.IntentProviderDelete, store.IntentDone)
	if got := wire.Requests(torboxQueueControl); len(got) != 1 {
		t.Errorf("queue controls = %+v, want 1 withdrawal", got)
	}
	if got := wire.Requests(torboxList); len(got) != 0 {
		t.Errorf("listed active torrents after queue withdrawal: %+v", got)
	}
	if got := wire.Requests(torboxDelete); len(got) != 0 {
		t.Errorf("deleted active torrents after queue withdrawal: %+v", got)
	}
}

func TestAnAlreadyDeletedTorrentOfARemovedGrabIsAcked(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, client := h.torbox(providertest.Routes{
		torboxDelete: {providertest.Status(http.StatusNotFound, "")},
		torboxList:   {providertest.OK(torboxEmpty)},
	})
	st := h.attach("g1", "42")
	h.clock.Advance(time.Hour)
	h.step(st, grab.DeleteRequested{At: h.clock.Now()})
	if _, err := h.store.DeleteGrab(t.Context(), st.ID); err != nil {
		t.Fatal(err)
	}
	h.drain(h.executor(func(c *outbox.Config) {
		c.Providers = []outbox.ProviderClient{client}
		c.MaxAttempts.ProviderDelete = 1
	}))
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
}

func TestAFreshTorrentOfARemovedGrabStillRespectsTheSettleWindow(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, client := h.torbox(providertest.Routes{
		torboxDelete: {providertest.Status(http.StatusNotFound, ""), providertest.Status(http.StatusNotFound, "")},
		torboxList:   {providertest.OK(torboxEmpty), providertest.OK(torboxEmpty)},
	})
	st := h.attach("g1", "42")
	h.step(st, grab.DeleteRequested{At: h.clock.Now()})
	if _, err := h.store.DeleteGrab(t.Context(), st.ID); err != nil {
		t.Fatal(err)
	}
	e := h.executor(func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{client} })
	h.drain(e)
	h.expectState(grab.IntentProviderDelete, store.IntentPending)
	h.clock.Advance(time.Hour)
	h.drain(e)
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
}

func TestATimedOutDeleteStillHoldsItsPlacement(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	submitting := h.step(h.admit("g1", grab.ProtocolTorrent), grab.SubmitStarted{At: h.clock.Now()})
	h.enqueue(grab.DeleteOrphanPlacement("gone", key(), "test"))
	h.provider.script = []func(outcome.PlacementContext) outcome.Observation{
		func(p outcome.PlacementContext) outcome.Observation { return outcome.TransientError(p, "timed out") },
	}
	e := h.executor()
	h.drain(e)
	h.expectState(grab.IntentProviderDelete, store.IntentPending)
	if _, err := h.store.AttachPlacement(t.Context(), h.placement(submitting, "T1")); err == nil {
		t.Error("attached a torrent whose delete may still happen")
	}
	h.clock.Advance(time.Hour)
	h.drain(e)
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
	if _, err := h.store.AttachPlacement(t.Context(), h.placement(submitting, "T1")); err != nil {
		t.Errorf("after the delete ended: %v", err)
	}
}

func TestABareNameBelongsToTheDeeperFileThatClaimsIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.publish(itemID, episode("f1", "01.flac"), episode("f2", "Disc1/01.flac"))
	h.enqueue(reacquireOf("f1"))
	h.arr.imports = []arr.ImportedFile{imported(1, 31, 1, "/dl/x/Disc1/01.flac")}
	h.drain(h.executor())
	if got := h.arr.reacquisitions(); len(got) != 0 {
		t.Errorf("reacquired %+v", got)
	}
	h.expectState(grab.IntentArrReacquire, store.IntentDead)
}

func (h *harness) interrupted(checkpoint string) {
	h.tb.Helper()
	kept := h.enqueue(reacquireOf("f1"))
	if _, err := h.store.LeaseDueIntents(h.tb.Context(), h.clock.Now(), 1); err != nil {
		h.tb.Fatal(err)
	}
	if _, saved, err := h.store.SetIntentCheckpoint(h.tb.Context(), kept.ID, checkpoint, h.clock.Now()); err != nil ||
		!saved {
		h.tb.Fatal(saved, err)
	}
	if _, _, err := h.store.RetryIntent(h.tb.Context(), kept.ID, h.clock.Now(), "down", h.clock.Now()); err != nil {
		h.tb.Fatal(err)
	}
}

func TestAStaleReacquireDeletesNothing(t *testing.T) {
	t.Parallel()
	prepared := `{"file_id":31,"media_ids":[1],"monitored_episode_ids":[1],"prepared":true}`
	deleted := `{"file_id":31,"media_ids":[1],"prepared":true,"deleted":true}`
	for name, test := range map[string]struct {
		recovered, removed bool
		checkpoint         string
		want               store.IntentState
		reacquired         int
		restored           int
	}{
		"the item recovered":           {true, false, "", store.IntentCancelled, 0, 0},
		"the file was deleted":         {false, true, "", store.IntentCancelled, 0, 0},
		"recovered before the delete":  {true, false, prepared, store.IntentCancelled, 0, 1},
		"recovered after the delete":   {true, false, deleted, store.IntentDone, 1, 0},
		"row deleted after the delete": {false, true, deleted, store.IntentDone, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			file := episode("f1", "e01.mkv")
			file.Deleted = test.removed
			h.publish(itemID, file)
			if test.recovered {
				item, _, err := h.store.GetLibraryItem(t.Context(), itemID)
				if err != nil {
					t.Fatal(err)
				}
				h.mark(item, false)
			}
			h.arr.imports = []arr.ImportedFile{imported(1, 31, 1, "/dl/e01.mkv")}
			if test.checkpoint == "" {
				h.enqueue(reacquireOf("f1"))
			} else {
				h.interrupted(test.checkpoint)
			}
			h.drain(h.executor())
			h.expectState(grab.IntentArrReacquire, test.want)
			if got := h.arr.reacquisitions(); len(got) != test.reacquired || len(h.arr.restored) != test.restored {
				t.Errorf("reacquired %+v, restored %v", got, h.arr.restored)
			}
		})
	}
}

func TestBreakerHoldsDoNotSpendDeliveryAttempts(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.publish(itemID, episode("f1", "e01.mkv"))
	h.arr.imports = []arr.ImportedFile{imported(1, 31, 1, "/dl/e01.mkv")}
	h.arr.result = arr.Retryable
	h.enqueue(reacquireOf("f1"))
	e := h.executor(tripAt3, func(c *outbox.Config) { c.MaxAttempts.ArrReacquire = 2 })
	for range 4 {
		for _, item := range []string{"a", "b", "c"} {
			h.sight(e, sighting(store.SightingSweep, "run", item))
		}
		h.drain(e)
		if got := h.expectState(grab.IntentArrReacquire, store.IntentPending); got.Attempts != 0 {
			t.Fatalf("a held reacquire spent %d attempts", got.Attempts)
		}
		h.clock.Advance(time.Hour + time.Second)
	}
	h.drain(e)
	h.expectState(grab.IntentArrReacquire, store.IntentPending)
	h.arr.result = arr.Delivered
	h.clock.Advance(time.Hour)
	h.drain(e)
	h.expectState(grab.IntentArrReacquire, store.IntentDone)
}

func TestTheBreakerIgnoresTheCaseOfAnArrName(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.publish(itemID, episode("f1", "e01.mkv"))
	h.arr.imports = []arr.ImportedFile{imported(1, 31, 1, "/dl/e01.mkv")}
	e := h.executor(tripAt3)
	for i, bucket := range []string{"Sonarr:RealDebrid", "sonarr:realdebrid", " SONARR :realdebrid"} {
		seen := sighting(store.SightingSweep, "run", string(rune('a'+i)))
		seen.Bucket = bucket
		h.sight(e, seen)
	}
	h.enqueue(grab.ReacquireLibraryFile("SonArr", providerName, itemID, "f1", "repair-1", "missing"))
	h.drain(e)
	h.expectState(grab.IntentArrReacquire, store.IntentPending)
	if got := h.arr.reacquisitions(); len(got) != 0 {
		t.Errorf("reacquired past an open breaker: %+v", got)
	}
	if state, err := e.Breaker().Check(t.Context(), "Sonarr:realdebrid"); err != nil || !state.Tripped {
		t.Errorf("state = %+v, %v", state, err)
	}
}

func TestAHungArrHoldsUpOnlyItsOwnBucket(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.clock = &clock{now: time.Now().Add(-time.Second)}
		h.rejected("g1")
		h.rejected("g2")
		for _, torrentID := range []string{"T1", "T2", "T3"} {
			orphan := key()
			orphan.ProviderTorrentID = torrentID
			h.enqueue(grab.DeleteOrphanPlacement("gone", orphan, "test"))
		}
		movie := h.step(h.admitFor(radarr, "m1", grab.ProtocolTorrent), grab.SubmitStarted{At: h.clock.Now()})
		h.step(movie, grab.SubmitObserved{
			Observation: outcome.ProviderRejected(outcome.PlacementContext{Provider: providerName}, "infringing"),
			At:          h.clock.Now(),
		})
		other := &fakeArr{result: arr.Delivered}
		h.arr.onFail = func(ctx context.Context, _ arr.FailGrabRequest) { <-ctx.Done() }
		e := h.executor(h.live, func(c *outbox.Config) {
			c.Arrs = map[string]outbox.ArrClient{sonarr: h.arr, radarr: other}
			c.BatchSize, c.HandlerTimeout, c.PollInterval = 1, time.Hour, 24*time.Hour
		})
		stop := h.run(e)
		defer stop()
		settle()
		if len(h.provider.deletes()) != 3 || len(other.failures()) != 1 || len(h.arr.failures()) != 1 {
			t.Fatalf("deletes %d, radarr %d, sonarr %d",
				len(h.provider.deletes()), len(other.failures()), len(h.arr.failures()))
		}
		late := key()
		late.ProviderTorrentID = "T4"
		h.enqueue(grab.DeleteOrphanPlacement("gone", late, "test"))
		e.Wake()
		settle()
		if got := len(h.provider.deletes()); got != 4 {
			t.Errorf("deletes = %d, want the one announced during the hang", got)
		}
	})
}

func TestDrainAndRecoverRespectContextWhileRunIsActive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		e := h.executor(h.live, func(c *outbox.Config) {
			c.PollInterval = 24 * time.Hour
		})
		stop := h.run(e)
		defer stop()
		settle()

		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if err := e.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Drain = %v, want context.DeadlineExceeded", err)
		}

		ctx2, cancel2 := context.WithCancel(t.Context())
		cancel2()
		if err := e.Recover(ctx2); !errors.Is(err, context.Canceled) {
			t.Errorf("Recover = %v, want context.Canceled", err)
		}
	})
}
