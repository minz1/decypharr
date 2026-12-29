package runtime_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func (f *fakeProvider) remembers(accepted outcome.PlacementContext, infoHash string) {
	f.script(func() {
		f.onList = func() provider.ListResult {
			f.mu.Lock()
			defer f.mu.Unlock()
			gone := slices.ContainsFunc(f.deleted, func(p outcome.PlacementContext) bool {
				return p.ProviderTorrentID == accepted.ProviderTorrentID
			})
			listed := []provider.ListedTorrent{
				{ProviderTorrentID: "OLD", InfoHash: infoHash, AddedAt: accepted.AddedAt.Add(-time.Hour)},
				{ProviderTorrentID: "OTHER", InfoHash: thirdHash, AddedAt: accepted.AddedAt},
			}
			if !gone {
				listed = append(listed, provider.ListedTorrent{
					ProviderTorrentID: accepted.ProviderTorrentID, InfoHash: infoHash, AddedAt: accepted.AddedAt,
				})
			}
			return provider.ListResult{Torrents: listed, Settled: true}
		}
	})
}

func (h *harness) losesTheAnswer(f *fakeProvider) submitFunc {
	return func(
		ctx context.Context, request provider.SubmitRequest, placement outcome.PlacementContext,
	) provider.SubmitResult {
		guards, err := h.store.ListIntents(h.tb.Context(), store.OutboxFilter{
			Kinds: []grab.IntentKind{grab.IntentProviderDelete}, States: []store.IntentState{store.IntentPending},
		})
		if err != nil || !slices.ContainsFunc(guards, func(i store.OutboxIntent) bool {
			return i.Intent.InfoHash == request.InfoHash && i.Intent.Target().Provider == f.name
		}) {
			h.tb.Errorf("the provider was asked with nothing stored about it: %+v, %v", guards, err)
		}
		f.remembers(placement, request.InfoHash)
		<-ctx.Done()
		return provider.SubmitResult{Observation: outcome.TransientError(f.scope(), "cancelled")}
	}
}

func TestATorrentAddedByAnInterruptedSubmitIsDeletedBeforeTheNext(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) { h.rd.onSubmit = h.losesTheAnswer(h.rd) }, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		h.expect(id, grab.PhaseSubmitting)
		h.stop()
		var before []string
		h.rd.script(func() {
			accept := acceptedCached(t)
			h.rd.onSubmit = func(
				ctx context.Context, request provider.SubmitRequest, placement outcome.PlacementContext,
			) provider.SubmitResult {
				before = h.rd.deletes()
				return accept(ctx, request, placement)
			}
		})
		h.start()
		after(time.Minute)
		if asked := h.rd.submits(); len(asked) != 1 {
			t.Errorf("asked the provider %d times before the first add was settled", len(asked))
		}
		after(6 * time.Minute)
		if held := h.expect(id, grab.PhaseComplete); held.State.Active.ProviderTorrentID() != "R2" {
			t.Errorf("the grab holds %s", held.State.Active.ProviderTorrentID())
		}
		if !slices.Equal(before, []string{"R1"}) || !slices.Equal(h.rd.deletes(), []string{"R1"}) {
			t.Errorf("deleted %q before the second add and %q in all", before, h.rd.deletes())
		}
	})
}

func TestAnAnsweredSubmitLeavesNothingToReconcile(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(_ *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		h.expect(id, grab.PhaseComplete)
		h.wantIntents(store.OutboxFilter{})
		h.rd.script(func() { h.rd.onSubmit = refusing(outcome.ProviderRejected, "infringing file") })
		refused := h.add(torrentOf(otherHash))
		settle()
		h.expect(refused, grab.PhaseFailed)
		h.wantIntents(store.OutboxFilter{GrabID: refused, Kinds: []grab.IntentKind{grab.IntentProviderDelete}})
	})
}

func TestAGrabDeletedDuringItsSubmitLeavesNoTorrent(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) { h.rd.onSubmit = h.losesTheAnswer(h.rd) }, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		h.expect(id, grab.PhaseSubmitting)
		h.remove(id, true)
		after(time.Minute)
		if h.gone(id) {
			t.Error("the grab was forgotten with its add unsettled")
		}
		after(4 * time.Minute)
		if !h.gone(id) || !slices.Equal(h.rd.deletes(), []string{"R1"}) {
			t.Errorf("gone %v, deleted %q", h.gone(id), h.rd.deletes())
		}
	})
}

func TestAnAnswerWithinTheGraceStillCounts(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit = func(
			ctx context.Context, request provider.SubmitRequest, placement outcome.PlacementContext,
		) provider.SubmitResult {
			select {
			case <-time.After(8 * time.Second):
				return acceptedQueued(ctx, request, placement)
			case <-ctx.Done():
				return provider.SubmitResult{Observation: outcome.TransientError(h.rd.scope(), "cancelled")}
			}
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		h.remove(id, true)
		after(20 * time.Second)
		if !h.gone(id) || !slices.Equal(h.rd.deletes(), []string{"R1"}) {
			t.Errorf("gone %v, deleted %q", h.gone(id), h.rd.deletes())
		}
	})
}

func TestATorrentAddedByAnInterruptedSwitchIsDeleted(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		switching(h)
		h.tbx.onSubmit = h.losesTheAnswer(h.tbx)
	}, func(t *testing.T, h *harness) {
		before := h.library(hash)
		ctx, cancel := context.WithCancel(t.Context())
		var asking sync.WaitGroup
		asking.Go(func() {
			if _, err := h.runtime.SwitchProvider(ctx, hash, torbox, ""); err == nil {
				t.Error("an interrupted switch succeeded")
			}
		})
		settle()
		cancel()
		asking.Wait()
		h.stop()
		h.tbx.script(func() { h.tbx.onSubmit = acceptedCached(t) })
		h.start()
		if _, err := h.runtime.SwitchProvider(t.Context(), hash, torbox, ""); err == nil {
			t.Error("switched with the first add unsettled")
		}
		after(4 * time.Minute)
		if got := h.tbx.deletes(); !slices.Equal(got, []string{"T1"}) || h.item(hash).Active != before.Active {
			t.Errorf("deleted %q, active %+v", got, h.item(hash).Active)
		}
		if _, err := h.runtime.SwitchProvider(t.Context(), hash, torbox, ""); err != nil {
			t.Error(err)
		}
		after(time.Hour)
		if got := h.tbx.deletes(); !slices.Equal(got, []string{"T1"}) || h.item(hash).Active.ProviderTorrentID != "T2" {
			t.Errorf("deleted %q, active %+v", got, h.item(hash).Active)
		}
	})
}

func TestAStuckSubmitDoesNotOutliveTheStopTimeout(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.StopTimeout, h.config.Timing.SubmitGrace = 10*time.Second, time.Minute
		h.rd.onSubmit = h.losesTheAnswer(h.rd)
	}, func(t *testing.T, h *harness) {
		h.add(torrentOf(hash))
		settle()
		asked := time.Now()
		h.stop()
		if took := time.Since(asked); took >= 10*time.Second {
			t.Errorf("the stop took %v", took)
		}
	})
}
