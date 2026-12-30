package runtime_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

func TestADeleteThatKeepsTheFilesIsReapedWithNothingOwed(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Profiles = profiles(t)
	}, func(t *testing.T, h *harness) {
		id := h.add(nzbOf(h.site.post("Show.S01E02.mkv", video(partSize))))
		after(time.Second)
		dir := h.expect(id, grab.PhaseComplete).State.Admission.DownloadDir
		h.remove(id, false)
		h.wantIntents(store.OutboxFilter{GrabID: id})
		after(time.Second)
		if !h.gone(id) || len(h.tree(dir)) != 1 {
			t.Errorf("gone %v, files %q", h.gone(id), h.tree(dir))
		}
		h.item(id)
	})
}

func TestADeletedGrabStaysUntilWhatItOwesIsDone(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit, h.rd.onPoll = acceptedQueued, downloading(0.5)
		h.rd.onDelete = func(placement outcome.PlacementContext) outcome.Observation {
			return outcome.TransientError(placement, "status 520")
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		h.remove(id, true)
		after(10 * time.Minute)
		h.expect(id, grab.PhaseDeleting)
		h.wantIntents(store.OutboxFilter{GrabID: id}, "dir_cleanup done", "provider_delete pending")
		h.rd.script(func() { h.rd.onDelete = nil })
		after(20 * time.Minute)
		if !h.gone(id) {
			t.Error("the grab outlived what it owed")
		}
		h.wantIntents(store.OutboxFilter{GrabID: id}, "dir_cleanup done", "provider_delete done")
	})
}

func TestFailedGrabsExpireAfterRetentionAndTerminalArrFail(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.FailedRetention = 24 * time.Hour
		h.config.Timing.OutboxDoneRetention = 48 * time.Hour
		h.config.Timing.OutboxDeadRetention = 72 * time.Hour
		h.config.Timing.Housekeeping, h.config.Outbox.PollInterval = time.Hour, time.Hour
		h.config.Outbox.Backoff.Base = time.Hour
		h.config.Outbox.Backoff.Cap = 2 * time.Hour
		h.config.Outbox.MaxAttempts.ArrFail = 100
		h.rd.onSubmit = refusing(outcome.ProviderRejected, "infringing file")
		// Keep arr_fail pending while Arr is unreachable.
		h.arr.onFail = func(_ context.Context, _ arr.FailGrabRequest) arr.DeliveryResult {
			return arr.DeliveryResult{Kind: arr.Retryable, Reason: "arr unreachable"}
		}
	}, func(t *testing.T, h *harness) {
		owned := h.add(torrentOf(hash))
		personal := torrentOf(otherHash)
		personal.Category = "manual"
		loose := h.add(personal)
		uploaded := torrentOf(thirdHash)
		uploaded.Manual = true
		manual := h.add(uploaded)

		after(23 * time.Hour)
		for _, id := range []string{owned, loose, manual} {
			h.expect(id, grab.PhaseFailed)
		}

		// Manual/unowned grabs expire after FailedRetention; owned grab stays while arr_fail is pending.
		after(3 * time.Hour)
		if !h.gone(loose) || !h.gone(manual) {
			t.Error("a manual failure outlived the retention")
		}
		h.expect(owned, grab.PhaseFailed)
		h.wantIntents(
			store.OutboxFilter{GrabID: owned, Kinds: []grab.IntentKind{grab.IntentArrFail}},
			"arr_fail pending",
		)

		// Even well past FailedRetention, an in-flight arr_fail prevents expiration.
		after(72 * time.Hour)
		h.expect(owned, grab.PhaseFailed)

		// Once Arr recovers and arr_fail finishes, retention starts from arr_fail completion.
		h.arr.script(func() { h.arr.onFail = nil })
		after(3 * time.Hour)
		h.wantIntents(store.OutboxFilter{GrabID: owned, Kinds: []grab.IntentKind{grab.IntentArrFail}}, "arr_fail done")
		h.expect(owned, grab.PhaseFailed)

		// Before FailedRetention after arr_fail finished, owned grab still exists.
		after(18 * time.Hour)
		h.expect(owned, grab.PhaseFailed)

		// After FailedRetention from arr_fail completion, owned grab expires and is reaped.
		after(8 * time.Hour)
		if !h.gone(owned) {
			t.Error("an Arr-owned failed grab outlived retention after arr_fail completed")
		}

		// After OutboxDoneRetention from arr_fail completion, the terminal arr_fail intent is pruned.
		after(48 * time.Hour)
		h.wantIntents(store.OutboxFilter{GrabID: owned})
	})
}

