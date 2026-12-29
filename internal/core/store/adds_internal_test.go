package store

import (
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func adding(owner grab.AddOwner, provider, infoHash string, second int) OutboxIntent {
	account := grab.PlacementKey{Provider: provider, AccountID: "main"}
	return OutboxIntent{
		Intent: grab.ReconcileAdd(
			owner,
			account,
			infoHash,
			"try-"+clockAt(second).Format(time.TimeOnly),
			clockAt(second),
		),
		CreatedAt:     clockAt(second),
		NextAttemptAt: clockAt(second + 60),
	}
}

func submitting(tb testing.TB, s *Store, id string) grab.State {
	tb.Helper()
	return commit(tb, s, created(tb, s, id, grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
}

func TestOnlyOneAddOfATorrentIsUnresolved(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	submitting(t, s, "g")
	submitting(t, s, "h")
	publish(t, s, published("i"))
	owner, other, item := grab.AddOwner{GrabID: "g"}, grab.AddOwner{GrabID: "h"}, grab.AddOwner{ItemID: "i"}
	begin := func(attempt OutboxIntent) (OutboxIntent, error) { return s.BeginAdd(t.Context(), attempt) }
	first, err := begin(adding(owner, "realdebrid", "HASH", 2))
	if err != nil || first.NextAttemptAt != clockAt(62) || first.Intent.InfoHash != "hash" ||
		first.Intent.PlacementAddedAt != clockAt(2) {
		t.Fatalf("began %+v, %v", first, err)
	}
	for name, attempt := range map[string]OutboxIntent{
		"the same grab": adding(owner, "realdebrid", "hash", 3),
		"another grab":  adding(other, "realdebrid", "Hash", 3),
		"an item":       adding(item, "realdebrid", "hash", 3),
	} {
		_, err = begin(attempt)
		wantConflict(t, err, "a second add for "+name)
	}
	for name, attempt := range map[string]OutboxIntent{
		"another provider": adding(owner, "torbox", "hash", 3),
		"another torrent":  adding(item, "realdebrid", "other", 3),
	} {
		if _, err = begin(attempt); err != nil {
			t.Errorf("an add of %s: %v", name, err)
		}
	}
	for _, want := range []bool{true, false} {
		if ended, endErr := s.EndAdd(t.Context(), first.ID); endErr != nil || ended != want {
			t.Errorf("EndAdd = %v, %v; want %v", ended, endErr, want)
		}
	}
	_, err = begin(adding(owner, "realdebrid", "hash", 4))
	if err != nil {
		t.Errorf("an add after the first ended: %v", err)
	}
}

func TestAnAddNeedsAnOwnerThatStillWantsIt(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	commit(t, s, submitting(t, s, "gone"), grab.DeleteRequested{At: clockAt(2)})
	created(t, s, "queued", grab.ProtocolTorrent, 0)
	for name, owner := range map[string]grab.AddOwner{
		"a deleted grab":  {GrabID: "gone"},
		"a queued grab":   {GrabID: "queued"},
		"no grab":         {GrabID: "missing"},
		"no library item": {ItemID: "missing"},
	} {
		_, err := s.BeginAdd(t.Context(), adding(owner, "realdebrid", "hash", 3))
		wantConflict(t, err, "an add for "+name)
	}
	if _, err := s.BeginAdd(t.Context(), libraryDelete(libraryKey("realdebrid", torrent))); err == nil {
		t.Error("an ordinary delete began an add")
	}
	if held := listed(t, s, OutboxFilter{Kinds: []grab.IntentKind{grab.IntentProviderDelete}}); len(held) != 0 {
		t.Errorf("refused adds left %q", summary(held))
	}
}

func TestARunningReconciliationIsNeitherEndedNorAttachedOver(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := submitting(t, s, "g")
	guard, err := s.BeginAdd(t.Context(), adding(grab.AddOwner{GrabID: "g"}, "realdebrid", st.LookupKey, 2))
	if err != nil {
		t.Fatal(err)
	}
	if leased := lease(t, s, 61, 9); len(leased) != 0 {
		t.Fatalf("reconciled %q while the add may still land", summary(leased))
	}
	if leased := lease(t, s, 62, 9); len(leased) != 1 {
		t.Fatalf("leased %q", summary(leased))
	}
	if ended, endErr := s.EndAdd(t.Context(), guard.ID); endErr != nil || ended {
		t.Errorf("a running reconciliation was ended: %v, %v", ended, endErr)
	}
	_, err = s.AttachPlacement(t.Context(), attachment(st, torrent, 63))
	wantConflict(t, err, "attaching during the reconciliation")
	if _, moved, ackErr := s.AckIntent(t.Context(), guard.ID, clockAt(64)); ackErr != nil || !moved {
		t.Fatal(ackErr)
	}
	attached(t, s, st, torrent, 65)
	if ended, endErr := s.EndAdd(t.Context(), guard.ID); endErr != nil || ended {
		t.Errorf("a finished reconciliation was removed: %v, %v", ended, endErr)
	}
	want := []string{guard.Intent.DedupeKey() + " done"}
	if held := summary(listed(t, s, OutboxFilter{GrabID: "g"})); !slices.Equal(held, want) {
		t.Errorf("the outbox holds %q, want %q", held, want)
	}
}
