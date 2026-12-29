package outbox

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func TestDrainRunsAgainWhatItCouldNotSettle(t *testing.T) {
	t.Parallel()
	held, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	root := t.TempDir()
	e, err := New(Config{Store: held, DownloadsRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	kept, err := held.EnqueueIntent(t.Context(), store.OutboxIntent{CreatedAt: now, Intent: grab.Intent{
		Kind: grab.IntentDirCleanup, GrabID: "g1", DownloadDir: filepath.Join(root, "tv", "g1"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = held.LeaseDueIntents(t.Context(), now, 1); err != nil {
		t.Fatal(err)
	}
	for orphaned, want := range []store.IntentState{store.IntentRunning, store.IntentDone} {
		e.orphaned.Store(orphaned == 1)
		if err = e.Drain(t.Context()); err != nil {
			t.Fatal(err)
		}
		got, _, readErr := held.GetIntent(t.Context(), kept.ID)
		if readErr != nil || got.State != want {
			t.Fatalf("orphaned=%d: intent is %s, %v; want %s", orphaned, got.State, readErr, want)
		}
	}
}
