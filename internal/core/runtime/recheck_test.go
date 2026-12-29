package runtime_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet"
)

func TestTransientSubmitErrorRetainsCleanupGuard(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit = func(
			_ context.Context, request provider.SubmitRequest, placement outcome.PlacementContext,
		) provider.SubmitResult {
			h.rd.remembers(placement, request.InfoHash)
			return provider.SubmitResult{Observation: outcome.TransientError(h.rd.scope(), "truncated body")}
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		h.remove(id, true)
		after(6 * time.Minute)
		if !h.gone(id) || !slices.Equal(h.rd.deletes(), []string{"R1"}) {
			t.Fatalf("gone=%v deletes=%q, want deleted orphan R1\n%s", h.gone(id), h.rd.deletes(), h.logs)
		}
	})
}

func TestNestedSymlinkInsideGrabDirIsRejected(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks")
	}
	simulate(t, func(h *harness) {
		files := []provider.File{
			{ID: "1", Name: "episode.mkv", Path: "Extras/episode.mkv", Size: 100, Link: "https://rd/1"},
			{ID: "2", Name: "episode.mkv", Path: "Season/episode.mkv", Size: 100, Link: "https://rd/2"},
		}
		h.rd.onSubmit = func(
			_ context.Context, _ provider.SubmitRequest, placement outcome.PlacementContext,
		) provider.SubmitResult {
			return provider.SubmitResult{
				Observation:   outcome.Ready(placement),
				Placement:     placement,
				ProviderPhase: grab.ProviderReady,
				FilesJSON:     filesJSON(t, files),
			}
		}
		h.rd.onPoll = listing(t, files)
	}, func(t *testing.T, h *harness) {
		h.stop()
		req := torrentOf(hash)
		id := h.add(req)
		dir := h.grab(id).State.Admission.DownloadDir
		if err := os.MkdirAll(filepath.Join(dir, "Extras"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("Extras", filepath.Join(dir, "Season")); err != nil {
			t.Fatal(err)
		}
		h.start()
		after(2 * time.Minute)
		if held := h.grab(id); held.State.Phase == grab.PhaseComplete {
			t.Fatalf("grab completed through nested symlink Season -> Extras: files=%+v tree=%q\n%s",
				h.item(hash).Files, h.tree(dir), h.logs)
		}
	})
}

func TestKeepFilesPreservesUnrelatedUserSTRM(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.rd.onSubmit = acceptedQueued
		h.rd.onPoll = downloading(0.5)
	}, func(t *testing.T, h *harness) {
		req := torrentOf(hash)
		req.DownloadAction = profile.ActionSTRM
		id := h.add(req)
		settle()
		dir := h.grab(id).State.Admission.DownloadDir
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		userFile := filepath.Join(dir, "custom.strm")
		if err := os.WriteFile(userFile, []byte("https://other.example/watch/123\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.remove(id, false)
		after(time.Minute)
		if _, err := os.Stat(userFile); err != nil {
			t.Fatalf("user-owned .strm removed under KeepFiles: %v", err)
		}
	})
}

func TestHealthMissingWithdrawsEarlierReacquireIntent(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.standardProber()
		h.config.Outbox.Breaker.Threshold = 1
	}, func(t *testing.T, h *harness) {
		h.library(hash)
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.ConfirmedAbsent, "not listed") })
		if _, err := h.runtime.Repair(t.Context(), store.SightingManual, hash); err != nil {
			t.Fatal(err)
		}
		intents, err := h.store.ListIntents(t.Context(), store.OutboxFilter{
			ItemID: hash, Kinds: []grab.IntentKind{grab.IntentArrReacquire},
		})
		if err != nil || len(intents) == 0 {
			t.Fatalf("expected queued reacquire intents, got %d (%v)", len(intents), err)
		}
		// Now the torrent is ready again, but missing the first file (HealthMissing, not HealthBroken).
		h.rd.script(func() { h.rd.onPoll = listing(t, releaseFiles()[1:]) })
		if _, err = h.runtime.Repair(t.Context(), store.SightingManual, hash); err != nil {
			t.Fatal(err)
		}
		after, err := h.store.ListIntents(t.Context(), store.OutboxFilter{
			ItemID: hash, Kinds: []grab.IntentKind{grab.IntentArrReacquire},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, intent := range after {
			if !intent.Intent.Recovered {
				t.Errorf("stale reacquire intent %d for file %s stayed armed after HealthMissing",
					intent.ID, intent.Intent.FileID)
			}
		}
	})
}

func TestLateUsenetSuccessAfterPreparingDeadlineIsRejected(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.Deadlines.Preparing = 2 * time.Second
		realPipeline := h.config.Usenet
		h.config.Usenet = &watchedPipeline{
			UsenetPipeline: realPipeline,
			after: func(_ usenet.Request, result usenet.PipelineResult) usenet.PipelineResult {
				<-time.After(5 * time.Second)
				return result
			},
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(nzbOf(h.site.post("Late.S01E01.mkv", video(partSize))))
		after(6 * time.Second)
		st := h.grab(id).State
		if st.Phase == grab.PhaseComplete || st.Phase == grab.PhaseActing {
			t.Fatalf("late post-deadline Usenet result advanced grab to %s", st.Phase)
		}
		if exists, err := h.manifests.Exists(id); err != nil || exists {
			t.Fatalf("late manifest still exists=%v err=%v", exists, err)
		}
	})
}

func TestFailedBreakerWriteStillPersistsRecoveredFile(t *testing.T) {
	t.Parallel()
	prober := &scriptedProber{lost: map[string]bool{"Show.S01E01.mkv": true}}
	simulate(t, func(h *harness) {
		h.config.Prober = prober
		h.config.Outbox.Breaker.Threshold = 1
	}, func(t *testing.T, h *harness) {
		item := h.library(hash)
		if _, err := h.runtime.Repair(t.Context(), store.SightingManual, hash); err != nil {
			t.Fatal(err)
		}
		var recoveredID string
		for _, f := range item.Files {
			if f.Name == "Show.S01E01.mkv" {
				recoveredID = f.ID
			}
		}
		prober.lost = map[string]bool{"Show.S01E02.mkv": true}
		if _, err := h.runtime.Repair(t.Context(), store.SightingManual, hash); err != nil {
			t.Fatal(err)
		}
		intents, err := h.store.ListIntents(t.Context(), store.OutboxFilter{
			ItemID: hash, Kinds: []grab.IntentKind{grab.IntentArrReacquire},
		})
		if err != nil {
			t.Fatal(err)
		}
		foundRecovered := false
		for _, intent := range intents {
			if intent.Intent.FileID == recoveredID && intent.Intent.Recovered {
				foundRecovered = true
			}
		}
		if !foundRecovered {
			t.Fatalf("recovered file %s was not marked recovered in %+v", recoveredID, intents)
		}
	})
}
