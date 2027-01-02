package runtime_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const infringing = "HTTP 451: infringing_file"

func answering(
	build func(outcome.PlacementContext, string) outcome.Observation, reason string,
) func(outcome.PlacementContext) outcome.Observation {
	return func(placement outcome.PlacementContext) outcome.Observation { return build(placement, reason) }
}

func (f *fakeProvider) refuseLinks(
	build func(outcome.PlacementContext, string) outcome.Observation, reason string,
) {
	f.script(func() { f.onResolve = answering(build, reason) })
}

func TestACompletionResolvesTheLargestFileLink(t *testing.T) {
	t.Parallel()
	files := []provider.File{
		{ID: "1", Name: "Show.S01E01.nfo", Path: "Season 1/Show.S01E01.nfo", Size: 1, Link: "nfo"},
		{ID: "2", Name: "Show.S01E01.mkv", Path: "Season 1/Show.S01E01.mkv", Size: 100, Link: "mkv"},
		{ID: "3", Name: "Show.S01E01.srt", Path: "Season 1/Show.S01E01.srt", Size: 100, Link: "srt"},
		{ID: "4", Name: "Show.S01E02.mkv", Path: "Season 1/Show.S01E02.mkv", Size: 1000},
	}
	for name, tc := range map[string]struct {
		files []provider.File
		want  []string
	}{
		"the first of the largest":        {files, []string{"mkv"}},
		"the stored list without a fresh": {nil, []string{"one"}},
		"nothing to resolve":              {files[3:], nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, func(h *harness) {
				if tc.files != nil {
					h.rd.onPoll = listing(t, tc.files)
					return
				}
				h.rd.onPoll = func(placement outcome.PlacementContext) provider.PollResult {
					return provider.PollResult{Observation: outcome.Ready(placement)}
				}
			}, func(t *testing.T, h *harness) {
				id := h.add(torrentOf(hash))
				settle()
				h.expect(id, grab.PhaseComplete)
				if got := h.rd.resolvedLinks(); !slices.Equal(got, tc.want) {
					t.Errorf("resolved %q, want %q", got, tc.want)
				}
			})
		})
	}
}

func TestOnlyADefinitiveRefusalStopsACompletion(t *testing.T) {
	t.Parallel()
	for name, build := range map[string]func(outcome.PlacementContext, string) outcome.Observation{
		"transient": outcome.TransientError,
		"throttled": outcome.Throttled,
		"nothing": func(outcome.PlacementContext, string) outcome.Observation {
			return outcome.Observation{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, func(h *harness) { h.rd.refuseLinks(build, "status 503") },
				func(_ *testing.T, h *harness) {
					id := h.add(torrentOf(hash))
					settle()
					h.expect(id, grab.PhaseComplete)
					h.wantIntents(store.OutboxFilter{})
				})
		})
	}
}

func TestARefusedLinkFailsTheGrabWhenNoOtherProviderIsLeft(t *testing.T) {
	t.Parallel()
	for name, pin := range map[string]string{"one provider": "", "pinned": realdebrid} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, func(h *harness) {
				if pin != "" {
					switching(h)
				}
				h.rd.refuseLinks(outcome.ProviderRejected, infringing)
			}, func(t *testing.T, h *harness) {
				request := torrentOf(hash)
				request.Provider = pin
				id := h.add(request)
				after(15 * time.Second)
				st := h.expect(id, grab.PhaseFailed).State
				if st.FailureVerdict.Kind() != outcome.VerdictProviderRejected || st.FailureReason != infringing {
					t.Errorf("failed with %s: %q", st.FailureVerdict, st.FailureReason)
				}
				h.wantIntents(store.OutboxFilter{GrabID: id}, "arr_fail done", "provider_delete done")
				h.noItem(hash)
				failed, _ := h.arr.counts()
				if failed != 1 || !slices.Equal(h.rd.deletes(), []string{"R1"}) || len(h.tbx.submits()) != 0 {
					t.Errorf("failed %d, deleted %q, asked torbox %d times", failed, h.rd.deletes(),
						len(h.tbx.submits()))
				}
			})
		})
	}
}

