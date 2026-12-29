package runtime_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func TestACachedTorrentIsLinkedAndPublished(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		news, cancel := h.runtime.SubscribeLibraryChanges()
		defer cancel()
		id := h.add(torrentOf(hash))
		settle()
		held := h.expect(id, grab.PhaseComplete)
		dir := filepath.Join(h.downloads, "tv", id)
		if held.State.Admission.DownloadDir != dir {
			t.Errorf("the grab writes to %q, want %q", held.State.Admission.DownloadDir, dir)
		}
		if got := h.tree(h.downloads); !slices.Equal(got, []string{
			filepath.Join(
				"tv",
				id,
				"Season 1",
				"Show.S01E01.mkv",
			),
			filepath.Join("tv", id, "Season 1", "Show.S01E01.srt"),
		}) {
			t.Errorf("the downloads hold %q", got)
		}
		target, err := os.Readlink(filepath.Join(dir, "Season 1", "Show.S01E01.mkv"))
		if err != nil || target != filepath.Join(h.mount, "Show.S01E01", "Show.S01E01.mkv") {
			t.Errorf("the link points to %q, %v", target, err)
		}
		h.checkPublished(held.State)
		if change := <-news; !slices.Equal(change.Changed, []string{hash}) || len(change.Removed) != 0 {
			t.Errorf("announced %+v", change)
		}
		if submitted := h.rd.submits(); len(submitted) != 1 || !submitted[0].DownloadUncached {
			t.Errorf("submitted %+v, want the uncached choice of the admission once", submitted)
		}
		h.wantIntents(store.OutboxFilter{})
	})
}

func (h *harness) checkPublished(st grab.State) {
	h.tb.Helper()
	item := h.item(hash)
	if item.MountPath != filepath.Join(h.mount, "Show.S01E01") || item.Category != "tv" || len(item.Files) != 2 {
		h.tb.Errorf("published %+v", item)
	}
	for _, file := range item.Files {
		if len(file.ID) != 16 {
			h.tb.Errorf("file %q has the id %q", file.Name, file.ID)
		}
	}
	if item.Active != st.Active.Key() || len(item.Placements) != 1 {
		h.tb.Errorf("published at %+v, want %+v", item.Active, st.Active.Key())
	}
}

func TestAnUncachedTorrentIsFollowedUntilItsLinksAreReady(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit, h.rd.onPoll = acceptedQueued, downloading(0.5)
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(15 * time.Second)
		if held := h.expect(id, grab.PhaseProvider); held.State.Progress != 0.5 {
			t.Errorf("progress is %v", held.State.Progress)
		}
		h.rd.script(func() {
			h.rd.onPoll = func(placement outcome.PlacementContext) provider.PollResult {
				return provider.PollResult{Observation: outcome.FinalizingNoLinks(placement)}
			}
		})
		after(15 * time.Second)
		h.expect(id, grab.PhaseAwaitingLinks)
		h.rd.script(func() { h.rd.onPoll = readied(t) })
		after(15 * time.Second)
		h.expect(id, grab.PhaseComplete)
		if item := h.item(hash); len(item.Files) != 2 {
			t.Errorf("published %+v", item)
		}
	})
}

func TestAThrottledGrabTakesTheSlotAnotherFrees(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.Deadlines.Throttled = time.Hour
		h.config.Timing.Deadlines.ThrottledMax = time.Hour
		h.rd.onSubmit, h.rd.onPoll = acceptedQueued, downloading(0.5)
	}, func(t *testing.T, h *harness) {
		first := h.add(torrentOf(hash))
		settle()
		h.rd.script(func() { h.rd.onSubmit = refusing(outcome.Throttled, "too many active torrents") })
		second := h.add(torrentOf(otherHash))
		third := h.add(torrentOf(thirdHash))
		settle()
		h.expect(second, grab.PhaseThrottled)
		h.expect(third, grab.PhaseThrottled)
		h.rd.script(func() { h.rd.onSubmit, h.rd.onPoll = acceptedCached(t), readied(t) })
		after(time.Minute)
		for _, id := range []string{first, second, third} {
			h.expect(id, grab.PhaseComplete)
		}
	})
}

