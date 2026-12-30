package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

type CompleteGrabParams struct {
	From grab.State
	Item PublishLibraryItemParams
	At   time.Time
}

type Completed struct {
	Grab GrabSnapshot
	Item LibraryItemSnapshot
}

func (s *Store) CompleteGrabAndPublish(ctx context.Context, params CompleteGrabParams) (Completed, error) {
	from, item := params.From, params.Item
	return writing(ctx, s, "complete grab "+from.ID, func(tx *sql.Tx) (Completed, error) {
		held, err := expectGrab(ctx, tx, from)
		if err != nil {
			return Completed{}, err
		}
		if err = item.publishes(held.State); err != nil {
			return Completed{}, err
		}
		current, found, err := item.replaces(ctx, tx)
		if err != nil {
			return Completed{}, err
		}
		next, intents, err := grab.Transition(held.State, grab.ActionCompleted{At: params.At})
		if err != nil {
			return Completed{}, err
		}
		published, err := publishItem(ctx, tx, current, found, item)
		if err != nil {
			return Completed{}, err
		}
		if _, err = clearUnreferenced(ctx, tx, item.ID); err != nil {
			return Completed{}, err
		}
		done, err := apply(ctx, tx, change{
			current: held.State, next: next, intents: intents, at: next.UpdatedAt, placements: refs(held),
		})
		return Completed{Grab: done.Grab, Item: published}, err
	})
}

func (p PublishLibraryItemParams) publishes(st grab.State) error {
	switch {
	case st.Phase != grab.PhaseActing:
		return &ConflictError{entityGrab, st.ID, "it is " + st.Phase.String() + ", not acting"}
	case p.ID != st.LookupKey || p.Protocol != st.Protocol:
		return errors.New("the item is not the one the grab downloaded")
	case p.NZBMetaID != st.NZBMetaID || st.Active.Named() && p.Active != st.Active.Key():
		return &ConflictError{entityGrab, st.ID, "it holds another placement or manifest than the item"}
	}
	return nil
}

func (p PublishLibraryItemParams) replaces(
	ctx context.Context, tx *sql.Tx,
) (LibraryItemSnapshot, bool, error) {
	current, found, err := findItem(ctx, tx, p.ID)
	switch {
	case err != nil:
		return LibraryItemSnapshot{}, false, err
	case found && p.ExpectedUpdatedAt.IsZero():
		return LibraryItemSnapshot{}, false, &ConflictError{entityItem, p.ID, "it was published in the meantime"}
	case found && current.MountPath == p.MountPath:
		return current, true, nil
	}
	return current, found, mountPathFree(ctx, tx, p.ID, p.MountPath)
}

func mountPathFree(ctx context.Context, tx *sql.Tx, itemID, mountPath string) error {
	others, err := count(ctx, tx, "SELECT count(*) FROM library_items WHERE mount_path = :path AND id != :id",
		sql.Named("path", mountPath), sql.Named("id", itemID))
	if err == nil && others > 0 {
		err = &ConflictError{entityItem, itemID, fmt.Sprintf("another item is mounted at %q", mountPath)}
	}
	return err
}

type SwitchLibraryItemParams struct {
	ItemID            string
	Placement         LibraryPlacement
	Retire            []grab.PlacementKey
	Reason            string
	ExpectedUpdatedAt time.Time
	UpdatedAt         time.Time
}

func (s *Store) SwitchLibraryItem(
	ctx context.Context, params SwitchLibraryItemParams,
) (LibraryItemSnapshot, error) {
	to := params.Placement.Key
	return s.edit(ctx, "switch", params.ItemID, params.ExpectedUpdatedAt, params.UpdatedAt,
		func(tx *sql.Tx, item LibraryItemSnapshot, now time.Time) error {
			if item.Protocol != grab.ProtocolTorrent {
				return &ConflictError{entityItem, item.ID, "only a torrent has a placement to switch"}
			}
			if err := errors.Join(
				notBeingDeleted(ctx, tx, entityItem, item.ID, to),
				notBeingReconciled(ctx, tx, entityItem, item.ID, to, item.ID),
			); err != nil {
				return err
			}
			if err := displace(ctx, tx, item, to, now); err != nil {
				return err
			}
			if err := upsertLibraryPlacement(ctx, tx, item.ID, params.Placement); err != nil {
				return err
			}
			if err := activateLibrary(ctx, tx, item.ID, to, false, now); err != nil {
				return err
			}
			for _, key := range params.Retire {
				if key.Bucket() == to.Bucket() && key != to {
					continue
				}
				if err := retirePlacement(ctx, tx, item, key, to, params.Reason, now); err != nil {
					return err
				}
			}
			return clearAndRecover(ctx, tx, item.ID, nil, now)
		})
}

