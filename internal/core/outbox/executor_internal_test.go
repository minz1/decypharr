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
	now := time.Unix(1_800_000_000, 0).UTC()
	e, err := New(Config{Store: held, DownloadsRoot: root, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := held.EnqueueIntent(t.Context(), store.OutboxIntent{CreatedAt: now, Intent: grab.Intent{
		Kind: grab.IntentDirCleanup, GrabID: "g1", DownloadDir: filepath.Join(root, "tv", "g1"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = held.LeaseDueIntents(t.Context(), now, 1); err != nil {
		t.Fatal(err)
	}
	expect := func(want store.IntentState) {
		t.Helper()
		if drainErr := e.Drain(t.Context()); drainErr != nil {
			t.Fatal(drainErr)
		}
		got, _, readErr := held.GetIntent(t.Context(), kept.ID)
		if readErr != nil || got.State != want {
			t.Fatalf("intent is %s, %v; want %s", got.State, readErr, want)
		}
	}
	expect(store.IntentRunning)
	e.orphan(kept.ID)
	expect(store.IntentPending)
	now = now.Add(defaultBackoffBase)
	expect(store.IntentDone)
}
