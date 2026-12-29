package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
)

var (
	ErrNoLibraryItem = errors.New("the library has no such item")
	ErrItemInUse     = store.ErrItemInUse
)

func (r *Runtime) RemoveLibraryItem(ctx context.Context, itemID, reason string) error {
	return r.remove(ctx, store.DeleteLibraryItemParams{ItemID: itemID, Reason: reason})
}

func (r *Runtime) RemoveItemWithGrabs(ctx context.Context, itemID, reason string) error {
	return r.remove(ctx, store.DeleteLibraryItemParams{ItemID: itemID, Reason: reason, EveryGrab: true})
}

func (r *Runtime) RemoveGrabWithItem(ctx context.Context, grabID, itemID, reason string) error {
	return r.remove(ctx, store.DeleteLibraryItemParams{ItemID: itemID, Reason: reason, GrabIDs: []string{grabID}})
}

func (r *Runtime) remove(ctx context.Context, params store.DeleteLibraryItemParams) error {
	defer r.items.lock(params.ItemID)()
	if err := r.removeItem(ctx, params); err != nil {
		return fmt.Errorf("remove library item %s: %w", params.ItemID, err)
	}
	return nil
}

func (r *Runtime) RemoveLibraryFile(ctx context.Context, itemID, fileID, reason string) error {
	defer r.items.lock(itemID)()
	item, found, err := r.store.GetLibraryItem(ctx, itemID)
	switch {
	case err != nil:
	case !found:
		err = ErrNoLibraryItem
	default:
		err = r.removeFile(ctx, item, fileID, reason)
	}
	if err != nil {
		return fmt.Errorf("remove file %s of library item %s: %w", fileID, itemID, err)
	}
	return nil
}

func (r *Runtime) removeItem(ctx context.Context, params store.DeleteLibraryItemParams) error {
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	params.At = r.now()
	deleted, err := r.store.DeleteLibraryItem(bounded, params)
	if err != nil {
		return err
	}
	for _, held := range deleted.Grabs {
		r.commander.Discard(ctx, held)
		r.woken(held.State.ID)
	}
	if !deleted.Found {
		if len(deleted.Grabs) > 0 {
			return nil
		}
		return ErrNoLibraryItem
	}
	r.log.Info().Str("item_id", params.ItemID).Int("grabs", len(deleted.Grabs)).Str("reason", params.Reason).
		Msg("Removed a library item")
	r.executor.Wake()
	r.changes.announce(LibraryChange{Removed: []string{params.ItemID}})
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
		return r.removeItem(ctx, store.DeleteLibraryItemParams{ItemID: item.ID, Reason: reason})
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
