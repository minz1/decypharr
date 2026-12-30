package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome/persisted"
	"github.com/sirrobot01/decypharr/internal/state"
)

type IntentState string

const (
	IntentPending   IntentState = "pending"
	IntentRunning   IntentState = "running"
	IntentDone      IntentState = "done"
	IntentCancelled IntentState = "cancelled"
	IntentDead      IntentState = "dead"
)

func IntentSuccessors(s IntentState) []IntentState {
	switch s {
	case IntentPending:
		return []IntentState{IntentRunning, IntentCancelled}
	case IntentRunning:
		return []IntentState{IntentPending, IntentDone, IntentCancelled, IntentDead}
	case IntentDone, IntentCancelled, IntentDead:
	}
	return nil
}

type OutboxIntent struct {
	ID             int64
	Intent         grab.Intent
	State          IntentState
	Attempts       int
	NextAttemptAt  time.Time
	LastError      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	CheckpointJSON string
}

type OutboxFilter struct {
	States []IntentState
	Kinds  []grab.IntentKind
	GrabID string
	ItemID string
	Limit  int
	Offset int
}

type PruneIntentsParams struct {
	DoneBefore time.Time
	DeadBefore time.Time
}

const (
	reasonSuperseded = "the grab moved on from this failure"
	idleBucket       = `NOT EXISTS (SELECT 1 FROM outbox_intents AS busy
		WHERE busy.state = 'running' AND busy.target_bucket = due.target_bucket)`
	intentColumns = `id, dedupe_key, payload_json, state, attempts, next_attempt_ns, last_error,
		created_at_ns, updated_at_ns, checkpoint_json`
	selectIntents = `SELECT ` + intentColumns + ` FROM outbox_intents `
)

func (s *Store) EnqueueIntent(ctx context.Context, intent OutboxIntent) (OutboxIntent, error) {
	key := intent.Intent.DedupeKey()
	return writing(ctx, s, "enqueue "+key, func(tx *sql.Tx) (OutboxIntent, error) {
		if intent.ID != 0 || intent.Attempts != 0 || cmp.Or(intent.State, IntentPending) != IntentPending {
			return OutboxIntent{}, errors.New("the intent was enqueued before")
		}
		if existing, found, err := findIntent(ctx, tx, key); err != nil || found {
			return existing, err
		}
		if gone, err := superseded(ctx, tx, intent.Intent); err != nil || gone {
			return OutboxIntent{}, firstError(err, &ConflictError{entityIntent, key, reasonSuperseded})
		}
		return insertIntent(ctx, tx, intent)
	})
}

func (s *Store) LeaseDueIntents(ctx context.Context, now time.Time, limit int) ([]OutboxIntent, error) {
	return s.lease(ctx, now, limit, `SELECT id FROM outbox_intents WHERE state = 'pending' AND next_attempt_ns <= :now
		ORDER BY created_at_ns, id LIMIT :limit`)
}

func (s *Store) LeaseDuePerBucket(ctx context.Context, now time.Time, limit int) ([]OutboxIntent, error) {
	return s.lease(ctx, now, limit, `SELECT id FROM (
		SELECT id, created_at_ns,
			row_number() OVER (PARTITION BY target_bucket ORDER BY created_at_ns, id) AS place
		FROM outbox_intents AS due
		WHERE state = 'pending' AND next_attempt_ns <= :now AND `+idleBucket+`)
		WHERE place = 1 ORDER BY created_at_ns, id LIMIT :limit`)
}

func (s *Store) lease(ctx context.Context, now time.Time, limit int, chosen string) ([]OutboxIntent, error) {
	return writing(ctx, s, "lease due intents", func(tx *sql.Tx) ([]OutboxIntent, error) {
		if err := dated(now, "time"); err != nil {
			return nil, err
		}
		if limit <= 0 {
			return nil, fmt.Errorf("the limit %d leases nothing", limit)
		}
		leased, err := collect(ctx, tx, scanIntent, `UPDATE outbox_intents
			SET state = 'running', attempts = attempts + 1, updated_at_ns = :now
			WHERE id IN (`+chosen+`)
			RETURNING `+intentColumns, sql.Named("now", nanos(now)), sql.Named("limit", limit))
		slices.SortFunc(leased, func(a, b OutboxIntent) int {
			return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
		})
		return leased, err
	})
}

