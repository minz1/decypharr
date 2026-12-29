package outbox_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func TestReconcileIgnoresLaterIndependentSameHashAdd(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	started := h.interruptedAdd("g-later", "hash")
	client := listedProvider{h.provider, provider.ListResult{
		Settled: true,
		Torrents: []provider.ListedTorrent{
			{ProviderTorrentID: "later-add", InfoHash: "hash", AddedAt: started.Add(time.Hour)},
		},
	}}
	executor := h.executor(func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{client} })
	h.clock.Advance(time.Hour)
	h.drain(executor)
	if got := h.removed(); len(got) != 0 {
		t.Fatalf("deleted %q from a much later independent add", got)
	}
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
}

type scriptedListProvider struct {
	*fakeProvider

	results []provider.ListResult
	calls   int
}

func (s *scriptedListProvider) List(context.Context) provider.ListResult {
	idx := min(s.calls, len(s.results)-1)
	s.calls++
	return s.results[idx]
}

func TestEarlyEmptyListingDefersUntilSettleAge(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.step(h.admit("g", grab.ProtocolTorrent), grab.SubmitStarted{At: h.clock.Now()})
	started := h.clock.Now()
	key := grab.PlacementKey{Provider: providerName, AccountID: account}
	if _, err := h.store.BeginAdd(t.Context(), store.OutboxIntent{
		Intent:        grab.ReconcileAdd(grab.AddOwner{GrabID: "g"}, key, "hash", "early", started),
		CreatedAt:     started,
		NextAttemptAt: started.Add(2*time.Minute + 45*time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	client := &scriptedListProvider{
		fakeProvider: h.provider,
		results: []provider.ListResult{
			{Settled: true},
			{Settled: true, Torrents: []provider.ListedTorrent{
				{ProviderTorrentID: "late-orphan", InfoHash: "hash", AddedAt: started.Add(2 * time.Minute)},
			}},
		},
	}
	executor := h.executor(func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{client} })
	h.clock.Advance(2*time.Minute + 45*time.Second)
	h.drain(executor)
	h.expectState(grab.IntentProviderDelete, store.IntentPending)
	if got := h.removed(); len(got) != 0 {
		t.Fatalf("deleted %q on empty first listing", got)
	}
	h.clock.Advance(time.Minute)
	h.drain(executor)
	if got := h.removed(); !slices.Equal(got, []string{"late-orphan"}) {
		t.Fatalf("deleted %q after settle window, want [late-orphan]", got)
	}
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
}

func TestTorBoxReconcileSkipsOlderQueuedEntryWithSameHash(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	started := h.interruptedAdd("g", promotedHash)
	older := started.Add(-time.Hour).Format(time.RFC3339)
	queued := `{"success":true,"error":null,"detail":"","data":[{"id":55,"hash":"` +
		promotedHash + `","name":"old","created_at":"` + older + `"}]}`
	wire, client := h.torbox(providertest.Routes{
		torboxQueue: {providertest.OK(queued), providertest.OK(queued)},
		torboxList:  {providertest.OK(torboxEmpty)},
	})
	executor := h.executor(func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{client} })
	h.clock.Advance(time.Hour)
	h.drain(executor)
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
	if got := wire.Requests(torboxQueueControl); len(got) != 0 {
		t.Fatalf("withdrew older unrelated queued entry: %+v", got)
	}
}

func TestReacquireBindsSTRMMaterializedImport(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.publish(itemID, episode("f-movie", "Movie.mkv"))
	h.enqueue(reacquireOf("f-movie"))
	h.arr.imports = []arr.ImportedFile{
		imported(10, 42, 7, "/downloads/tv/g/Movie.strm"),
	}
	h.drain(h.executor())
	h.expectState(grab.IntentArrReacquire, store.IntentDone)
	got := h.arr.reacquisitions()
	if len(got) != 1 || got[0].Progress.FileID != 42 {
		t.Fatalf("reacquired = %+v, want file 42 bound from Movie.strm", got)
	}
}
