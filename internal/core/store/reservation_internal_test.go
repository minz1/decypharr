package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func libraryDelete(key grab.PlacementKey) OutboxIntent {
	return OutboxIntent{Intent: grab.DeleteLibraryPlacement("old", "scan-1", key, why), CreatedAt: clockAt(1)}
}

func references(tb testing.TB, s *Store, key grab.PlacementKey) int {
	tb.Helper()
	count, err := s.PlacementReferenceCount(tb.Context(), key.Provider, key.AccountID, key.ProviderTorrentID)
	if err != nil {
		tb.Fatal(err)
	}
	return count
}

func TestATorrentBeingDeletedCannotBeClaimed(t *testing.T) {
	t.Parallel()
	key := libraryKey("realdebrid", torrent)
	ref, err := grab.NewPlacementRef(key.Provider, key.AccountID, key.ProviderTorrentID, 77)
	if err != nil {
		t.Fatal(err)
	}
	for name, owed := range map[string]OutboxIntent{
		"library delete": libraryDelete(key),
		"orphan delete":  {Intent: grab.DeleteOrphanPlacement("gone", key, why), CreatedAt: clockAt(1)},
		"grab delete": {
			Intent: grab.Intent{Kind: grab.IntentProviderDelete, GrabID: "gone", Placement: ref}, CreatedAt: clockAt(1),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			st := commit(t, s, created(t, s, "g", grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
			id := enqueue(t, s, owed).ID
			lease(t, s, 1, 1)
			_, attachErr := s.AttachPlacement(t.Context(), attachment(st, torrent, 2))
			wantConflict(t, attachErr, "attaching a torrent that is being deleted")
			_, publishErr := s.PublishLibraryItem(t.Context(), published("i"))
			wantConflict(t, publishErr, "publishing a torrent that is being deleted")
			if held := stored(t, s, "g"); held.State != st || len(held.Placements) != 0 || references(t, s, key) != 0 {
				t.Errorf("refused claims left %+v", held)
			}
			if _, found, getErr := s.GetLibraryItem(t.Context(), "i"); getErr != nil || found {
				t.Errorf("a refused publish left an item, %v", getErr)
			}
			if _, moved, ackErr := s.AckIntent(t.Context(), id, clockAt(3)); ackErr != nil || !moved {
				t.Fatal(ackErr)
			}
			attached(t, s, st, torrent, 4)
			publish(t, s, published("i"))
			if got := references(t, s, key); got != 2 {
				t.Errorf("%d references after the delete, want 2", got)
			}
		})
	}
}

func TestOnlyADeleteOfTheSameTorrentBlocks(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		key   grab.PlacementKey
		lease bool
	}{
		"another torrent":  {libraryKey("realdebrid", "DEF"), true},
		"another provider": {libraryKey("torbox", torrent), true},
		"another account": {
			grab.PlacementKey{Provider: "realdebrid", AccountID: "spare", ProviderTorrentID: torrent}, true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			enqueue(t, s, libraryDelete(tc.key))
			if tc.lease {
				lease(t, s, 1, 1)
			}
			placed(t, s, "g")
			publish(t, s, published("i"))
			if got := references(t, s, libraryKey("realdebrid", torrent)); got != 2 {
				t.Errorf("%d references, want 2", got)
			}
		})
	}
}