func TestARefusedLinkMovesTheGrabToAnotherProvider(t *testing.T) {
	t.Parallel()
	for name, build := range map[string]func(outcome.PlacementContext, string) outcome.Observation{
		"rejected": outcome.ProviderRejected, "absent": outcome.ConfirmedAbsent,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, func(h *harness) {
				switching(h)
				h.rd.refuseLinks(build, infringing)
			}, func(t *testing.T, h *harness) {
				id := h.add(torrentOf(hash))
				after(15 * time.Second)
				h.expect(id, grab.PhaseComplete)
				if item := h.item(hash); item.Active.Provider != torbox {
					t.Errorf("the item is served by %+v", item.Active)
				}
				failed, _ := h.arr.counts()
				if failed != 0 || len(h.rd.submits()) != 1 || len(h.tbx.submits()) != 1 ||
					!slices.Equal(h.rd.deletes(), []string{"R1"}) {
					t.Errorf("failed %d, submitted %d and %d times, deleted %q", failed, len(h.rd.submits()),
						len(h.tbx.submits()), h.rd.deletes())
				}
			})
		})
	}
}

func TestAProviderThatRefusedALinkIsNotAskedAgainWhileTheOtherIsDown(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		switching(h)
		h.rd.refuseLinks(outcome.ProviderRejected, infringing)
		h.tbx.onSubmit = refusing(outcome.TransientError, "status 520")
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(20 * time.Minute)
		h.expect(id, grab.PhaseQueued)
		if asked := len(h.rd.submits()); asked != 1 {
			t.Errorf("asked Real-Debrid %d times", asked)
		}
		h.tbx.script(func() { h.tbx.onSubmit = acceptedCached(t) })
		after(10 * time.Minute)
		h.expect(id, grab.PhaseComplete)
	})
}

func TestARefusalByEveryProviderFailsTheGrab(t *testing.T) {
	t.Parallel()
	for name, second := range map[string]func(h *harness){
		"at the link": func(h *harness) { h.tbx.refuseLinks(outcome.ProviderRejected, infringing) },
		"at the add": func(h *harness) {
			h.tbx.onSubmit = refusing(outcome.ProviderRejected, infringing)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, func(h *harness) {
				switching(h)
				h.rd.refuseLinks(outcome.ProviderRejected, infringing)
				second(h)
			}, func(t *testing.T, h *harness) {
				id := h.add(torrentOf(hash))
				after(15 * time.Second)
				st := h.expect(id, grab.PhaseFailed).State
				if st.FailureVerdict.Kind() != outcome.VerdictProviderRejected {
					t.Errorf("the verdict is %s", st.FailureVerdict)
				}
				h.noItem(hash)
				failed, _ := h.arr.counts()
				if failed != 1 || len(h.rd.submits()) != 1 || !slices.Equal(h.rd.deletes(), []string{"R1"}) {
					t.Errorf("failed %d, asked Real-Debrid %d times, deleted %q", failed, len(h.rd.submits()),
						h.rd.deletes())
				}
			})
		})
	}
}

func TestAnAbsentLinkIsAddedAgainUntilTheLimit(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Limits.Placements = 3
		h.rd.refuseLinks(outcome.ConfirmedAbsent, "not listed")
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(5 * time.Minute)
		st := h.expect(id, grab.PhaseFailed).State
		if tried := len(h.rd.submits()); tried != 3 || st.FailureVerdict.Kind() != outcome.VerdictNone {
			t.Errorf("submitted %d times, verdict %s", tried, st.FailureVerdict)
		}
		h.noItem(hash)
	})
}

func TestAnAccountErrorAtTheLinkPausesTheAccountAndKeepsPolling(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) { h.rd.refuseLinks(outcome.AccountError, "fair usage limit") },
		func(t *testing.T, h *harness) {
			id := h.add(torrentOf(hash))
			after(time.Minute)
			h.expect(id, grab.PhaseProvider)
			h.wantIntents(store.OutboxFilter{})
			if asked := len(h.rd.resolvedLinks()); asked != 1 {
				t.Errorf("resolved %d links on a paused account", asked)
			}
			if !strings.Contains(h.logs.String(), "A provider account is paused") {
				t.Error("the account was not paused")
			}
			h.rd.script(func() { h.rd.onResolve = nil })
			after(10 * time.Minute)
			h.expect(id, grab.PhaseComplete)
		})
}