func TestDeadArrFailGrabExpiresAndPrunesAfterDeadRetention(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.FailedRetention = 24 * time.Hour
		h.config.Timing.OutboxDoneRetention = 24 * time.Hour
		h.config.Timing.OutboxDeadRetention = 96 * time.Hour
		h.config.Timing.Housekeeping, h.config.Outbox.PollInterval = time.Hour, time.Hour
		h.config.Outbox.MaxAttempts.ArrFail = 1
		h.rd.onSubmit = refusing(outcome.ProviderRejected, "infringing file")
		h.arr.onFail = func(_ context.Context, _ arr.FailGrabRequest) arr.DeliveryResult {
			return arr.DeliveryResult{Kind: arr.Permanent, Reason: "bad api key"}
		}
	}, func(t *testing.T, h *harness) {
		owned := h.add(torrentOf(hash))
		after(2 * time.Hour)
		h.expect(owned, grab.PhaseFailed)
		h.wantIntents(store.OutboxFilter{GrabID: owned, Kinds: []grab.IntentKind{grab.IntentArrFail}}, "arr_fail dead")

		// Grab expires after FailedRetention even though arr_fail dead-lettered, but dead intent survives until DeadRetention.
		after(26 * time.Hour)
		if !h.gone(owned) {
			t.Fatal("failed grab with dead arr_fail did not expire after FailedRetention")
		}
		h.wantIntents(store.OutboxFilter{GrabID: owned, Kinds: []grab.IntentKind{grab.IntentArrFail}}, "arr_fail dead")

		// After OutboxDeadRetention, dead arr_fail is pruned too.
		after(80 * time.Hour)
		h.wantIntents(store.OutboxFilter{GrabID: owned})
	})
}

func (h *harness) age(dirs ...string) {
	h.tb.Helper()
	old := time.Now().Add(-100 * 24 * time.Hour)
	for _, dir := range dirs {
		for _, name := range h.tree(dir) {
			if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
				h.tb.Fatal(err)
			}
		}
	}
}

func (h *harness) checkManifests(want map[string]bool) {
	h.tb.Helper()
	for id, keep := range want {
		if kept, err := h.manifests.Exists(id); err != nil || kept != keep {
			h.tb.Errorf("manifest %q is kept: %v, %v; want %v", id, kept, err, keep)
		}
	}
}

func TestOrphanedUploadsAndManifestsAreCollected(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) { h.config.Limits.UsenetAttempts = 1000 }, func(t *testing.T, h *harness) {
		published := h.add(nzbOf(h.site.post("Show.S01E02.mkv", video(partSize))))
		after(time.Second)
		h.expect(published, grab.PhaseComplete)
		h.remove(published, false)
		after(2 * time.Second)
		document := h.site.post("Show.S01E03.mkv", video(partSize))
		h.site.source.set(func() { h.site.source.broken = true })
		waiting := h.add(nzbOf(document))
		after(time.Second)
		if !h.gone(published) {
			t.Fatal("the published grab was not reaped")
		}
		for _, id := range []string{waiting, "orphan"} {
			if err := h.manifests.Write(meta.Manifest{ID: id, Name: id}); err != nil {
				t.Fatal(err)
			}
		}
		orphan := filepath.Join(h.staging, "ORPHAN.nzb")
		if err := os.WriteFile(orphan, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.age(h.staging, filepath.Join(h.dir, "meta"))
		if err := h.runtime.Housekeep(t.Context()); err != nil {
			t.Fatal(err)
		}
		if exists(t, orphan) || !exists(t, filepath.Join(h.staging, waiting+".nzb")) {
			t.Errorf("staging holds %q", h.tree(h.staging))
		}
		h.checkManifests(map[string]bool{h.item(published).NZBMetaID: true, waiting: true, "orphan": false})
	})
}