func TestClaimsAndDeletesRaceSafely(t *testing.T) {
	t.Parallel()
	s := openFile(t, filepath.Join(t.TempDir(), "decypharr.db"))
	const rounds, claimers = 10, 3
	for round := range rounds {
		torrentID := fmt.Sprintf("T%d", round)
		key := libraryKey("realdebrid", torrentID)
		enqueue(t, s, libraryDelete(key))
		var claims []func() error
		for i := range claimers {
			st := commit(t, s, created(t, s, fmt.Sprintf("g%d-%d", round, i), grab.ProtocolTorrent, 0),
				grab.SubmitStarted{At: clockAt(1)})
			claims = append(claims, func() error {
				_, err := s.AttachPlacement(t.Context(), attachment(st, torrentID, 2))
				return err
			})
		}
		item := published(fmt.Sprintf("i%d", round))
		item.Active, item.Placements = key, []LibraryPlacement{{Key: key}}
		claims = append(claims, func() error {
			_, err := s.PublishLibraryItem(t.Context(), item)
			return err
		})
		var wg sync.WaitGroup
		for _, claim := range claims {
			wg.Go(func() {
				if err := claim(); err != nil {
					wantConflict(t, err, "a claim during the delete")
				}
			})
		}
		wg.Go(func() {
			if err := deleteUnlessUsed(t, s, key); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
	}
}

func deleteUnlessUsed(tb testing.TB, s *Store, key grab.PlacementKey) error {
	tb.Helper()
	leased, err := s.LeaseDueIntents(tb.Context(), clockAt(3), 1)
	if err != nil || len(leased) != 1 || leased[0].Intent.Target() != key {
		return fmt.Errorf("leased %q, %w", summary(leased), err)
	}
	count := func() (int, error) {
		return s.PlacementReferenceCount(tb.Context(), key.Provider, key.AccountID, key.ProviderTorrentID)
	}
	used, err := count()
	if err != nil {
		return err
	}
	if used == 0 {
		for range 5 {
			if used, err = count(); err != nil || used != 0 {
				return fmt.Errorf("%d claims arrived during the delete, %w", used, err)
			}
		}
	}
	if _, moved, ackErr := s.AckIntent(tb.Context(), leased[0].ID, clockAt(4)); ackErr != nil || !moved {
		return errors.Join(ackErr, errors.New("the delete did not finish"))
	}
	return nil
}

func TestAnAttachAfterTheGrabIsGoneLeavesNoTorrent(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := commit(t, s, created(t, s, "g", grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)},
		grab.DeleteRequested{At: clockAt(2)})
	if deleted, err := s.DeleteGrab(t.Context(), "g"); err != nil || !deleted {
		t.Fatalf("DeleteGrab = %v, %v", deleted, err)
	}
	for range 2 {
		_, err := s.AttachPlacement(t.Context(), attachment(st, torrent, 3))
		wantMissing(t, err, "an attach to a deleted grab")
	}
	want := []string{"dir_cleanup:g pending", "provider_delete:orphan:g:realdebrid:main:ABC pending"}
	owed := listed(t, s, OutboxFilter{})
	if got := summary(owed); !slices.Equal(got, want) {
		t.Fatalf("the outbox holds %q, want %q", got, want)
	}
	if owed[1].Intent.Target() != libraryKey("realdebrid", torrent) || owed[1].CreatedAt != clockAt(3) ||
		owed[1].Intent.Reason != "the grab was deleted before the provider returned" {
		t.Errorf("the orphan delete is %+v", owed[1])
	}
	unnamed := attachment(st, "0", 3)
	_, err := s.AttachPlacement(t.Context(), unnamed)
	if _, missing := errors.AsType[*NotFoundError](err); err == nil || missing {
		t.Errorf("an unnamed torrent of a deleted grab = %v, want the intent refused", err)
	}
}

func TestAnOwedDeleteBlocksUnlessItIsProvisional(t *testing.T) {
	t.Parallel()
	key := libraryKey("realdebrid", torrent)
	for name, provisional := range map[string]bool{"retirement": false, "switch guard": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			owed := libraryDelete(key)
			owed.Intent.Provisional = provisional
			enqueue(t, s, owed)
			st := commit(t, s, created(t, s, "g", grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
			_, attachErr := s.AttachPlacement(t.Context(), attachment(st, torrent, 2))
			_, publishErr := s.PublishLibraryItem(t.Context(), published("i"))
			if provisional {
				if err := errors.Join(attachErr, publishErr); err != nil {
					t.Error(err)
				}
				lease(t, s, 1, 1)
				_, publishErr = s.PublishLibraryItem(t.Context(), published("j"))
				wantConflict(t, publishErr, "publishing while the switch guard runs")
				return
			}
			wantConflict(t, attachErr, "attaching a torrent whose delete is owed")
			wantConflict(t, publishErr, "publishing a torrent whose delete is owed")
			if left := references(t, s, key); left != 0 {
				t.Errorf("%d references were kept", left)
			}
		})
	}
}