func TestAThrottledGrabTriesAgainAtItsDeadline(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit = refusing(outcome.Throttled, "too many active torrents")
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(50 * time.Second)
		h.expect(id, grab.PhaseThrottled)
		if tried := len(h.rd.submits()); tried != 1 {
			t.Errorf("submitted %d times before the deadline", tried)
		}
		h.rd.script(func() { h.rd.onSubmit = acceptedCached(t) })
		after(30 * time.Second)
		h.expect(id, grab.PhaseComplete)
	})
}

func TestAProviderOutageNeverCostsTheTorrent(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.Deadlines.Stalled = 2 * time.Hour
		h.rd.onSubmit, h.rd.onPoll = acceptedQueued, downloading(0.3)
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(time.Minute)
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.TransientError, "status 520") })
		after(12 * time.Hour)
		h.expect(id, grab.PhaseProvider)
		h.wantIntents(store.OutboxFilter{})
		if polled := h.rd.polls(); polled > 200 {
			t.Errorf("polled %d times during the outage, want it backed off", polled)
		}
		h.rd.script(func() { h.rd.onPoll = readied(t) })
		after(6 * time.Minute)
		h.expect(id, grab.PhaseComplete)
		if deleted := h.rd.deletes(); len(deleted) != 0 || len(h.rd.submits()) != 1 {
			t.Errorf("deleted %q and submitted %d times", deleted, len(h.rd.submits()))
		}
	})
}

func TestAStalledDownloadFailsWithoutABlocklist(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.Poll = 5 * time.Minute
		h.rd.onSubmit, h.rd.onPoll = acceptedQueued, downloading(0.3)
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(5 * time.Hour)
		h.expect(id, grab.PhaseProvider)
		after(2 * time.Hour)
		if st := h.expect(id, grab.PhaseFailed).State; st.FailureVerdict.Kind() != outcome.VerdictNone {
			t.Errorf("a stall has the verdict %s", st.FailureVerdict)
		}
		h.wantIntents(store.OutboxFilter{}, "arr_fail cancelled")
		if failed, _ := h.arr.counts(); failed != 0 {
			t.Errorf("the arr was told of %d failures", failed)
		}
	})
}

func TestAnAnswerAboutAnEarlierAttemptIsDropped(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit, h.rd.onPoll = acceptedQueued, downloading(0.3)
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		first := h.expect(id, grab.PhaseProvider)
		raced := false
		h.rd.script(func() {
			h.rd.onPoll = func(placement outcome.PlacementContext) provider.PollResult {
				if raced {
					return downloading(0.4)(placement)
				}
				raced = true
				h.replacePlacement(first.State.ID)
				return reporting(outcome.ProviderRejected, "dead torrent")(placement)
			}
		})
		after(15 * time.Second)
		held := h.expect(id, grab.PhaseProvider)
		if held.State.Active.ProviderTorrentID() != "NEW" || held.State.FailureSeq != 0 {
			t.Errorf("the stale answer left %+v", held.State)
		}
		if failed, _ := h.arr.counts(); failed != 0 {
			t.Errorf("the arr was told of %d failures", failed)
		}
	})
}

func (h *harness) replacePlacement(id string) {
	h.tb.Helper()
	held := h.grab(id)
	next, intents, err := grab.Transition(held.State, grab.ProviderObserved{
		Placement: held.State.Active, At: time.Now(),
		Observation: outcome.ConfirmedAbsent(held.Placements[0].Context(), "gone"),
	})
	if err != nil {
		h.tb.Error(err)
		return
	}
	committed, err := h.store.CommitTransition(h.tb.Context(), store.CommitTransitionParams{
		From: held.State, Next: next, Intents: intents, At: time.Now(),
	})
	if err != nil {
		h.tb.Error(err)
		return
	}
	if _, err = h.store.AttachPlacement(h.tb.Context(), store.AttachPlacementParams{
		From: committed.Grab.State, Provider: realdebrid, AccountID: account, ProviderTorrentID: "NEW",
		ProviderPhase: grab.ProviderQueued, AddedAt: time.Now(), At: time.Now(),
	}); err != nil {
		h.tb.Error(err)
	}
}

