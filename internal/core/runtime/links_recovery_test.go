package runtime_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func absentOnFirstTorrent(placement outcome.PlacementContext) outcome.Observation {
	if placement.ProviderTorrentID == "R1" {
		return outcome.ConfirmedAbsent(placement, "not listed")
	}
	return outcome.Ready(placement)
}

func TestAnAbsentLinkDoesNotBarItsProvider(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		switching(h)
		h.rd.onResolve = absentOnFirstTorrent
		h.tbx.onSubmit = refusing(outcome.ProviderRejected, infringing)
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(15 * time.Second)
		h.expect(id, grab.PhaseComplete)
		failed, _ := h.arr.counts()
		if item := h.item(hash); failed != 0 || item.Active.ProviderTorrentID != "R2" {
			t.Errorf("failed %d, the item is served by %+v", failed, item.Active)
		}
	})
}

func TestARestartAsksAnUntriedProviderBeforeOneAlreadyTried(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		switching(h)
		h.config.Limits.Placements = 2
		h.config.Timing.RetryBase, h.config.Timing.RetryMax = time.Hour, time.Hour
		h.rd.refuseLinks(outcome.ProviderRejected, infringing)
		h.tbx.onSubmit = refusing(outcome.TransientError, "status 503")
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(10 * time.Minute)
		h.expect(id, grab.PhaseQueued)
		h.stop()
		h.tbx.script(func() { h.tbx.onSubmit = acceptedCached(t) })
		h.start()
		after(10 * time.Minute)
		h.expect(id, grab.PhaseComplete)
		failed, _ := h.arr.counts()
		if item := h.item(hash); failed != 0 || item.Active.Provider != torbox || len(h.rd.submits()) != 1 {
			t.Errorf("failed %d, asked Real-Debrid %d times, served by %+v", failed, len(h.rd.submits()),
				item.Active)
		}
	})
}

func TestALiveTorrentDroppedForItsLinkIsDeleted(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Limits.Placements = 2
		h.rd.refuseLinks(outcome.ConfirmedAbsent, "not listed")
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(5 * time.Minute)
		h.expect(id, grab.PhaseFailed)
		if got := h.rd.deletes(); !slices.Equal(got, []string{"R1", "R2"}) {
			t.Errorf("deleted %q", got)
		}
		h.wantIntents(store.OutboxFilter{GrabID: id, Kinds: []grab.IntentKind{grab.IntentProviderDelete}},
			"provider_delete done", "provider_delete done")
	})
}

func TestAReapedGrabForgetsWhatRefusedIt(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		switching(h)
		h.config.NewID = func() string { return "reused" }
		h.rd.refuseLinks(outcome.ProviderRejected, infringing)
		h.tbx.onSubmit = refusing(outcome.TransientError, "status 503")
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(15 * time.Second)
		h.expect(id, grab.PhaseQueued)
		h.remove(id, true)
		after(2 * time.Hour)
		if !h.gone(id) {
			t.Fatalf("the grab was not reaped\n%s", h.logs)
		}
		h.rd.script(func() { h.rd.onResolve = nil })
		again := h.add(torrentOf(otherHash))
		after(15 * time.Second)
		h.expect(again, grab.PhaseComplete)
	})
}

type proberFunc func(ctx context.Context, item store.LibraryItemSnapshot) []runtime.FileHealth

func (f proberFunc) Probe(ctx context.Context, item store.LibraryItemSnapshot) []runtime.FileHealth {
	return f(ctx, item)
}

func (f proberFunc) ProbeDeep(ctx context.Context, item store.LibraryItemSnapshot) []runtime.FileHealth {
	return f(ctx, item)
}

func everyFileLost() *scriptedProber {
	return &scriptedProber{lost: map[string]bool{"Show.S01E01.mkv": true, "Show.S01E01.srt": true}}
}

