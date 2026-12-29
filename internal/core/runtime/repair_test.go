package runtime_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type scriptedProber struct {
	lost map[string]bool
}

func (p *scriptedProber) Probe(_ context.Context, item store.LibraryItemSnapshot) []runtime.FileHealth {
	var out []runtime.FileHealth
	for _, file := range item.Files {
		if p.lost[file.Name] {
			out = append(out, runtime.Lost(file.ID, outcome.ConfirmedAbsent(outcome.PlacementContext{
				Provider: item.Active.Provider, AccountID: account, ProviderTorrentID: item.Active.ProviderTorrentID,
			}, "not listed")))
			continue
		}
		out = append(out, runtime.Healthy(file.ID))
	}
	return out
}

func (h *harness) twoPlacements() {
	h.tb.Helper()
	item := h.library(hash)
	spare := grab.PlacementKey{Provider: torbox, AccountID: account, ProviderTorrentID: "T9"}
	switched, err := h.store.SwitchLibraryItem(h.tb.Context(), store.SwitchLibraryItemParams{
		ItemID: item.ID,
		Placement: store.LibraryPlacement{
			Key:          spare,
			FilesJSON:    filesJSON(h.tb, releaseFiles()),
			DownloadedAt: time.Now(),
		},
		UpdatedAt:         time.Now(),
		ExpectedUpdatedAt: item.UpdatedAt,
	})
	if err != nil || len(switched.Placements) != 2 {
		h.tb.Fatalf("switched to %+v, %v", switched, err)
	}
}

func listing(tb testing.TB, files []provider.File) func(outcome.PlacementContext) provider.PollResult {
	tb.Helper()
	text := filesJSON(tb, files)
	return func(placement outcome.PlacementContext) provider.PollResult {
		return provider.PollResult{
			Observation: outcome.Ready(placement), ProviderPhase: grab.ProviderReady, FilesJSON: text,
		}
	}
}

func everyProvider(h *harness) {
	switching(h)
	h.standardProber()
	built, err := runtime.NewProber(runtime.ProberConfig{Providers: []provider.Client{h.rd, h.tbx}})
	if err != nil {
		h.tb.Fatal(err)
	}
	h.config.Prober = built
}

func TestALostPlacementIsReplacedByABackupBeforeAnyReacquire(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(tb testing.TB) func(outcome.PlacementContext) provider.PollResult{
		"torrent gone": func(testing.TB) func(outcome.PlacementContext) provider.PollResult {
			return reporting(outcome.ConfirmedAbsent, "not listed")
		},
		"file gone": func(tb testing.TB) func(outcome.PlacementContext) provider.PollResult {
			return listing(tb, releaseFiles()[1:])
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, everyProvider, func(t *testing.T, h *harness) {
				h.twoPlacements()
				h.tbx.script(func() { h.tbx.onPoll = lose(t) })
				report := h.repair()
				if !slices.Equal(report.Switched, []string{hash}) || len(report.Broken)+len(report.Missing) != 0 {
					t.Errorf("reported %+v", report)
				}
				if item := h.item(
					hash,
				); item.Bad || item.Active.ProviderTorrentID != "R1" ||
					len(item.Placements) != 2 {
					t.Errorf("the item is %+v", item)
				}
				after(time.Hour)
				if _, reacquired := h.arr.counts(); reacquired != 0 || len(h.tbx.deletes())+len(h.rd.deletes()) != 0 {
					t.Errorf("reacquired %d files, deleted %q and %q", reacquired, h.tbx.deletes(), h.rd.deletes())
				}
			})
		})
	}
}

func TestABackupThatLacksAFileIsNoBackup(t *testing.T) {
	t.Parallel()
	simulate(t, everyProvider, func(t *testing.T, h *harness) {
		h.twoPlacements()
		h.rd.script(func() { h.rd.onPoll = listing(t, releaseFiles()[1:]) })
		h.tbx.script(func() { h.tbx.onPoll = reporting(outcome.ConfirmedAbsent, "not listed") })
		if report := h.repair(); !slices.Equal(report.Broken, []string{hash}) || len(report.Switched) != 0 {
			t.Errorf("reported %+v", report)
		}
		if _, reacquired := h.arr.counts(); reacquired != 2 {
			t.Errorf("reacquired %d files", reacquired)
		}
	})
}