func (s *Store) NextIntentDueAt(ctx context.Context) (time.Time, bool, error) {
	return s.earliest(ctx, "SELECT min(next_attempt_ns) FROM outbox_intents WHERE state = 'pending'")
}

func (s *Store) NextBucketDueAt(ctx context.Context) (time.Time, bool, error) {
	return s.earliest(ctx,
		"SELECT min(next_attempt_ns) FROM outbox_intents AS due WHERE state = 'pending' AND "+idleBucket)
}

func (s *Store) earliest(ctx context.Context, query string) (time.Time, bool, error) {
	due, err := reading(ctx, s, "read the next intent time", func(tx *sql.Tx) (sql.NullInt64, error) {
		var next sql.NullInt64
		err := tx.QueryRowContext(ctx, query).Scan(&next)
		return next, err
	})
	return instant(due.Int64), due.Valid, err
}

func (s *Store) SetIntentCheckpoint(
	ctx context.Context, id int64, checkpointJSON string, now time.Time,
) (OutboxIntent, bool, error) {
	type result struct {
		intent OutboxIntent
		saved  bool
	}
	name := strconv.FormatInt(id, 10)
	out, err := writing(ctx, s, "checkpoint intent "+name, func(tx *sql.Tx) (result, error) {
		if err := dated(now, "time"); err != nil {
			return result{}, err
		}
		if !json.Valid([]byte(checkpointJSON)) {
			return result{}, errors.New("the checkpoint is not JSON")
		}
		held, err := mustFindIntent(ctx, tx, id)
		if err != nil || held.State != IntentRunning {
			return result{held, false}, err
		}
		held.CheckpointJSON, held.UpdatedAt = checkpointJSON, instant(nanos(now))
		_, err = tx.ExecContext(ctx, `UPDATE outbox_intents SET checkpoint_json = :checkpoint,
			updated_at_ns = :updated_at WHERE id = :id`,
			sql.Named("checkpoint", checkpointJSON), sql.Named("updated_at", nanos(held.UpdatedAt)),
			sql.Named("id", id))
		return result{held, true}, err
	})
	return out.intent, out.saved, err
}

func mustFindIntent(ctx context.Context, tx *sql.Tx, id int64) (OutboxIntent, error) {
	held, found, err := first(collect(ctx, tx, scanIntent, selectIntents+"WHERE id = :id", sql.Named("id", id)))
	if err == nil && !found {
		err = &NotFoundError{entityIntent, strconv.FormatInt(id, 10)}
	}
	return held, err
}

func (s *Store) RecoverRunningIntents(ctx context.Context, now time.Time) ([]OutboxIntent, error) {
	return writing(ctx, s, "recover running intents", func(tx *sql.Tx) ([]OutboxIntent, error) {
		if err := dated(now, "time"); err != nil {
			return nil, err
		}
		running, err := collect(ctx, tx, scanIntent, selectIntents+"WHERE state = 'running' ORDER BY created_at_ns, id")
		if err != nil {
			return nil, err
		}
		for i := range running {
			if running[i], err = requeue(ctx, tx, running[i], now, running[i].LastError, now); err != nil {
				return nil, err
			}
		}
		return running, nil
	})
}

func (s *Store) AckIntent(ctx context.Context, id int64, now time.Time) (OutboxIntent, bool, error) {
	return s.moveIntent(ctx, id, IntentDone, now, func(_ *sql.Tx, held OutboxIntent) (OutboxIntent, error) {
		return held, nil
	})
}

func (s *Store) RetryIntent(
	ctx context.Context, id int64, nextAttempt time.Time, lastErr string, now time.Time,
) (OutboxIntent, bool, error) {
	return s.moveIntent(ctx, id, IntentPending, now, func(tx *sql.Tx, held OutboxIntent) (OutboxIntent, error) {
		if err := dated(nextAttempt, "next attempt time"); err != nil {
			return OutboxIntent{}, err
		}
		return requeue(ctx, tx, held, nextAttempt, lastErr, now)
	})
}

func (s *Store) DeferIntent(
	ctx context.Context, id int64, nextAttempt time.Time, reason string, now time.Time,
) (OutboxIntent, bool, error) {
	return s.moveIntent(ctx, id, IntentPending, now, func(tx *sql.Tx, held OutboxIntent) (OutboxIntent, error) {
		if err := dated(nextAttempt, "next attempt time"); err != nil {
			return OutboxIntent{}, err
		}
		held.Attempts = max(0, held.Attempts-1)
		return requeue(ctx, tx, held, nextAttempt, reason, now)
	})
}