func TestARejectedTorrentIsBlocklistedAndDeleted(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit, h.rd.onPoll = acceptedQueued, reporting(outcome.ProviderRejected, "infringing file")
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(15 * time.Second)
		if st := h.expect(id, grab.PhaseFailed).State; st.FailureVerdict.Kind() != outcome.VerdictProviderRejected {
			t.Errorf("the verdict is %s", st.FailureVerdict)
		}
		h.wantIntents(store.OutboxFilter{GrabID: id}, "arr_fail done", "provider_delete done")
		if failed, _ := h.arr.counts(); failed != 1 || !slices.Equal(h.rd.deletes(), []string{"R1"}) {
			t.Errorf("the arr heard %d failures, the provider deletes %q", failed, h.rd.deletes())
		}
	})
}

func TestARejectionByOneProviderNeedsTheOthersToAgree(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Providers = []provider.Client{h.rd, h.tbx}
		h.rd.onSubmit = refusing(outcome.ProviderRejected, "not cached")
		h.tbx.onSubmit = refusing(outcome.AccountError, "the subscription ended")
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(4 * time.Minute)
		if st := h.grab(id).State; st.Phase != grab.PhaseQueued || st.FailureSeq != 0 {
			t.Errorf("the grab is %s with %d failures", st.Phase, st.FailureSeq)
		}
		if asked := len(h.tbx.submits()); asked != 1 {
			t.Errorf("the paused account was asked %d times", asked)
		}
		if asked := len(h.rd.submits()); asked < 2 {
			t.Errorf("the other account was asked %d times", asked)
		}
		h.wantIntents(store.OutboxFilter{})
		h.tbx.script(func() { h.tbx.onSubmit = acceptedCached(t) })
		after(10 * time.Minute)
		h.expect(id, grab.PhaseComplete)
	})
}

func TestAPinnedGrabGoesOnlyToItsProvider(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Providers = []provider.Client{h.rd, h.tbx}
	}, func(t *testing.T, h *harness) {
		request := torrentOf(hash)
		request.Provider = torbox
		request.Source = []byte("d4:infoe")
		id := h.add(request)
		settle()
		h.expect(id, grab.PhaseComplete)
		if len(h.rd.submits()) != 0 || len(h.tbx.submits()) != 1 {
			t.Fatalf("asked %d and %d times", len(h.rd.submits()), len(h.tbx.submits()))
		}
		if got := string(h.tbx.submits()[0].TorrentBytes); got != "d4:infoe" {
			t.Errorf("submitted the torrent %q", got)
		}
		request = torrentOf(otherHash)
		request.Provider = "alldebrid"
		missing := h.add(request)
		after(time.Minute)
		h.expect(missing, grab.PhaseQueued)
	})
}

func TestAnAbsentTorrentIsAddedAgainUntilTheLimit(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Limits.Placements = 3
		h.rd.onSubmit, h.rd.onPoll = acceptedQueued, reporting(outcome.NotYetVisible, "settling")
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(10 * time.Minute)
		h.expect(id, grab.PhaseProvider)
		if tried := len(h.rd.submits()); tried != 1 {
			t.Errorf("a torrent not yet visible was submitted %d times", tried)
		}
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.ConfirmedAbsent, "not listed") })
		after(5 * time.Minute)
		held := h.expect(id, grab.PhaseFailed)
		if tried := len(h.rd.submits()); tried != 3 || len(held.Placements) != 3 {
			t.Errorf("submitted %d times with %d placements", tried, len(held.Placements))
		}
		if held.State.FailureVerdict.Kind() != outcome.VerdictNone || len(h.rd.deletes()) != 0 {
			t.Errorf("verdict %s, deletes %q", held.State.FailureVerdict, h.rd.deletes())
		}
	})
}

func TestAnUnwantedTorrentLeftByASubmitIsDeleted(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit = func(
			_ context.Context, _ provider.SubmitRequest, placement outcome.PlacementContext,
		) provider.SubmitResult {
			return provider.SubmitResult{Observation: outcome.TransientError(placement, "timeout"), Leftover: placement}
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(2 * time.Second)
		h.expect(id, grab.PhaseQueued)
		if got := h.rd.deletes(); !slices.Equal(got, []string{"R1"}) {
			t.Errorf("deleted %q", got)
		}
	})
}