func TestEveryUnfinishedGrabResumesAfterARestart(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit, h.rd.onPoll = acceptedQueued, downloading(0.5)
	}, func(t *testing.T, h *harness) {
		polled := h.add(torrentOf(hash))
		settle()
		h.rd.script(func() { h.rd.onSubmit = refusing(outcome.Throttled, "full") })
		throttled := h.add(torrentOf(otherHash))
		settle()
		h.rd.script(func() { h.rd.onSubmit = refusing(outcome.TransientError, "status 520") })
		queued := h.add(torrentOf(thirdHash))
		settle()
		doomed := h.add(nzbOf([]byte("not an nzb")))
		after(time.Second)
		h.stop()
		h.expect(polled, grab.PhaseProvider)
		h.expect(throttled, grab.PhaseThrottled)
		interrupted := h.expect(queued, grab.PhaseQueued)
		next, _, err := grab.Transition(interrupted.State, grab.SubmitStarted{At: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.store.CommitTransition(t.Context(), store.CommitTransitionParams{
			From: interrupted.State, Next: next, At: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		h.remove(doomed, true)
		h.expect(doomed, grab.PhaseDeleting)
		h.rd.script(func() { h.rd.onSubmit, h.rd.onPoll = acceptedCached(t), readied(t) })
		h.start()
		after(7 * time.Minute)
		for _, id := range []string{polled, throttled, queued} {
			h.expect(id, grab.PhaseComplete)
		}
		if !h.gone(doomed) {
			t.Error("the deleted grab was not reaped")
		}
		if again := len(h.rd.deletes()); again != 0 {
			t.Errorf("the restart deleted %q", h.rd.deletes())
		}
	})
}

func TestARestartGivesAStalledGrabItsFullTime(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.Deadlines.AwaitingLinks = 2 * time.Hour
		h.config.Timing.Poll = 5 * time.Minute
		h.rd.onPoll = func(placement outcome.PlacementContext) provider.PollResult {
			return provider.PollResult{Observation: outcome.FinalizingNoLinks(placement)}
		}
	}, func(_ *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(90 * time.Minute)
		h.expect(id, grab.PhaseAwaitingLinks)
		h.stop()
		<-time.After(24 * time.Hour)
		h.start()
		after(time.Hour)
		h.expect(id, grab.PhaseAwaitingLinks)
		after(70 * time.Minute)
		h.expect(id, grab.PhaseFailed)
	})
}

func TestAFinishedActionIsNotRunAgain(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		h.expect(id, grab.PhaseComplete)
		before := h.item(hash)
		h.stop()
		path := filepath.Join(h.grab(id).State.Admission.DownloadDir, "Season 1", "Show.S01E01.mkv")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		h.start()
		second := h.add(torrentOf(otherHash))
		after(time.Second)
		h.expect(second, grab.PhaseComplete)
		if after := h.item(hash); after.UpdatedAt != before.UpdatedAt || exists(t, path) {
			t.Error("a finished grab ran its action again")
		}
	})
}

func TestAnActionInterruptedByAStopRunsAgain(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.links.answer = func(ctx context.Context, _ runtime.DownloadRequest, into io.Writer) error {
			if _, err := io.WriteString(into, "half"); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
	}, func(t *testing.T, h *harness) {
		request := torrentOf(hash)
		request.DownloadAction = profile.ActionDownload
		id := h.add(request)
		after(time.Second)
		h.stop()
		dir := h.expect(id, grab.PhaseActing).State.Admission.DownloadDir
		if got := h.tree(dir); len(got) != 0 {
			t.Errorf("the interrupted download left %q", got)
		}
		h.noItem(hash)
		h.links.answer = nil
		h.start()
		after(time.Second)
		h.expect(id, grab.PhaseComplete)
		if got := h.tree(dir); len(got) != 2 {
			t.Errorf("the restart wrote %q", got)
		}
	})
}

func TestTheRuntimeStartsOnceAndStopsCleanly(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		built, err := runtime.New(h.config)
		if err != nil {
			t.Fatal(err)
		}
		if err = built.Stop(t.Context()); err == nil {
			t.Error("stopped before it started")
		}
		if err = built.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		news, cancel := built.SubscribeLibraryChanges()
		if err = built.Start(t.Context()); err == nil {
			t.Error("started twice")
		}
		if err = built.Stop(t.Context()); err != nil {
			t.Error(err)
		}
		if _, open := <-news; open {
			t.Error("a subscription outlived the runtime")
		}
		cancel()
		late, stop := built.SubscribeLibraryChanges()
		defer stop()
		if _, open := <-late; open {
			t.Error("a late subscription is open")
		}
	})
}

func TestARuntimeNeedsItsParts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for name, change := range map[string]func(c *runtime.Config){
			"store":     func(c *runtime.Config) { c.Store = nil },
			"stager":    func(c *runtime.Config) { c.Stager = nil },
			"mount":     func(c *runtime.Config) { c.MountRoot = "mount" },
			"downloads": func(c *runtime.Config) { c.DownloadRoot = "downloads" },
			"streams":   func(c *runtime.Config) { c.StreamURL = nil },
			"manifests": func(c *runtime.Config) { c.Manifests = nil },
			"rules":     func(c *runtime.Config) { c.UsenetRules = nil },
			"timing":    func(c *runtime.Config) { c.Timing.Poll = -1 },
			"limits":    func(c *runtime.Config) { c.Limits.Placements = -1 },
			"providers": func(c *runtime.Config) { c.Providers = slices.Concat(c.Providers, c.Providers) },
		} {
			h := newHarness(t)
			change(&h.config)
			if _, err := runtime.New(h.config); err == nil {
				t.Errorf("a runtime was built with bad %s", name)
			}
		}
	})
}
