package store

import (
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func deleteOf(torrentID string, second int) OutboxIntent {
	return OutboxIntent{
		Intent:    grab.DeleteOrphanPlacement("gone", libraryKey("realdebrid", torrentID), why),
		CreatedAt: clockAt(second),
	}
}

func TestAnAttemptedDeleteKeepsItsTorrentUntilItEnds(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := commit(t, s, created(t, s, "g", grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
	id := enqueue(t, s, deleteOf(torrent, 1)).ID
	lease(t, s, 1, 1)
	if _, moved, err := s.RetryIntent(t.Context(), id, clockAt(60), "timed out", clockAt(2)); err != nil || !moved {
		t.Fatal(moved, err)
	}
	_, attachErr := s.AttachPlacement(t.Context(), attachment(st, torrent, 3))
	wantConflict(t, attachErr, "attaching a torrent whose delete timed out")
	_, publishErr := s.PublishLibraryItem(t.Context(), published("i"))
	wantConflict(t, publishErr, "publishing a torrent whose delete timed out")

	lease(t, s, 60, 1)
	if _, moved, err := s.DeadLetterIntent(t.Context(), id, "gave up", clockAt(61)); err != nil || !moved {
		t.Fatal(moved, err)
	}
	attached(t, s, st, torrent, 62)
}

func TestADeferralGivesTheAttemptBack(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	id := enqueue(t, s, reacquire("f", 1)).ID
	for second := range 3 {
		if got := lease(t, s, 10+second, 1); len(got) != 1 || got[0].Attempts != 1 {
			t.Fatalf("leased %+v", got)
		}
		held, moved, err := s.DeferIntent(t.Context(), id, clockAt(10+second), "held back", clockAt(10+second))
		if err != nil || !moved || held.State != IntentPending || held.Attempts != 0 || held.LastError != "held back" {
			t.Fatal(held, moved, err)
		}
	}
	if got, _, err := s.GetIntent(t.Context(), id); err != nil || got.Attempts != 0 {
		t.Errorf("stored %+v, %v", got, err)
	}
	if _, moved, err := s.DeferIntent(t.Context(), id, clockAt(20), "again", clockAt(20)); err != nil || moved {
		t.Errorf("a pending intent was deferred: %v, %v", moved, err)
	}
}

func TestACheckpointIsKeptWhileTheIntentRuns(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	id := enqueue(t, s, reacquire("f", 1)).ID
	if _, saved, err := s.SetIntentCheckpoint(t.Context(), id, `{"a":1}`, clockAt(2)); err != nil || saved {
		t.Fatalf("a pending intent took a checkpoint: %v, %v", saved, err)
	}
	lease(t, s, 3, 1)
	if _, saved, err := s.SetIntentCheckpoint(t.Context(), id, `{"a":1}`, clockAt(3)); err != nil || !saved {
		t.Fatal(saved, err)
	}
	if _, _, err := s.SetIntentCheckpoint(t.Context(), id, "not json", clockAt(3)); err == nil {
		t.Error("stored something that is not JSON")
	}
	if _, _, err := s.SetIntentCheckpoint(t.Context(), id+1, `{}`, clockAt(3)); err == nil {
		t.Error("checkpointed an intent that does not exist")
	}
	if _, _, err := s.RetryIntent(t.Context(), id, clockAt(9), "later", clockAt(4)); err != nil {
		t.Fatal(err)
	}
	if got := lease(t, s, 9, 1); len(got) != 1 || got[0].CheckpointJSON != `{"a":1}` {
		t.Errorf("replayed %+v", got)
	}
}

func TestOneIntentRunsPerBucket(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	enqueue(t, s, deleteOf("T1", 1))
	enqueue(t, s, deleteOf("T2", 2))
	enqueue(t, s, reacquire("a", 3))
	enqueue(t, s, reacquire("b", 4))
	leasedKeys := func(second, limit int) []string {
		t.Helper()
		got, err := s.LeaseDuePerBucket(t.Context(), clockAt(second), limit)
		if err != nil {
			t.Fatal(err)
		}
		return summary(got)
	}
	due := func() bool {
		t.Helper()
		_, found, err := s.NextBucketDueAt(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if got := leasedKeys(9, 1); !slices.Equal(got, []string{"provider_delete:orphan:gone:realdebrid:main:T1 running"}) {
		t.Fatalf("leased %q", got)
	}
	if got := leasedKeys(9, 9); !slices.Equal(got, []string{"arr_reacquire:i:a:repair-1 running"}) {
		t.Fatalf("leased %q beside a running delete", got)
	}
	if got := leasedKeys(9, 9); len(got) != 0 || due() {
		t.Errorf("leased %q from busy buckets, due %v", got, due())
	}
	first := listed(t, s, OutboxFilter{})[0]
	if _, moved, err := s.AckIntent(t.Context(), first.ID, clockAt(10)); err != nil || !moved {
		t.Fatal(moved, err)
	}
	if !due() {
		t.Error("nothing is due in the freed bucket")
	}
	if got := leasedKeys(10, 9); len(got) != 1 {
		t.Errorf("leased %q after the delete finished", got)
	}
}