func TestAnUnverifiedBackupIsNoBackup(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(h *harness){
		"an inconclusive link": func(h *harness) {
			h.tbx.refuseLinks(outcome.ProviderRejected, infringing)
			h.rd.refuseLinks(outcome.TransientError, "status 503")
		},
		"no file checked": func(h *harness) {
			active := everyFileLost()
			h.config.Prober = proberFunc(func(ctx context.Context, item store.LibraryItemSnapshot) []runtime.FileHealth {
				if item.Active.Provider != torbox {
					return nil
				}
				return active.Probe(ctx, item)
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, func(h *harness) {
				everyProvider(h)
				change(h)
			}, func(t *testing.T, h *harness) {
				h.twoPlacements()
				report := h.repairOf(store.SightingStream, hash)
				if !slices.Equal(report.Broken, []string{hash}) || len(report.Switched) != 0 {
					t.Errorf("reported %+v", report)
				}
				if item := h.item(hash); !item.Bad || item.Active.Provider != torbox {
					t.Errorf("the item is %+v", item)
				}
				if _, reacquired := h.arr.counts(); reacquired != 2 {
					t.Errorf("reacquired %d files", reacquired)
				}
			})
		})
	}
}

func TestAMissingFileDoesNotRecoverARefusedLink(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		source  store.SightingSource
		itemIDs []string
	}{
		"a sweep":       {store.SightingSweep, nil},
		"a deep repair": {store.SightingStream, []string{hash}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, func(h *harness) {
				h.standardProber()
				h.config.Outbox.Breaker.Threshold = 1
			}, func(t *testing.T, h *harness) {
				h.library(hash)
				h.rd.script(func() {
					h.rd.onResolve = func(placement outcome.PlacementContext) outcome.Observation {
						if links := h.rd.resolvedLinks(); links[len(links)-1] == "one" {
							return outcome.ProviderRejected(placement, infringing)
						}
						return outcome.Ready(placement)
					}
				})
				h.repairOf(store.SightingStream, hash)
				h.wantIntents(store.OutboxFilter{ItemID: hash}, "arr_reacquire pending")
				h.rd.script(func() { h.rd.onPoll = listing(t, releaseFiles()[1:]) })
				if report := h.repairOf(tc.source, tc.itemIDs...); len(report.Recovered) != 0 {
					t.Errorf("reported %+v", report)
				}
				item := h.item(hash)
				at := slices.IndexFunc(item.Files, func(file store.LibraryFileSnapshot) bool {
					return file.Name == "Show.S01E01.mkv"
				})
				if held := item.Files[at]; !item.Bad || !held.Broken || held.ReacquireRequestedAt.IsZero() {
					t.Errorf("the refused file is %+v", held)
				}
				h.wantIntents(store.OutboxFilter{ItemID: hash}, "arr_reacquire pending")
			})
		})
	}
}

func TestAnItemPrunedDuringASweepIsNotReacquired(t *testing.T) {
	t.Parallel()
	lost := everyFileLost()
	var running *harness
	prober := proberFunc(func(ctx context.Context, item store.LibraryItemSnapshot) []runtime.FileHealth {
		if item.ID == hash {
			if _, err := running.store.MarkUnreferenced(ctx, hash, time.Now()); err != nil {
				running.tb.Error(err)
			}
		}
		return lost.Probe(ctx, item)
	})
	simulate(t, func(h *harness) {
		running = h
		h.standardProber()
		h.config.Prober = prober
	}, func(t *testing.T, h *harness) {
		h.library(hash)
		h.library(otherHash)
		report := h.repair()
		if !slices.Equal(report.Broken, []string{otherHash}) || h.item(hash).Bad {
			t.Errorf("reported %+v", report)
		}
		h.wantIntents(store.OutboxFilter{ItemID: hash, Kinds: []grab.IntentKind{grab.IntentArrReacquire}})
		if got := h.sightings("Sonarr:RealDebrid"); got != 1 {
			t.Errorf("recorded %d sightings", got)
		}
	})
}
