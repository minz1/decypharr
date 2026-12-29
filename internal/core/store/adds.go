package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func (s *Store) BeginAdd(ctx context.Context, attempt OutboxIntent) (OutboxIntent, error) {
	intent := attempt.Intent
	key := intent.DedupeKey()
	return writing(ctx, s, "begin "+key, func(tx *sql.Tx) (OutboxIntent, error) {
		if intent.InfoHash == "" {
			return OutboxIntent{}, errors.New("the intent guards no add")
		}
		if err := mayAdd(ctx, tx, intent); err != nil {
			return OutboxIntent{}, err
		}
		unresolved, err := count(ctx, tx, `SELECT count(*) FROM outbox_intents
			WHERE kind = 'provider_delete' AND state IN ('pending', 'running') AND target_bucket = :bucket
				AND payload_json ->> '$.info_hash' = :hash`,
			sql.Named("bucket", intent.TargetBucket()), sql.Named("hash", intent.InfoHash))
		if err != nil {
			return OutboxIntent{}, err
		}
		if unresolved > 0 {
			return OutboxIntent{}, &ConflictError{entityIntent, key, "an earlier add of this torrent is unresolved"}
		}
		if _, repeated, findErr := findIntent(ctx, tx, key); findErr != nil || repeated {
			return OutboxIntent{}, firstError(findErr, &ConflictError{entityIntent, key, "this add began before"})
		}
		return insertIntent(ctx, tx, attempt)
	})
}

func mayAdd(ctx context.Context, tx *sql.Tx, intent grab.Intent) error {
	entity, id := entityGrab, intent.GrabID
	query := "SELECT count(*) FROM grabs WHERE id = :id AND phase = 'submitting'"
	if intent.ItemID != "" {
		entity, id = entityItem, intent.ItemID
		query = "SELECT count(*) FROM library_items WHERE id = :id"
	}
	owners, err := count(ctx, tx, query, sql.Named("id", id))
	if err == nil && owners == 0 {
		err = &ConflictError{entity, id, "it no longer wants a torrent added"}
	}
	return err
}

func (s *Store) EndAdd(ctx context.Context, id int64) (bool, error) {
	return writing(ctx, s, fmt.Sprintf("end add %d", id), func(tx *sql.Tx) (bool, error) {
		ended, err := tx.ExecContext(ctx, `DELETE FROM outbox_intents WHERE id = :id AND state = 'pending'
			AND attempts = 0 AND payload_json ->> '$.info_hash' != ''`, sql.Named("id", id))
		if err != nil {
			return false, err
		}
		n, err := ended.RowsAffected()
		return n > 0, err
	})
}