func (s *Store) DeadLetterIntent(
	ctx context.Context, id int64, lastErr string, now time.Time,
) (OutboxIntent, bool, error) {
	return s.moveIntent(ctx, id, IntentDead, now, func(_ *sql.Tx, held OutboxIntent) (OutboxIntent, error) {
		held.LastError = lastErr
		return held, nil
	})
}

func (s *Store) CancelIntent(
	ctx context.Context, id int64, reason string, now time.Time,
) (OutboxIntent, bool, error) {
	return s.moveIntent(ctx, id, IntentCancelled, now, func(_ *sql.Tx, held OutboxIntent) (OutboxIntent, error) {
		held.LastError = reason
		return held, nil
	})
}

func (s *Store) GetIntent(ctx context.Context, id int64) (OutboxIntent, bool, error) {
	found, err := reading(ctx, s, "read intent "+strconv.FormatInt(id, 10), func(tx *sql.Tx) ([]OutboxIntent, error) {
		return collect(ctx, tx, scanIntent, selectIntents+"WHERE id = :id", sql.Named("id", id))
	})
	return first(found, err)
}

const outboxWhere = `WHERE (:states = '[]' OR state IN (SELECT value FROM json_each(:states)))
	AND (:kinds = '[]' OR kind IN (SELECT value FROM json_each(:kinds)))
	AND (:grab = '' OR grab_id = :grab) AND (:item = '' OR item_id = :item)`

func encodeOutboxFilter(filter OutboxFilter) (string, string, error) {
	states, err := jsonList(filter.States)
	if err != nil {
		return "", "", err
	}
	kinds, err := jsonList(filter.Kinds)
	if err != nil {
		return "", "", err
	}
	return states, kinds, nil
}

func listIntentsTx(
	ctx context.Context, tx *sql.Tx, filter OutboxFilter, states, kinds string,
) ([]OutboxIntent, error) {
	if filter.Limit < 0 {
		return nil, fmt.Errorf("the limit %d is negative", filter.Limit)
	}
	if filter.Offset < 0 {
		return nil, fmt.Errorf("the offset %d is negative", filter.Offset)
	}
	limit := filter.Limit
	if limit == 0 {
		limit = -1
	}
	return collect(ctx, tx, scanIntent, selectIntents+outboxWhere+`
		ORDER BY created_at_ns, id
		LIMIT :limit OFFSET :offset`,
		sql.Named("states", states), sql.Named("kinds", kinds),
		sql.Named("grab", filter.GrabID), sql.Named("item", filter.ItemID),
		sql.Named("limit", limit), sql.Named("offset", filter.Offset))
}

func countIntentsTx(ctx context.Context, tx *sql.Tx, filter OutboxFilter, states, kinds string) (int, error) {
	return count(ctx, tx, `SELECT count(*) FROM outbox_intents `+outboxWhere,
		sql.Named("states", states), sql.Named("kinds", kinds),
		sql.Named("grab", filter.GrabID), sql.Named("item", filter.ItemID))
}

func (s *Store) ListIntents(ctx context.Context, filter OutboxFilter) ([]OutboxIntent, error) {
	return reading(ctx, s, "list intents", func(tx *sql.Tx) ([]OutboxIntent, error) {
		states, kinds, err := encodeOutboxFilter(filter)
		if err != nil {
			return nil, err
		}
		return listIntentsTx(ctx, tx, filter, states, kinds)
	})
}

func (s *Store) CountIntents(ctx context.Context, filter OutboxFilter) (int, error) {
	return reading(ctx, s, "count intents", func(tx *sql.Tx) (int, error) {
		states, kinds, err := encodeOutboxFilter(filter)
		if err != nil {
			return 0, err
		}
		return countIntentsTx(ctx, tx, filter, states, kinds)
	})
}

func (s *Store) ListIntentsPage(ctx context.Context, filter OutboxFilter) ([]OutboxIntent, int, error) {
	type page struct {
		intents []OutboxIntent
		total   int
	}
	res, err := reading(ctx, s, "list intents page", func(tx *sql.Tx) (page, error) {
		states, kinds, err := encodeOutboxFilter(filter)
		if err != nil {
			return page{}, err
		}
		intents, err := listIntentsTx(ctx, tx, filter, states, kinds)
		if err != nil {
			return page{}, err
		}
		total, err := countIntentsTx(ctx, tx, filter, states, kinds)
		if err != nil {
			return page{}, err
		}
		return page{intents: intents, total: total}, nil
	})
	return res.intents, res.total, err
}

