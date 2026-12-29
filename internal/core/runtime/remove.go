package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
)

var (
	ErrNoLibraryItem = errors.New("the library has no such item")
	ErrItemInUse     = errors.New("a grab still needs the library item")
)

func (r *Runtime) RemoveLibraryItem(ctx context.Context, itemID, reason string) error {
	defer r.items.lock(itemID)()
	item, err := r.removable(ctx, itemID)
	if err == nil {
		err = r.removeItem(ctx, item, reason)
	}
	if err != nil {
		return fmt.Errorf("remove library item %s: %w", itemID, err)
	}
	return nil
}

func (r *Runtime) RemoveLibraryFile(ctx context.Context, itemID, fileID, reason string) error {
	defer r.items.lock(itemID)()
	item, err := r.removable(ctx, itemID)
	if err == nil {
		err = r.removeFile(ctx, item, fileID, reason)
	}
	if err != nil {
		return fmt.Errorf("remove file %s of library item %s: %w", fileID, itemID, err)
	}
	return nil
}

func (r *Runtime) removable(ctx context.Context, itemID string) (store.LibraryItemSnapshot, error) {
	item, found, err := r.store.GetLibraryItem(ctx, itemID)
	if err != nil {
		return store.LibraryItemSnapshot{}, err
	}
	if !found {
		return store.LibraryItemSnapshot{}, ErrNoLibraryItem
	}
	grabs, err := r.store.ListGrabs(ctx, store.GrabFilter{})
	if err != nil {
		return store.LibraryItemSnapshot{}, err
	}
	for _, snapshot := range grabs {
		st := snapshot.State
		if st.LookupKey == itemID && st.Phase != grab.PhaseFailed && st.Phase != grab.PhaseDeleting {
			return store.LibraryItemSnapshot{}, ErrItemInUse
		}
	}
	return item, nil
}

func (r *Runtime) removeItem(ctx context.Context, item store.LibraryItemSnapshot, reason string) error {
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	now := r.now()
	owed := make([]store.OutboxIntent, 0, len(item.Placements))
	for _, placement := range item.Placements {
		owed = append(owed, store.OutboxIntent{
			Intent: grab.DeleteLibraryPlacement(
				item.ID,
				fmt.Sprintf("remove:%d", now.UnixNano()),
				placement.Key,
				reason,
			),
			CreatedAt: now,
		})
	}
	if _, err := r.store.DeleteLibraryItem(bounded, item.ID, owed...); err != nil {
		return err
	}
	r.log.Info().Str("item_id", item.ID).Str("name", item.Name).Str("reason", reason).
		Msg("Removed a library item")
	r.executor.Wake()
	r.changes.announce(LibraryChange{Removed: []string{item.ID}})
	return nil
}

func (r *Runtime) removeFile(ctx context.Context, item store.LibraryItemSnapshot, fileID, reason string) error {
	live, held := 0, false
	for _, file := range item.Files {
		if !file.Deleted {
			live++
			held = held || file.ID == fileID
		}
	}
	if held && live == 1 {
		return r.removeItem(ctx, item, reason)
	}
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	if _, err := r.store.DeleteLibraryFile(bounded, store.DeleteLibraryFileParams{
		ItemID: item.ID, FileID: fileID, ExpectedUpdatedAt: item.UpdatedAt, UpdatedAt: latest(r.now(), item.UpdatedAt),
	}); err != nil {
		return err
	}
	r.log.Info().Str("item_id", item.ID).Str("file_id", fileID).Str("reason", reason).
		Msg("Removed a file of a library item")
	r.changes.announce(LibraryChange{Changed: []string{item.ID}})
	return nil
}
