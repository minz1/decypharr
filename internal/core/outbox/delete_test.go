package outbox_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func key() grab.PlacementKey {
	return grab.PlacementKey{Provider: providerName, AccountID: account, ProviderTorrentID: "T1"}
}

func TestASharedPlacementIsNeverDeleted(t *testing.T) {
	t.Parallel()
	for name, hold := range map[string]func(*harness){
		"another grab": func(h *harness) { h.attach("keeper", "T1") },
		"a library item": func(h *harness) {
			h.publish("item", store.LibraryFile{ID: "f1", Name: "a.mkv", RelPath: "a.mkv"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			loser := h.attach("loser", "T1")
			hold(h)
			h.rejectHeld(loser)
			h.drain(h.executor())
			if got := h.provider.deletes(); len(got) != 0 {
				t.Errorf("deleted %+v", got)
			}
			h.expectState(grab.IntentProviderDelete, store.IntentCancelled)
		})
	}
}

func TestAnUnsharedPlacementIsDeletedWithItsAddTime(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	st := h.attach("g1", "T1")
	added := h.clock.Now()
	h.clock.Advance(time.Hour)
	h.rejectHeld(st)
	h.drain(h.executor())
	got := h.provider.deletes()
	want := outcome.PlacementContext{
		Provider: providerName, AccountID: account, ProviderTorrentID: "T1", AddedAt: added,
	}
	if len(got) != 1 || got[0] != want {
		t.Errorf("deleted %+v, want %+v", got, want)
	}
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
}

func TestAFreshOrphanIsAckedOnlyOnceConfirmedAbsent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ghost := h.admit("ghost", grab.ProtocolTorrent)
	h.step(ghost, grab.DeleteRequested{At: h.clock.Now()})
	if _, err := h.store.DeleteGrab(t.Context(), ghost.ID); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Minute)
	orphaned := h.clock.Now()
	if _, err := h.store.AttachPlacement(t.Context(), h.placement(ghost, "T9")); err == nil {
		t.Fatal("attached to a deleted grab")
	}
	h.provider.script = []func(outcome.PlacementContext) outcome.Observation{
		func(p outcome.PlacementContext) outcome.Observation { return outcome.NotYetVisible(p, "settling") },
		func(p outcome.PlacementContext) outcome.Observation { return outcome.TransientError(p, "503") },
		func(p outcome.PlacementContext) outcome.Observation { return outcome.Throttled(p, "429") },
		func(p outcome.PlacementContext) outcome.Observation { return outcome.AccountError(p, "401") },
		func(outcome.PlacementContext) outcome.Observation { return outcome.Observation{} },
	}
	e := h.executor()
	for attempt := range 5 {
		h.drain(e)
		if got := h.only(grab.IntentProviderDelete); got.State != store.IntentPending {
			t.Fatalf("attempt %d left the intent %s", attempt, got.State)
		}
		h.clock.Advance(time.Hour)
	}
	h.drain(e)
	h.expectState(grab.IntentProviderDelete, store.IntentDone)
	got := h.provider.deletes()
	if len(got) != 6 {
		t.Fatalf("deletes = %d, want 6", len(got))
	}
	for _, placement := range got {
		if placement.AddedAt != orphaned {
			t.Errorf("AddedAt = %v, want %v", placement.AddedAt, orphaned)
		}
	}
}

func TestADeleteWithoutAProviderClientWaits(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.enqueue(grab.DeleteOrphanPlacement("gone", key(), "test"))
	e := h.executor(func(c *outbox.Config) {
		c.Providers = nil
		c.MaxAttempts.ProviderDelete = 2
	})
	h.drain(e)
	h.expectState(grab.IntentProviderDelete, store.IntentPending)
	h.clock.Advance(time.Hour)
	h.drain(e)
	h.expectState(grab.IntentProviderDelete, store.IntentDead)
}

func (h *harness) files(dir string) string {
	h.tb.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		h.tb.Fatal(err)
	}
	file := filepath.Join(dir, "payload")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		h.tb.Fatal(err)
	}
	return file
}

func cleanupOf(grabID, dir string) grab.Intent {
	return grab.Intent{Kind: grab.IntentDirCleanup, GrabID: grabID, DownloadDir: dir, Reason: "test"}
}

func TestDirCleanupRemovesTheGrabDirectory(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	dir := filepath.Join(h.root, "tv", "g1")
	removed := h.files(filepath.Join(dir, "nested"))
	neighbour := h.files(filepath.Join(h.root, "tv", "g2"))
	h.enqueue(cleanupOf("g1", dir))
	h.drain(h.executor())
	h.expectState(grab.IntentDirCleanup, store.IntentDone)
	if _, err := os.Stat(removed); !os.IsNotExist(err) {
		t.Errorf("the grab's files remain: %v", err)
	}
	if _, err := os.Stat(neighbour); err != nil {
		t.Errorf("a neighbour was removed: %v", err)
	}
}

func TestDirCleanupRefusesUnsafePaths(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		grabID string
		dir    func(root string) string
	}{
		"the root":     {"downloads", func(root string) string { return root }},
		"root slashed": {"downloads", func(root string) string { return root + "/" }},
		"above": {"g1", func(root string) string {
			return filepath.Join(filepath.Dir(root), "outside", "g1")
		}},
		"traversal":        {"g1", func(root string) string { return root + "/tv/../../outside/g1" }},
		"inner traversal":  {"g1", func(root string) string { return root + "/tv/x/../g1" }},
		"sibling prefix":   {"g1", func(root string) string { return root + "-other/tv/g1" }},
		"relative":         {"g1", func(string) string { return "tv/g1" }},
		"a category":       {"g1", func(root string) string { return root + "/tv" }},
		"another grab's":   {"g1", func(root string) string { return root + "/tv/g2" }},
		"the whole system": {"g1", func(string) string { return "/" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			kept := []string{
				h.files(filepath.Join(h.root, "tv", "g1")), h.files(filepath.Join(h.root, "tv", "g2")),
				h.files(filepath.Join(filepath.Dir(h.root), "outside", "g1")),
				h.files(filepath.Join(h.root+"-other", "tv", "g1")),
			}
			h.enqueue(cleanupOf(test.grabID, test.dir(h.root)))
			h.drain(h.executor())
			h.expectState(grab.IntentDirCleanup, store.IntentDead)
			for _, file := range kept {
				if _, err := os.Stat(file); err != nil {
					t.Errorf("%s was removed: %v", file, err)
				}
			}
		})
	}
}

func TestDirCleanupRetriesAFailedRemoval(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	blocker := h.files(filepath.Join(h.root, "tv"))
	h.enqueue(cleanupOf("g1", filepath.Join(blocker, "g1")))
	e := h.executor(func(c *outbox.Config) { c.MaxAttempts.DirCleanup = 2 })
	h.drain(e)
	h.expectState(grab.IntentDirCleanup, store.IntentPending)
	h.clock.Advance(time.Hour)
	h.drain(e)
	h.expectState(grab.IntentDirCleanup, store.IntentDead)
}