func TestAFileMissingFromAReadyTorrentIsReportedOnly(t *testing.T) {
	t.Parallel()
	simulate(t, (*harness).standardProber, func(t *testing.T, h *harness) {
		h.library(hash)
		h.rd.script(func() { h.rd.onPoll = listing(t, releaseFiles()[1:]) })
		if report := h.repair(); !slices.Equal(report.Missing, []string{hash}) || len(report.Broken) != 0 {
			t.Errorf("reported %+v", report)
		}
		if h.item(hash).Bad ||
			len(h.intents(store.OutboxFilter{Kinds: []grab.IntentKind{grab.IntentArrReacquire}})) != 0 {
			t.Error("a listing that lacks a file cost the arr its copy")
		}
		h.rd.script(func() {
			h.rd.onPoll = func(placement outcome.PlacementContext) provider.PollResult {
				return provider.PollResult{Observation: outcome.Ready(placement)}
			}
		})
		if report := h.repair(); !slices.Equal(report.Unknown, []string{hash}) {
			t.Errorf("a listing without files reported %+v", report)
		}
	})
}

func TestADelayedReacquireDoesNotOutliveItsFailure(t *testing.T) {
	t.Parallel()
	prober := &scriptedProber{lost: map[string]bool{"Show.S01E01.mkv": true}}
	simulate(t, func(h *harness) {
		h.standardProber()
		h.config.Prober = prober
		h.config.Outbox.Breaker.Threshold = 1
	}, func(t *testing.T, h *harness) {
		item := h.library(hash)
		h.repair()
		h.wantIntents(store.OutboxFilter{ItemID: hash}, "arr_reacquire pending")
		prober.lost = map[string]bool{"Show.S01E01.srt": true}
		h.repair()
		if !h.item(hash).Bad {
			t.Fatal("the item is not broken by its other file")
		}
		after(48 * time.Hour)
		held, err := h.runtime.OutboxIntents(t.Context(), store.OutboxFilter{
			ItemID: hash, Kinds: []grab.IntentKind{grab.IntentArrReacquire},
		})
		if err != nil || len(held) != 2 {
			t.Fatalf("the outbox holds %+v, %v", held, err)
		}
		for _, intent := range held {
			want := store.IntentCancelled
			if intent.Intent.FileID == item.Files[1].ID {
				want = store.IntentDone
			}
			if intent.State != want || intent.Intent.LibraryPlacement != item.Active {
				t.Errorf("the reacquire of %s is %s, want %s: %+v", intent.Intent.FileID, intent.State, want, intent)
			}
		}
		if _, reacquired := h.arr.counts(); reacquired != 1 {
			t.Errorf("reacquired %d files, want only the broken one", reacquired)
		}
	})
}

func TestAFileThatBreaksAgainIsReacquiredAgain(t *testing.T) {
	t.Parallel()
	const episode, subtitle = "Show.S01E01.mkv", "Show.S01E01.srt"
	prober := &scriptedProber{lost: map[string]bool{episode: true, subtitle: true}}
	simulate(t, func(h *harness) {
		h.standardProber()
		h.config.Prober = prober
	}, func(t *testing.T, h *harness) {
		h.library(hash)
		for i, step := range []struct {
			lost map[string]bool
			want int
		}{
			{map[string]bool{episode: true, subtitle: true}, 2}, {map[string]bool{episode: true, subtitle: true}, 2},
			{map[string]bool{subtitle: true}, 2}, {map[string]bool{episode: true, subtitle: true}, 3},
			{map[string]bool{episode: true, subtitle: true}, 3},
		} {
			prober.lost = step.lost
			h.repair()
			if _, reacquired := h.arr.counts(); reacquired != step.want || !h.item(hash).Bad {
				t.Errorf("after repair %d: reacquired %d files, want %d", i+1, reacquired, step.want)
			}
		}
	})
}

func TestNothingIsReacquiredWhenTheBreakerCannotCount(t *testing.T) {
	t.Parallel()
	simulate(t, (*harness).standardProber, func(t *testing.T, h *harness) {
		h.library(hash)
		h.library(otherHash)
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.ConfirmedAbsent, "not listed") })
		report, err := h.runtime.Repair(t.Context(), store.SightingSource("unheard of"))
		if err == nil || len(report.Broken) != 0 {
			t.Errorf("reported %+v, %v", report, err)
		}
		h.wantIntents(store.OutboxFilter{Kinds: []grab.IntentKind{grab.IntentArrReacquire}})
		if h.item(hash).Bad || h.item(otherHash).Bad {
			t.Error("an item was marked with its failure uncounted")
		}
		if again := h.repair(); len(again.Broken) != 2 {
			t.Errorf("the next repair reported %+v", again)
		}
	})
}
