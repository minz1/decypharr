package outbox_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type listedProvider struct {
	*fakeProvider

	listing provider.ListResult
}

func (l listedProvider) List(context.Context) provider.ListResult { return l.listing }

func (h *harness) interruptedAdd(id, infoHash string) time.Time {
	h.tb.Helper()
	h.step(h.admit(id, grab.ProtocolTorrent), grab.SubmitStarted{At: h.clock.Now()})
	started := h.clock.Now()
	key := grab.PlacementKey{Provider: providerName, AccountID: account}
	_, err := h.store.BeginAdd(h.tb.Context(), store.OutboxIntent{
		Intent:    grab.ReconcileAdd(grab.AddOwner{GrabID: id}, key, infoHash, "try", started),
		CreatedAt: started, NextAttemptAt: started.Add(5 * time.Minute),
	})
	if err != nil {
		h.tb.Fatal(err)
	}
	return started
}

func (h *harness) removed() []string {
	var out []string
	for _, placement := range h.provider.deletes() {
		out = append(out, placement.ProviderTorrentID)
	}
	return out
}

func TestAnInterruptedAddIsRemovedFromTheProvider(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.attach("keeper", "referenced")
	started := h.interruptedAdd("g", "HASH")
	row := func(id, infoHash string, added time.Time) provider.ListedTorrent {
		return provider.ListedTorrent{ProviderTorrentID: id, InfoHash: infoHash, AddedAt: added}
	}
	client := listedProvider{h.provider, provider.ListResult{Settled: true, Torrents: []provider.ListedTorrent{
		row("orphan", "Hash", started.Add(time.Second)),
		row("skewed", "hash", started.Add(-time.Minute)),
		row("referenced", "hash", started.Add(time.Second)),
		row("older", "hash", started.Add(-time.Hour)),
		row("another", "other", started.Add(time.Second)),
		row("undated", "hash", time.Time{}),
		row("unnamed", "", started.Add(time.Second)),
	}}}
	executor := h.executor(func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{client} })
	h.drain(executor)
	if got := h.removed(); len(got) != 0 {
		t.Fatalf("deleted %q while the add could still land", got)
	}
	h.clock.Advance(5 * time.Minute)
	h.drain(executor)
	if got := h.removed(); !slices.Equal(got, []string{"orphan", "skewed"}) {
		t.Errorf("deleted %q, want only what the add made", got)
	}
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
	if got := h.logs.entries(t,
		"Left unreferenced torrents alone: the provider does not say which add made them"); len(got) != 1 {
		t.Errorf("%d warnings about unproven torrents, want 1", len(got))
	}
}

func TestAnInterruptedAddStaysUnresolvedUntilItIsProvenGone(t *testing.T) {
	t.Parallel()
	down := outcome.TransientError(outcome.PlacementContext{Provider: providerName}, "down")
	for name, tc := range map[string]struct {
		listing provider.ListResult
		refuse  bool
		want    store.IntentState
	}{
		"unsettled":     {provider.ListResult{Reason: "redirected"}, false, store.IntentPending},
		"failed":        {provider.ListResult{Failure: down}, false, store.IntentPending},
		"delete failed": {provider.ListResult{Settled: true}, true, store.IntentPending},
		"nothing there": {provider.ListResult{Settled: true}, false, store.IntentDone},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			started := h.interruptedAdd("g", "hash")
			if tc.refuse {
				tc.listing.Torrents = []provider.ListedTorrent{
					{ProviderTorrentID: "orphan", InfoHash: "hash", AddedAt: started},
				}
				h.provider.script = append(h.provider.script, func(p outcome.PlacementContext) outcome.Observation {
					return outcome.TransientError(p, "down")
				})
			}
			h.clock.Advance(time.Hour)
			h.drain(h.executor(func(c *outbox.Config) {
				c.Providers = []outbox.ProviderClient{listedProvider{h.provider, tc.listing}}
			}))
			h.expectState(grab.IntentProviderDelete, tc.want)
		})
	}
}

func TestAnInterruptedTorBoxAddLeavesNothingQueued(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	started := h.interruptedAdd("g", promotedHash)
	queued := `{"success":true,"error":null,"detail":"","data":[{"id":55,"hash":"` + promotedHash + `","name":"q"}]}`
	listed := `{"success":true,"error":null,"detail":"","data":[{"id":77,"hash":"` + promotedHash +
		`","name":"a","size":1,"created_at":"` + started.Add(time.Second).Format(time.RFC3339) + `"}]}`
	wire, client := h.torbox(providertest.Routes{
		torboxQueue:        {providertest.OK(queued)},
		torboxQueueControl: {providertest.Status(http.StatusBadGateway, ""), providertest.OK(torboxAccepted)},
		torboxList:         {providertest.OK(listed), providertest.OK(torboxEmpty)},
		torboxDelete:       {providertest.OK(torboxAccepted)},
	})
	executor := h.executor(func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{client} })
	h.clock.Advance(time.Hour)
	h.drain(executor)
	h.expectState(grab.IntentProviderDelete, store.IntentPending)
	if got := wire.Requests(torboxDelete); len(got) != 0 {
		t.Errorf("deleted %+v before the queue was cleared", got)
	}
	h.clock.Advance(time.Hour)
	h.drain(executor)
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
	if got := wire.Requests(torboxQueueControl); len(got) != 2 {
		t.Errorf("%d queue withdrawals, want 2", len(got))
	}
	if got := wire.Requests(torboxDelete); len(got) != 1 {
		t.Errorf("%d deletes, want 1", len(got))
	}
}