func (h *harness) repairOf(source store.SightingSource, itemIDs ...string) runtime.RepairReport {
	h.tb.Helper()
	report, err := h.runtime.Repair(h.tb.Context(), source, itemIDs...)
	if err != nil {
		h.tb.Fatal(err)
	}
	settle()
	return report
}

func (h *harness) sightings(bucket string) int {
	h.tb.Helper()
	seen, err := h.runtime.BreakerSightings(h.tb.Context(), bucket, time.Time{})
	if err != nil {
		h.tb.Fatal(err)
	}
	return len(seen)
}

func TestADeepRepairFindsARefusedLinkThatASweepDoesNot(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		source  store.SightingSource
		itemIDs []string
	}{
		"stream of one item":    {store.SightingStream, []string{hash}},
		"manual check":          {store.SightingManual, []string{hash}},
		"stream of the library": {store.SightingStream, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, (*harness).standardProber, func(t *testing.T, h *harness) {
				h.library(hash)
				h.rd.refuseLinks(outcome.ProviderRejected, infringing)
				before := len(h.rd.resolvedLinks())
				if report := h.repair(); len(report.Broken) != 0 || h.item(hash).Bad {
					t.Errorf("a sweep reported %+v", report)
				}
				if got := len(h.rd.resolvedLinks()); got != before {
					t.Errorf("a sweep resolved %d links", got-before)
				}
				if report := h.repairOf(tc.source, tc.itemIDs...); !slices.Equal(report.Broken, []string{hash}) {
					t.Errorf("reported %+v", report)
				}
				h.wantRefusedAndReacquired(hash)
			})
		})
	}
}

func (h *harness) wantRefusedAndReacquired(itemID string) {
	h.tb.Helper()
	item := h.item(itemID)
	for _, file := range item.Files {
		if !item.Bad || !file.Broken || !strings.Contains(file.BrokenReason, infringing) {
			h.tb.Errorf("the item is bad=%v with %+v", item.Bad, file)
		}
	}
	if _, reacquired := h.arr.counts(); reacquired != len(item.Files) {
		h.tb.Errorf("reacquired %d files of %d", reacquired, len(item.Files))
	}
}

func TestASweepKeepsARefusedLinkBrokenUntilADeepRepairResolvesIt(t *testing.T) {
	t.Parallel()
	simulate(t, (*harness).standardProber, func(t *testing.T, h *harness) {
		h.library(hash)
		h.rd.refuseLinks(outcome.ProviderRejected, infringing)
		h.repairOf(store.SightingStream, hash)
		if report := h.repair(); len(report.Recovered) != 0 || !h.item(hash).Bad {
			t.Errorf("a sweep reported %+v", report)
		}
		if item := h.item(hash); !item.Files[0].Broken || item.Files[0].ReacquireRequestedAt.IsZero() {
			t.Errorf("a sweep cleared %+v", item.Files[0])
		}
		h.rd.script(func() { h.rd.onResolve = nil })
		if report := h.repairOf(store.SightingStream, hash); !slices.Equal(report.Recovered, []string{hash}) {
			t.Errorf("reported %+v", report)
		}
		if h.item(hash).Bad {
			t.Error("the item is still bad")
		}
	})
}

func TestAnInconclusiveLinkIsNeitherHealthyNorBroken(t *testing.T) {
	t.Parallel()
	simulate(t, (*harness).standardProber, func(t *testing.T, h *harness) {
		h.library(hash)
		h.rd.refuseLinks(outcome.TransientError, "status 503")
		report := h.repairOf(store.SightingStream, hash)
		if !slices.Equal(report.Unknown, []string{hash}) || len(report.Broken) != 0 || h.item(hash).Bad {
			t.Errorf("reported %+v", report)
		}
		h.wantIntents(store.OutboxFilter{Kinds: []grab.IntentKind{grab.IntentArrReacquire}})
	})
}

func TestACancelledDeepProbeIsUnsureAndResolvesNothing(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		item := h.library(hash)
		prober, err := runtime.NewProber(runtime.ProberConfig{Providers: []provider.Client{h.rd}})
		if err != nil {
			t.Fatal(err)
		}
		before := len(h.rd.resolvedLinks())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		health := prober.ProbeDeep(ctx, item)
		if len(health) != 2 || len(h.rd.resolvedLinks()) != before {
			t.Fatalf("probed %+v and resolved %d links", health, len(h.rd.resolvedLinks())-before)
		}
		for _, file := range health {
			if file.Health() != runtime.HealthUnknown {
				t.Errorf("a cancelled check says %v", file)
			}
		}
	})
}

