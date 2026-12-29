package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

var ErrItemInUse = errors.New("a grab still needs the library item")

type DeleteLibraryItemParams struct {
	ItemID    string
	Reason    string
	At        time.Time
	GrabIDs   []string
	EveryGrab bool
}

type DeletedLibraryItem struct {
	Found bool
	Grabs []GrabSnapshot
}

func (s *Store) DeleteLibraryItem(ctx context.Context, params DeleteLibraryItemParams) (DeletedLibraryItem, error) {
	return writing(ctx, s, "delete library item "+params.ItemID, func(tx *sql.Tx) (DeletedLibraryItem, error) {
		if err := dated(params.At, "delete time"); err != nil {
			return DeletedLibraryItem{}, err
		}
		grabs, err := params.deleteGrabs(ctx, tx)
		if err != nil {
			return DeletedLibraryItem{}, err
		}
		item, found, err := findItem(ctx, tx, params.ItemID)
		if err != nil || !found {
			return DeletedLibraryItem{Grabs: grabs}, err
		}
		if err = notInUse(ctx, tx, item.ID); err != nil {
			return DeletedLibraryItem{}, err
		}
		err = dropItem(ctx, tx, item, "remove", params.Reason, params.At)
		return DeletedLibraryItem{Found: true, Grabs: grabs}, err
	})
}

func (p DeleteLibraryItemParams) deleteGrabs(ctx context.Context, tx *sql.Tx) ([]GrabSnapshot, error) {
	if !p.EveryGrab && len(p.GrabIDs) == 0 {
		return nil, nil
	}
	held, err := loadGrabs(ctx, tx, selectGrabs+"WHERE lookup_key = :key"+oldestGrabFirst, sql.Named("key", p.ItemID))
	if err != nil {
		return nil, err
	}
	var deleted []GrabSnapshot
	for _, snapshot := range held {
		st := snapshot.State
		if st.Phase == grab.PhaseDeleting || !p.EveryGrab && !slices.Contains(p.GrabIDs, st.ID) {
			continue
		}
		next, intents, transitionErr := grab.Transition(st, grab.DeleteRequested{At: p.At})
		if transitionErr != nil {
			return nil, transitionErr
		}
		if _, err = apply(ctx, tx, change{
			current: st, next: next, intents: intents, at: next.UpdatedAt, placements: refs(snapshot),
		}); err != nil {
			return nil, fmt.Errorf("grab %s: %w", st.ID, err)
		}
		deleted = append(deleted, snapshot)
	}
	return deleted, nil
}

func notInUse(ctx context.Context, tx *sql.Tx, itemID string) error {
	needed, err := count(ctx, tx,
		"SELECT count(*) FROM grabs WHERE lookup_key = :item AND phase NOT IN ('failed', 'deleting')",
		sql.Named("item", itemID))
	if err == nil && needed > 0 {
		err = ErrItemInUse
	}
	return err
}

func dropItem(ctx context.Context, tx *sql.Tx, item LibraryItemSnapshot, cause, reason string, at time.Time) error {
	occurrence := fmt.Sprintf("%s:%d", cause, nanos(at))
	for _, placement := range item.Placements {
		if _, err := insertIntent(ctx, tx, OutboxIntent{
			Intent:    grab.DeleteLibraryPlacement(item.ID, occurrence, placement.Key, reason),
			CreatedAt: at,
		}); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM library_items WHERE id = :id", sql.Named("id", item.ID))
	return err
}