func (s *Store) PruneTerminalIntents(ctx context.Context, params PruneIntentsParams) (int64, error) {
	return writing(ctx, s, "prune terminal intents", func(tx *sql.Tx) (int64, error) {
		if err := errors.Join(
			datedIfSet(params.DoneBefore, "done cutoff"),
			datedIfSet(params.DeadBefore, "dead cutoff"),
		); err != nil {
			return 0, err
		}
		if params.DoneBefore.IsZero() && params.DeadBefore.IsZero() {
			return 0, nil
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM outbox_intents
			WHERE (
				(:done_before > 0 AND state IN ('done', 'cancelled') AND updated_at_ns <= :done_before)
				OR (:dead_before > 0 AND state = 'dead' AND updated_at_ns <= :dead_before)
			)
			AND NOT (
				kind = 'arr_fail' AND EXISTS (
					SELECT 1 FROM grabs AS g
					WHERE g.id = outbox_intents.grab_id
						AND g.phase = 'failed'
						AND outbox_intents.dedupe_key = 'arr_fail:' || g.id || ':' || g.failure_seq
				)
			)`,
			sql.Named("done_before", nanos(params.DoneBefore)),
			sql.Named("dead_before", nanos(params.DeadBefore)))
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	})
}

func (s *Store) ArrFailStillCurrent(ctx context.Context, intentID int64) (bool, error) {
	name := strconv.FormatInt(intentID, 10)
	return reading(ctx, s, "check intent "+name, func(tx *sql.Tx) (bool, error) {
		held, found, err := first(
			collect(ctx, tx, scanIntent, selectIntents+"WHERE id = :id", sql.Named("id", intentID)),
		)
		switch {
		case err != nil:
			return false, err
		case !found:
			return false, &NotFoundError{entityIntent, name}
		case held.Intent.Kind != grab.IntentArrFail:
			return false, fmt.Errorf("a %s intent tells no arr about a failure", held.Intent.Kind)
		case held.State != IntentRunning:
			return false, nil
		}
		gone, err := superseded(ctx, tx, held.Intent)
		return err == nil && !gone, err
	})
}

func (s *Store) moveIntent(
	ctx context.Context, id int64, to IntentState, now time.Time,
	edit func(*sql.Tx, OutboxIntent) (OutboxIntent, error),
) (OutboxIntent, bool, error) {
	type result struct {
		intent OutboxIntent
		moved  bool
	}
	name := strconv.FormatInt(id, 10)
	out, err := writing(ctx, s, "move intent "+name+" to "+string(to), func(tx *sql.Tx) (result, error) {
		if err := dated(now, "time"); err != nil {
			return result{}, err
		}
		held, found, err := first(collect(ctx, tx, scanIntent, selectIntents+"WHERE id = :id", sql.Named("id", id)))
		if err != nil {
			return result{}, err
		}
		if !found {
			return result{}, &NotFoundError{entityIntent, name}
		}
		if !state.Legal(IntentSuccessors, held.State, to) {
			return result{held, false}, nil
		}
		held.State = to
		if held, err = edit(tx, held); err != nil {
			return result{}, err
		}
		held.UpdatedAt = instant(nanos(now))
		return result{held, true}, saveIntent(ctx, tx, held)
	})
	return out.intent, out.moved, err
}

func requeue(
	ctx context.Context, tx *sql.Tx, held OutboxIntent, nextAttempt time.Time, lastErr string, now time.Time,
) (OutboxIntent, error) {
	gone, err := superseded(ctx, tx, held.Intent)
	if err != nil {
		return OutboxIntent{}, err
	}
	held.State, held.NextAttemptAt, held.LastError = IntentPending, instant(nanos(nextAttempt)), lastErr
	if gone {
		held.State, held.LastError = IntentCancelled, reasonSuperseded
	}
	held.UpdatedAt = instant(nanos(now))
	return held, saveIntent(ctx, tx, held)
}

func superseded(ctx context.Context, tx *sql.Tx, intent grab.Intent) (bool, error) {
	if intent.Kind != grab.IntentArrFail {
		return false, nil
	}
	owed, err := count(ctx, tx, `SELECT count(*) FROM grabs AS failed
		WHERE id = :id AND phase = 'failed' AND failure_seq = :seq AND owning_arr = :arr AND lookup_key = :download
			AND NOT EXISTS (SELECT 1 FROM grabs AS other WHERE other.id != failed.id
				AND other.owning_arr = failed.owning_arr AND other.lookup_key = failed.lookup_key
				AND other.phase NOT IN ('failed', 'deleting'))`,
		sql.Named("id", intent.GrabID), sql.Named("seq", intent.FailureSeq),
		sql.Named("arr", intent.Arr), sql.Named("download", intent.DownloadID))
	return owed == 0, err
}

type failures struct {
	grabID     string
	except     string
	arr        string
	downloadID string
}

func failNotRunning(ctx context.Context, tx *sql.Tx, grabID, arr, downloadID string) error {
	running, err := count(ctx, tx, `SELECT count(*) FROM outbox_intents
		WHERE kind = 'arr_fail' AND state = 'running'
			AND payload_json ->> '$.arr' = :arr AND payload_json ->> '$.download_id' = :download`,
		sql.Named("arr", arr), sql.Named("download", downloadID))
	if err != nil {
		return err
	}
	if running > 0 {
		return &ConflictError{entityGrab, grabID, "an arr failure for this download is already in flight"}
	}
	return nil
}

func cancelFailures(ctx context.Context, tx *sql.Tx, now time.Time, which failures) error {
	_, err := tx.ExecContext(ctx, `UPDATE outbox_intents SET state = 'cancelled', last_error = :reason,
			updated_at_ns = :now
		WHERE kind = 'arr_fail' AND state IN ('pending', 'running') AND dedupe_key != :except
			AND (grab_id = :grab OR (payload_json ->> '$.arr' = :arr AND payload_json ->> '$.download_id' = :download))`,
		sql.Named("reason", reasonSuperseded), sql.Named("now", nanos(now)), sql.Named("except", which.except),
		sql.Named("grab", which.grabID), sql.Named("arr", which.arr), sql.Named("download", which.downloadID))
	return err
}

func saveIntent(ctx context.Context, tx *sql.Tx, held OutboxIntent) error {
	_, err := tx.ExecContext(ctx, `UPDATE outbox_intents SET state = :state, attempts = :attempts,
		next_attempt_ns = :next,
		last_error = :last_error, updated_at_ns = :updated_at WHERE id = :id`,
		sql.Named("state", string(held.State)), sql.Named("attempts", held.Attempts),
		sql.Named("next", nanos(held.NextAttemptAt)),
		sql.Named("last_error", held.LastError), sql.Named("updated_at", nanos(held.UpdatedAt)),
		sql.Named("id", held.ID))
	return err
}

func findIntent(ctx context.Context, tx *sql.Tx, key string) (OutboxIntent, bool, error) {
	return first(collect(ctx, tx, scanIntent, selectIntents+"WHERE dedupe_key = :key", sql.Named("key", key)))
}

func insertIntent(ctx context.Context, tx *sql.Tx, given OutboxIntent) (OutboxIntent, error) {
	intent := given.Intent
	if err := errors.Join(intent.Validate(), dated(given.CreatedAt, "creation time"),
		datedIfSet(given.NextAttemptAt, "next attempt time"),
		datedIfSet(intent.PlacementAddedAt, "placement add time")); err != nil {
		return OutboxIntent{}, err
	}
	if intent.Kind == grab.IntentProviderDelete && intent.PlacementAddedAt.IsZero() && intent.Placement.Named() {
		var addedNs int64
		if err := tx.QueryRowContext(ctx,
			`SELECT added_at_ns FROM placements WHERE grab_id = :grab AND attempt_id = :attempt`,
			sql.Named("grab", intent.GrabID), sql.Named("attempt", int64(intent.Placement.AttemptID())),
		).Scan(&addedNs); err == nil && addedNs > 0 {
			intent.PlacementAddedAt = instant(addedNs)
		}
	}
	if !intent.PlacementAddedAt.IsZero() {
		intent.PlacementAddedAt = instant(nanos(intent.PlacementAddedAt))
	}
	payload, err := encodeIntent(intent)
	if err != nil {
		return OutboxIntent{}, err
	}
	due := given.NextAttemptAt
	if due.IsZero() {
		due = given.CreatedAt
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO outbox_intents (kind, dedupe_key, target_bucket, grab_id, item_id,
			attempt_id, payload_json, state, next_attempt_ns, created_at_ns, updated_at_ns)
		VALUES (:kind, :key, :bucket, :grab, :item, :attempt, :payload, 'pending', :due, :created_at, :created_at)
		ON CONFLICT (dedupe_key) DO NOTHING`,
		sql.Named("kind", string(intent.Kind)), sql.Named("key", intent.DedupeKey()),
		sql.Named("bucket", intent.TargetBucket()), sql.Named("grab", intent.GrabID),
		sql.Named("item", intent.ItemID), sql.Named("attempt", int64(intent.Placement.AttemptID())),
		sql.Named("payload", payload), sql.Named("due", nanos(due)),
		sql.Named("created_at", nanos(given.CreatedAt))); err != nil {
		return OutboxIntent{}, err
	}
	kept, found, err := findIntent(ctx, tx, intent.DedupeKey())
	if err == nil && !found {
		err = &NotFoundError{entityIntent, intent.DedupeKey()}
	}
	return kept, err
}

func encodeIntent(intent grab.Intent) (string, error) {
	if !intent.PlacementAddedAt.IsZero() {
		intent.PlacementAddedAt = intent.PlacementAddedAt.UTC().Round(0)
	}
	payload, err := json.Marshal(intent)
	if err != nil {
		return "", err
	}
	if kept, decodeErr := decodeIntent(payload); decodeErr != nil || kept != intent {
		return "", firstError(decodeErr, errors.New("the intent does not survive storage"))
	}
	return string(payload), nil
}

func decodeIntent(payload []byte) (grab.Intent, error) {
	var wire struct {
		grab.Intent

		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(payload, &wire); err != nil {
		return grab.Intent{}, err
	}
	verdict, err := persisted.DecodeVerdict(wire.Verdict)
	wire.Intent.Verdict = verdict
	return wire.Intent, err
}

func scanIntent(row scanner) (OutboxIntent, error) {
	var (
		out                             OutboxIntent
		key, payload                    string
		nextAttempt, created, updatedAt int64
	)
	if err := row.Scan(&out.ID, &key, &payload, &out.State, &out.Attempts, &nextAttempt, &out.LastError,
		&created, &updatedAt, &out.CheckpointJSON); err != nil {
		return OutboxIntent{}, err
	}
	intent, err := decodeIntent([]byte(payload))
	if err != nil {
		return OutboxIntent{}, fmt.Errorf("decode intent %s: %w", key, err)
	}
	if intent.DedupeKey() != key {
		return OutboxIntent{}, fmt.Errorf("intent %s holds the payload of %s", key, intent.DedupeKey())
	}
	out.Intent, out.NextAttemptAt = intent, instant(nextAttempt)
	out.CreatedAt, out.UpdatedAt = instant(created), instant(updatedAt)
	return out, nil
}

func notBeingDeleted(ctx context.Context, tx *sql.Tx, entity, id string, key grab.PlacementKey) error {
	deleting, err := count(ctx, tx, `SELECT count(*) FROM outbox_intents
		WHERE kind = 'provider_delete' AND target_bucket = :bucket
			AND (state = 'running' OR state = 'pending'
				AND (attempts > 0 OR coalesce(payload_json ->> '$.provisional', 0) = 0))
			AND :torrent IN (payload_json ->> '$.placement.provider_torrent_id',
				payload_json ->> '$.library_placement.provider_torrent_id')`,
		sql.Named("bucket", key.Bucket()), sql.Named("torrent", key.ProviderTorrentID))
	if err == nil && deleting > 0 {
		err = &ConflictError{entity, id, fmt.Sprintf(
			"torrent %q at %q is being deleted", key.ProviderTorrentID, key.Bucket())}
	}
	return err
}

func notBeingReconciled(
	ctx context.Context,
	tx *sql.Tx,
	entity, id string,
	key grab.PlacementKey,
	infoHash string,
) error {
	reconciling, err := count(ctx, tx, `SELECT count(*) FROM outbox_intents
		WHERE kind = 'provider_delete' AND state = 'running' AND target_bucket = :bucket
			AND payload_json ->> '$.info_hash' = lower(:hash)`,
		sql.Named("bucket", key.Bucket()), sql.Named("hash", infoHash))
	if err == nil && reconciling > 0 {
		err = &ConflictError{entity, id, fmt.Sprintf("an interrupted add at %q is being cleaned up", key.Bucket())}
	}
	return err
}