func TestARefusedLinkSwitchesToABackupWithoutABreakerSighting(t *testing.T) {
	t.Parallel()
	simulate(t, everyProvider, func(t *testing.T, h *harness) {
		h.twoPlacements()
		h.tbx.refuseLinks(outcome.ProviderRejected, infringing)
		report := h.repairOf(store.SightingStream, hash)
		if !slices.Equal(report.Switched, []string{hash}) || len(report.Broken) != 0 {
			t.Errorf("reported %+v", report)
		}
		if item := h.item(hash); item.Bad || item.Active.Provider != realdebrid {
			t.Errorf("the item is %+v", item)
		}
		_, reacquired := h.arr.counts()
		if reacquired != 0 || h.sightings("Sonarr:torbox") != 0 {
			t.Errorf("reacquired %d files, sighted %d times", reacquired, h.sightings("Sonarr:torbox"))
		}
	})
}

func TestABackupThatRefusesItsLinksIsNoBackup(t *testing.T) {
	t.Parallel()
	simulate(t, everyProvider, func(t *testing.T, h *harness) {
		h.twoPlacements()
		h.rd.refuseLinks(outcome.ProviderRejected, infringing)
		h.tbx.refuseLinks(outcome.ProviderRejected, infringing)
		report := h.repairOf(store.SightingStream, hash)
		if !slices.Equal(report.Broken, []string{hash}) || len(report.Switched) != 0 {
			t.Errorf("reported %+v", report)
		}
		if _, reacquired := h.arr.counts(); reacquired != 2 {
			t.Errorf("reacquired %d files", reacquired)
		}
	})
}

func TestAnAlreadyRequestedReacquireDoesNotTripTheBreakerAgain(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.standardProber()
		h.config.Outbox.Breaker.Threshold = 1
	}, func(t *testing.T, h *harness) {
		h.library(hash)
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.ConfirmedAbsent, "not listed") })
		if report := h.repair(); len(report.Tripped) != 1 {
			t.Fatalf("reported %+v", report)
		}
		after(2 * time.Hour)
		if _, reacquired := h.arr.counts(); reacquired != 2 {
			t.Fatalf("reacquired %d files after the breaker closed", reacquired)
		}
		recorded := h.sightings("Sonarr:RealDebrid")
		for range 2 {
			if report := h.repair(); len(report.Tripped) != 0 || !slices.Equal(report.Broken, []string{hash}) {
				t.Errorf("reported %+v", report)
			}
		}
		if got := h.sightings("Sonarr:RealDebrid"); got != recorded {
			t.Errorf("recorded %d new sightings", got-recorded)
		}
		state, err := h.runtime.Breaker().Check(t.Context(), "Sonarr:RealDebrid")
		if err != nil || state.Tripped {
			t.Errorf("the breaker is %+v, %v", state, err)
		}
	})
}

func TestASweepLeavesAnUnreferencedItemAlone(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		pruning(h)
		h.standardProber()
	}, func(t *testing.T, h *harness) {
		h.library(hash)
		h.library(otherHash)
		h.references.set(hash, runtime.Unreferenced)
		h.references.set(otherHash, runtime.Referenced)
		h.prune()
		if got := h.ledger(); !slices.Equal(got, []string{hash}) {
			t.Fatalf("the ledger holds %q", got)
		}
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.ConfirmedAbsent, "not listed") })
		polls := h.rd.polls()
		report := h.repair()
		if report.Checked != 1 || !slices.Equal(report.Broken, []string{otherHash}) || h.rd.polls() != polls+1 {
			t.Errorf("reported %+v after %d polls", report, h.rd.polls()-polls)
		}
		_, reacquired := h.arr.counts()
		if h.item(hash).Bad || reacquired != 2 || h.sightings("Sonarr:RealDebrid") != 1 {
			t.Errorf("reacquired %d files with %d sightings", reacquired, h.sightings("Sonarr:RealDebrid"))
		}
		if targeted := h.repairOf(store.SightingStream, hash); !slices.Equal(targeted.Broken, []string{hash}) {
			t.Errorf("a targeted repair reported %+v", targeted)
		}
	})
}