func retirePlacement(
	ctx context.Context, tx *sql.Tx, item LibraryItemSnapshot, key, active grab.PlacementKey, reason string,
	now time.Time,
) error {
	if key == active || !item.holds(key) {
		return &ConflictError{
			entityItem, item.ID, fmt.Sprintf("%q at %q is not a spare placement", key.ProviderTorrentID, key.Bucket()),
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM library_placements WHERE item_id = :id AND provider = :provider
			AND account_id = :account AND provider_torrent_id = :torrent`,
		sql.Named("id", item.ID), sql.Named("provider", key.Provider), sql.Named("account", key.AccountID),
		sql.Named("torrent", key.ProviderTorrentID)); err != nil {
		return err
	}
	_, err := insertIntent(ctx, tx, OutboxIntent{
		Intent:    grab.DeleteLibraryPlacement(item.ID, fmt.Sprintf("switch:%d", nanos(now)), key, reason),
		CreatedAt: now,
	})
	return err
}

type BrokenLibraryFile struct {
	FileID string
	Reason string
}

type LibraryHealth struct {
	ItemID            string
	Bad               bool
	Broken            []BrokenLibraryFile
	Healthy           []string
	ExpectedUpdatedAt time.Time
	UpdatedAt         time.Time
	Owed              []OutboxIntent
}

func (s *Store) RecordLibraryHealth(ctx context.Context, seen LibraryHealth) (LibraryItemSnapshot, error) {
	return s.edit(ctx, "mark", seen.ItemID, seen.ExpectedUpdatedAt, seen.UpdatedAt,
		func(tx *sql.Tx, _ LibraryItemSnapshot, now time.Time) error {
			if _, err := tx.ExecContext(ctx,
				"UPDATE library_items SET bad = :bad, updated_at_ns = :now WHERE id = :id",
				sql.Named("bad", seen.Bad), sql.Named("now", nanos(now)), sql.Named("id", seen.ItemID)); err != nil {
				return err
			}
			if !seen.Bad || len(seen.Healthy) > 0 {
				recovered := seen.Healthy
				if !seen.Bad {
					recovered = nil
				}
				if err := clearAndRecover(ctx, tx, seen.ItemID, recovered, now); err != nil {
					return err
				}
			}
			if err := insertItemIntents(ctx, tx, seen.ItemID, seen.Owed); err != nil {
				return err
			}
			if seen.Bad {
				return markBrokenFiles(ctx, tx, seen.ItemID, seen.Broken, seen.Owed)
			}
			return nil
		})
}

func clearAndRecover(ctx context.Context, tx *sql.Tx, itemID string, fileIDs []string, now time.Time) error {
	if err := clearBrokenFiles(ctx, tx, itemID, fileIDs); err != nil {
		return err
	}
	return recoverReacquires(ctx, tx, itemID, fileIDs, now)
}

func clearBrokenFiles(ctx context.Context, tx *sql.Tx, itemID string, fileIDs []string) error {
	files, err := jsonList(fileIDs)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE library_files
		SET broken = 0, broken_reason = '', reacquire_requested_at_ns = 0
		WHERE item_id = :item
			AND (:files = '[]' OR file_id IN (SELECT value FROM json_each(:files)))`,
		sql.Named("item", itemID), sql.Named("files", files))
	return err
}

func markBrokenFiles(
	ctx context.Context, tx *sql.Tx, itemID string, broken []BrokenLibraryFile, owed []OutboxIntent,
) error {
	for _, file := range broken {
		if file.FileID == "" {
			return errors.New("a broken library file has no id")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE library_files
			SET broken = 1,
				broken_reason = CASE WHEN :reason != '' THEN :reason ELSE broken_reason END
			WHERE item_id = :item AND file_id = :file AND deleted = 0`,
			sql.Named("reason", file.Reason), sql.Named("item", itemID), sql.Named("file", file.FileID)); err != nil {
			return err
		}
	}
	for _, intent := range owed {
		if intent.Intent.Kind != grab.IntentArrReacquire || intent.Intent.FileID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE library_files
			SET broken = 1,
				broken_reason = CASE WHEN :reason != '' THEN :reason ELSE broken_reason END,
				reacquire_requested_at_ns = CASE
					WHEN reacquire_requested_at_ns = 0 THEN :req_at
					ELSE reacquire_requested_at_ns
				END
			WHERE item_id = :item AND file_id = :file AND deleted = 0`,
			sql.Named("reason", intent.Intent.Reason), sql.Named("req_at", nanos(intent.CreatedAt)),
			sql.Named("item", itemID), sql.Named("file", intent.Intent.FileID)); err != nil {
			return err
		}
	}
	return nil
}

func recoverReacquires(ctx context.Context, tx *sql.Tx, itemID string, fileIDs []string, now time.Time) error {
	files, err := jsonList(fileIDs)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE outbox_intents SET
			payload_json = json_set(payload_json, '$.recovered', json('true')),
			next_attempt_ns = CASE state WHEN 'pending' THEN min(next_attempt_ns, :now) ELSE next_attempt_ns END,
			updated_at_ns = :now
		WHERE kind = 'arr_reacquire' AND item_id = :item AND payload_json ->> '$.recovered' IS NULL
			AND (:files = '[]' OR payload_json ->> '$.file_id' IN (SELECT value FROM json_each(:files)))`,
		sql.Named("item", itemID), sql.Named("files", files), sql.Named("now", nanos(now)))
	return err
}

type PruneLibraryItemParams struct {
	ItemID             string
	ExpectedUpdatedAt  time.Time
	UnreferencedBefore time.Time
	Reason             string
	At                 time.Time
}

func (s *Store) PruneLibraryItem(ctx context.Context, params PruneLibraryItemParams) (bool, error) {
	return writing(ctx, s, "prune library item "+params.ItemID, func(tx *sql.Tx) (bool, error) {
		if err := errors.Join(
			dated(params.At, "prune time"), dated(params.UnreferencedBefore, "retention limit"),
		); err != nil {
			return false, err
		}
		item, found, err := findItem(ctx, tx, params.ItemID)
		if err != nil || !found || !item.UpdatedAt.Equal(params.ExpectedUpdatedAt) {
			return false, err
		}
		expired, err := count(ctx, tx, `SELECT count(*) FROM prune_ledger
			WHERE item_id = :item AND unreferenced_since_ns <= :before`,
			sql.Named("item", item.ID), sql.Named("before", nanos(params.UnreferencedBefore)))
		if err != nil || expired == 0 {
			return false, err
		}
		if err = notInUse(ctx, tx, item.ID); errors.Is(err, ErrItemInUse) {
			return false, nil
		}
		if err == nil {
			err = dropItem(ctx, tx, item, "prune", params.Reason, params.At)
		}
		return err == nil, err
	})
}