func TestAGrabDeletedDuringItsSubmitLeavesNoTorrent(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit = func(
			ctx context.Context, request provider.SubmitRequest, placement outcome.PlacementContext,
		) provider.SubmitResult {
			select {
			case <-time.After(40 * time.Second):
				return acceptedQueued(ctx, request, placement)
			case <-ctx.Done():
				return provider.SubmitResult{Observation: outcome.TransientError(placement, "cancelled")}
			}
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		h.expect(id, grab.PhaseSubmitting)
		h.remove(id, true)
		after(80 * time.Second)
		if !h.gone(id) || !slices.Equal(h.rd.deletes(), []string{"R1"}) {
			t.Errorf("gone %v, deleted %q", h.gone(id), h.rd.deletes())
		}
	})
}

func TestAGrabDeletedDuringASlowPollIsReapedAtOnce(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.Poll = time.Hour
		h.rd.onSubmit = acceptedQueued
		h.rd.onPoll = func(placement outcome.PlacementContext) provider.PollResult {
			<-time.After(30 * time.Second)
			return downloading(0.5)(placement)
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(time.Hour + 5*time.Second)
		h.expect(id, grab.PhaseProvider)
		h.remove(id, true)
		after(time.Minute)
		if !h.gone(id) {
			t.Errorf("the grab is still %s", h.grab(id).State.Phase)
		}
	})
}

func TestAReleaseWithNoAllowedFilesFailsPlainly(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onPoll = func(placement outcome.PlacementContext) provider.PollResult {
			return provider.PollResult{Observation: outcome.Ready(placement), FilesJSON: "[]", NoAllowedFiles: true}
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		if st := h.expect(id, grab.PhaseFailed).State; st.FailureVerdict.Kind() != outcome.VerdictNone {
			t.Errorf("the verdict is %s", st.FailureVerdict)
		}
		h.noItem(hash)
	})
}

func TestARegrabKeepsThePathAndFileIDs(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		first := h.add(torrentOf(hash))
		settle()
		before := h.item(hash)
		h.remove(first, true)
		after(5 * time.Second)
		if !h.gone(first) || len(h.rd.deletes()) != 0 {
			t.Fatalf("gone %v; the published torrent lost %q", h.gone(first), h.rd.deletes())
		}
		request := torrentOf(hash)
		request.ReleaseName = "Another.Name"
		second := h.add(request)
		after(5 * time.Second)
		h.expect(second, grab.PhaseComplete)
		again := h.item(hash)
		if again.MountPath != before.MountPath || again.Files[0].ID != before.Files[0].ID {
			t.Errorf("published %+v, then %+v", before, again)
		}
		if again.Active.ProviderTorrentID != "R2" || !slices.Equal(h.rd.deletes(), []string{"R1"}) {
			t.Errorf("active %+v, deleted %q", again.Active, h.rd.deletes())
		}
	})
}

func TestAFailedGrabCanBeRetried(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit = refusing(outcome.ProviderRejected, "infringing file")
	}, func(t *testing.T, h *harness) {
		request := torrentOf(hash)
		request.Manual = true
		id := h.add(request)
		settle()
		h.expect(id, grab.PhaseFailed)
		h.wantIntents(store.OutboxFilter{})
		h.rd.script(func() { h.rd.onSubmit = acceptedCached(t) })
		if retried, err := h.runtime.Commander().Retry(t.Context(), id); err != nil || !retried {
			t.Fatalf("Retry = %v, %v", retried, err)
		}
		settle()
		h.expect(id, grab.PhaseComplete)
	})
}

func TestTwoReleasesOfOneNameGetTheirOwnFolders(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		h.add(torrentOf(hash))
		h.add(torrentOf(otherHash))
		settle()
		one, two := h.item(hash).MountPath, h.item(otherHash).MountPath
		if one == two || filepath.Dir(one) != h.mount || filepath.Dir(two) != h.mount {
			t.Errorf("mounted at %q and %q", one, two)
		}
	})
}
