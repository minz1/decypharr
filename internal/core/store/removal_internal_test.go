package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func removal(itemID string, grabIDs ...string) DeleteLibraryItemParams {
	return DeleteLibraryItemParams{ItemID: itemID, Reason: why, At: clockAt(9), GrabIDs: grabIDs}
}

func phases(tb testing.TB, s *Store) []string {
	tb.Helper()
	return column(tb, s.db, "SELECT id || ' ' || phase FROM grabs ORDER BY id")
}

func TestALiveGrabKeepsItsItem(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := created(t, s, "g", grab.ProtocolTorrent, 1)
	item := publish(t, s, published(st.LookupKey))
	drop := DeleteLibraryFileParams{
		ItemID: item.ID, FileID: item.ID + "-b", ExpectedUpdatedAt: item.UpdatedAt, UpdatedAt: clockAt(9),
	}
	if _, err := s.DeleteLibraryItem(t.Context(), removal(item.ID)); !errors.Is(err, ErrItemInUse) {
		t.Errorf("DeleteLibraryItem = %v, want ErrItemInUse", err)
	}
	if _, err := s.DeleteLibraryFile(t.Context(), drop); !errors.Is(err, ErrItemInUse) {
		t.Errorf("DeleteLibraryFile = %v, want ErrItemInUse", err)
	}
	if held := listed(t, s, OutboxFilter{}); len(held) != 0 {
		t.Errorf("refused deletes owe %q", summary(held))
	}
	commit(t, s, st, grab.DeleteRequested{At: clockAt(4)})
	if _, err := s.DeleteLibraryFile(t.Context(), drop); err != nil {
		t.Errorf("DeleteLibraryFile after the grab left = %v", err)
	}
	if deleted, err := s.DeleteLibraryItem(t.Context(), removal(item.ID)); err != nil || !deleted.Found {
		t.Errorf("DeleteLibraryItem after the grab left = %+v, %v", deleted, err)
	}
}

func TestAnItemGoesWithItsGrabsOrNotAtAll(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	first := created(t, s, "g", grab.ProtocolTorrent, 1)
	second := admitted(t, "h", grab.ProtocolTorrent, 2)
	second.LookupKey = first.LookupKey
	if _, err := s.CreateGrab(t.Context(), second, ""); err != nil {
		t.Fatal(err)
	}
	item := publish(t, s, published(first.LookupKey))

	if _, err := s.DeleteLibraryItem(t.Context(), removal(item.ID, "g")); !errors.Is(err, ErrItemInUse) {
		t.Fatalf("deleting the item with one of its two grabs = %v, want ErrItemInUse", err)
	}
	if got, want := phases(t, s), []string{"g queued", "h queued"}; !slices.Equal(got, want) {
		t.Fatalf("the refused delete left the grabs %q, want %q", got, want)
	}
	if held := listed(t, s, OutboxFilter{}); len(held) != 0 {
		t.Fatalf("the refused delete owes %q", summary(held))
	}

	params := removal(item.ID)
	params.EveryGrab = true
	deleted, err := s.DeleteLibraryItem(t.Context(), params)
	if err != nil || !deleted.Found || len(deleted.Grabs) != 2 {
		t.Fatalf("DeleteLibraryItem = %+v, %v", deleted, err)
	}
	if got, want := phases(t, s), []string{"g deleting", "h deleting"}; !slices.Equal(got, want) {
		t.Errorf("the grabs are %q, want %q", got, want)
	}
	if _, found, getErr := s.GetLibraryItem(t.Context(), item.ID); found || getErr != nil {
		t.Errorf("the item is still stored: %t, %v", found, getErr)
	}
	cleanups, deletes := 0, 0
	for _, owed := range listed(t, s, OutboxFilter{}) {
		if owed.Intent.Kind == grab.IntentDirCleanup {
			cleanups++
		}
		if owed.Intent.Kind == grab.IntentProviderDelete {
			deletes++
		}
	}
	if cleanups != 2 || deletes != len(item.Placements) {
		t.Errorf("the outbox holds %d cleanups and %d provider deletes", cleanups, deletes)
	}
}
