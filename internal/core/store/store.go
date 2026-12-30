package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	schemaV1       = 1
	schemaV2       = 2
	schemaV3       = 3
	schemaV4       = 4
	SchemaVersion  = schemaV4
	ApplicationID  = 0x44435033 // "DCP3"
	schemaVersion  = SchemaVersion
	applicationID  = ApplicationID
	lockPatience   = 10 * time.Second
	lockPause      = 10 * time.Millisecond
	lockWaitMillis = 5000
	primaryCode    = 0xff
)

//go:embed schema.sql
var schema string

func Schema() string { return schema }

func tables() []string {
	return []string{
		"breaker_sightings", "grabs", "library_files", "library_items", "library_placements",
		"outbox_intents", "placements", "prune_ledger",
	}
}

type Store struct {
	db *sql.DB
}

func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("open store: no database path")
	}
	full, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("open store %s: %w", path, err)
	}
	uri := fileURI(full)
	if err = prepare(ctx, uri); err != nil {
		return nil, fmt.Errorf("open store %s: %w", full, err)
	}
	store, err := connect(uri, lockWaitMillis)
	if err != nil {
		return nil, fmt.Errorf("open store %s: %w", full, err)
	}
	return store, nil
}

func prepare(ctx context.Context, uri *url.URL) error {
	setup, err := connect(uri, 0)
	if err != nil {
		return err
	}
	err = retryLocked(ctx, func() error {
		if inspectErr := setup.inspect(ctx); inspectErr != nil {
			return inspectErr
		}
		if walErr := setup.enableWAL(ctx); walErr != nil {
			return walErr
		}
		return setup.initSchema(ctx)
	})
	return errors.Join(err, setup.Close())
}

func OpenMemory(ctx context.Context) (*Store, error) {
	store, err := connect(&url.URL{Scheme: "file", Opaque: ":memory:"}, lockWaitMillis)
	if err != nil {
		return nil, fmt.Errorf("open memory store: %w", err)
	}
	store.db.SetMaxOpenConns(1)
	if err = store.initSchema(ctx); err != nil {
		return nil, fmt.Errorf("open memory store: %w", errors.Join(err, store.Close()))
	}
	return store, nil
}

func fileURI(full string) *url.URL {
	if onDrive(full) {
		full = "/" + strings.ReplaceAll(full, `\`, "/")
	}
	return &url.URL{Scheme: "file", Path: filepath.ToSlash(full)}
}

func onDrive(full string) bool {
	const prefix = len(`C:\`)
	if len(full) < prefix || full[1] != ':' || (full[2] != '\\' && full[2] != '/') {
		return false
	}
	letter := full[0] | ' '
	return 'a' <= letter && letter <= 'z'
}

func connect(location *url.URL, busyMillis int) (*Store, error) {
	dsn := *location
	dsn.RawQuery = url.Values{
		"_busy_timeout": {strconv.Itoa(busyMillis)},
		"_foreign_keys": {"ON"},
		"_synchronous":  {"NORMAL"},
		"_txlock":       {"immediate"},
	}.Encode()
	connector, err := sqlite.NewConnector(dsn.String())
	if err != nil {
		return nil, err
	}
	return &Store{db: sql.OpenDB(connector)}, nil
}

func retryLocked(ctx context.Context, work func() error) error {
	deadline := time.Now().Add(lockPatience)
	for {
		err := work()
		if !locked(err) || !time.Now().Before(deadline) {
			return err
		}
		pause := time.NewTimer(lockPause)
		select {
		case <-ctx.Done():
			pause.Stop()
			return errors.Join(ctx.Err(), err)
		case <-pause.C:
		}
	}
}

func locked(err error) bool {
	failure, ok := errors.AsType[*sqlite.Error](err)
	if !ok {
		return false
	}
	code := failure.Code() & primaryCode
	return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) enableWAL(ctx context.Context) error {
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return fmt.Errorf("enable the write-ahead log: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("journal mode is %q, want wal", mode)
	}
	return nil
}

func (s *Store) inspect(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin the schema check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = initialized(ctx, tx)
	return err
}

func initialized(ctx context.Context, tx *sql.Tx) (int, error) {
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("read the schema version: %w", err)
	}
	var appID int
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return 0, fmt.Errorf("read the application id: %w", err)
	}
	switch version {
	case 0:
		if appID != 0 {
			return 0, fmt.Errorf("not a decypharr database: application id 0x%x without a schema version", appID)
		}
		present, err := objectNames(ctx, tx)
		if err != nil {
			return 0, fmt.Errorf("list the schema: %w", err)
		}
		if len(present) > 0 {
			return 0, fmt.Errorf("not a decypharr database: no schema version, but it holds %q", present)
		}
		return 0, nil
	case schemaV1, schemaV2, schemaV3, schemaVersion:
		if appID != applicationID {
			return 0, fmt.Errorf("not a decypharr database: application id 0x%x is not 0x%x", appID, applicationID)
		}
		present, err := tableNames(ctx, tx)
		if err != nil {
			return 0, fmt.Errorf("list the schema: %w", err)
		}
		missing := slices.DeleteFunc(tables(), func(table string) bool { return slices.Contains(present, table) })
		if len(missing) > 0 {
			return 0, fmt.Errorf("not a decypharr database: tables %q are missing", missing)
		}
		return version, nil
	}
	return 0, fmt.Errorf("schema version %d is not %d", version, schemaVersion)
}

func objectNames(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return scanNames(ctx, tx, "SELECT name FROM sqlite_master WHERE name NOT GLOB 'sqlite_*' ORDER BY name")
}

func tableNames(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return scanNames(ctx, tx,
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT GLOB 'sqlite_*' ORDER BY name")
}

func hasColumn(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid        int
			name, typ  string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err = rows.Scan(&cid, &name, &typ, &notNull, &defaultVal, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func scanNames(ctx context.Context, tx *sql.Tx, query string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (s *Store) initSchema(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire schema connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin the schema transaction: %w", err)
	}
	version, checkErr := initialized(ctx, tx)
	if checkErr != nil || version == schemaVersion {
		_ = tx.Rollback()
		return checkErr
	}
	if version == 0 {
		return createSchema(ctx, tx)
	}
	if err = tx.Rollback(); err != nil {
		return fmt.Errorf("rollback pre-migration check: %w", err)
	}
	return migrateSchema(ctx, conn)
}

func createSchema(ctx context.Context, tx *sql.Tx) error {
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("create the schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", applicationID)); err != nil {
		return fmt.Errorf("record the application id: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("record the schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the schema: %w", err)
	}
	return nil
}

// migrateSchema upgrades an existing database to schemaVersion. Table-rebuild
// migrations require PRAGMA foreign_keys = OFF outside any transaction.
func migrateSchema(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("disable foreign keys for migration: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON")
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin the migration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	version, checkErr := initialized(ctx, tx)
	if checkErr != nil || version == schemaVersion {
		return checkErr
	}
	if err = runMigrations(ctx, tx, version); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("record the schema version: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit the migration: %w", err)
	}
	if _, err = conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("re-enable foreign keys after migration: %w", err)
	}
	return nil
}

func runMigrations(ctx context.Context, tx *sql.Tx, version int) error {
	if version < schemaV2 {
		if err := migrateV1ToV2(ctx, tx); err != nil {
			return err
		}
	}
	if version < schemaV3 {
		if err := migrateV2ToV3(ctx, tx); err != nil {
			return err
		}
	}
	if version < schemaV4 {
		if err := migrateV3ToV4(ctx, tx); err != nil {
			return err
		}
	}
	return verifyForeignKeys(ctx, tx)
}

func migrateV1ToV2(ctx context.Context, tx *sql.Tx) error {
	present, err := hasColumn(ctx, tx, "outbox_intents", "checkpoint_json")
	if err != nil {
		return fmt.Errorf("inspect outbox_intents columns: %w", err)
	}
	if !present {
		if _, err = tx.ExecContext(ctx,
			`ALTER TABLE outbox_intents ADD COLUMN checkpoint_json TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migrate outbox_intents to v2: %w", err)
		}
	}
	return nil
}

func migrateV2ToV3(ctx context.Context, tx *sql.Tx) error {
	var ddl string
	if err := tx.QueryRowContext(ctx,
		"SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'grabs'").Scan(&ddl); err != nil {
		return fmt.Errorf("inspect grabs schema: %w", err)
	}
	if strings.Contains(ddl, "'content_rejected'") {
		return nil
	}
	const rebuildGrabs = `
CREATE TABLE grabs_v3 (
    id                 TEXT NOT NULL PRIMARY KEY CHECK (id != ''),
    lookup_key         TEXT NOT NULL CHECK (lookup_key != ''),
    protocol           TEXT NOT NULL CHECK (protocol IN ('torrent', 'nzb')),
    profile_name       TEXT NOT NULL CHECK (profile_name != ''),
    category           TEXT NOT NULL CHECK (category != ''),
    release_name       TEXT NOT NULL CHECK (release_name != ''),
    download_action    TEXT NOT NULL CHECK (download_action IN ('symlink', 'download', 'strm', 'none')),
    download_uncached  INTEGER NOT NULL CHECK (download_uncached IN (0, 1)),
    owning_arr         TEXT NOT NULL DEFAULT '',
    manual             INTEGER NOT NULL CHECK (manual IN (0, 1)),
    download_dir       TEXT NOT NULL CHECK (download_dir != ''),
    phase              TEXT NOT NULL CHECK (phase IN (
        'queued', 'throttled', 'submitting', 'provider', 'awaiting_links', 'acting', 'complete', 'failed', 'deleting'
    )),
    phase_since_ns     INTEGER NOT NULL,
    provider_phase     TEXT NOT NULL DEFAULT '',
    stalled_since_ns   INTEGER NOT NULL DEFAULT 0,
    throttle_count     INTEGER NOT NULL DEFAULT 0,
    failure_seq        INTEGER NOT NULL DEFAULT 0,
    failure_reason     TEXT NOT NULL DEFAULT '',
    failure_verdict    TEXT NOT NULL DEFAULT '' CHECK (
        failure_verdict IN ('', 'articles_missing', 'provider_rejected', 'content_rejected')
    ),
    failure_at_ns      INTEGER NOT NULL DEFAULT 0,
    active_attempt_id  INTEGER DEFAULT NULL CHECK (active_attempt_id IS NULL OR active_attempt_id > 0),
    nzb_meta_id        TEXT NOT NULL DEFAULT '',
    payload_json       TEXT NOT NULL DEFAULT '{}',
    created_at_ns      INTEGER NOT NULL,
    updated_at_ns      INTEGER NOT NULL,
    FOREIGN KEY (id, active_attempt_id) REFERENCES placements(grab_id, attempt_id) DEFERRABLE INITIALLY DEFERRED
) STRICT;
INSERT INTO grabs_v3 (
    id, lookup_key, protocol, profile_name, category, release_name, download_action, download_uncached,
    owning_arr, manual, download_dir, phase, phase_since_ns, provider_phase, stalled_since_ns,
    throttle_count, failure_seq, failure_reason, failure_verdict, failure_at_ns, active_attempt_id,
    nzb_meta_id, payload_json, created_at_ns, updated_at_ns
)
SELECT
    id, lookup_key, protocol, profile_name, category, release_name, download_action, download_uncached,
    owning_arr, manual, download_dir, phase, phase_since_ns, provider_phase, stalled_since_ns,
    throttle_count, failure_seq, failure_reason, failure_verdict, failure_at_ns, active_attempt_id,
    nzb_meta_id, payload_json, created_at_ns, updated_at_ns
FROM grabs;
DROP TABLE grabs;
ALTER TABLE grabs_v3 RENAME TO grabs;
CREATE INDEX idx_grabs_lookup_key ON grabs(lookup_key);
CREATE INDEX idx_grabs_phase ON grabs(phase);`
	if _, err := tx.ExecContext(ctx, rebuildGrabs); err != nil {
		return fmt.Errorf("migrate grabs to v3: %w", err)
	}
	return nil
}

func migrateV3ToV4(ctx context.Context, tx *sql.Tx) error {
	for _, column := range []struct {
		name string
		ddl  string
	}{
		{"broken", `ALTER TABLE library_files ADD COLUMN broken INTEGER NOT NULL DEFAULT 0 CHECK (broken IN (0, 1))`},
		{"broken_reason", `ALTER TABLE library_files ADD COLUMN broken_reason TEXT NOT NULL DEFAULT ''`},
		{
			"reacquire_requested_at_ns",
			`ALTER TABLE library_files ADD COLUMN reacquire_requested_at_ns INTEGER NOT NULL DEFAULT 0 ` +
				`CHECK (reacquire_requested_at_ns >= 0)`,
		},
	} {
		present, err := hasColumn(ctx, tx, "library_files", column.name)
		if err != nil {
			return fmt.Errorf("inspect library_files columns: %w", err)
		}
		if !present {
			if _, err = tx.ExecContext(ctx, column.ddl); err != nil {
				return fmt.Errorf("migrate library_files (%s) to v4: %w", column.name, err)
			}
		}
	}
	const backfillFiles = `
WITH ranked AS (
    SELECT
        oi.item_id,
        oi.payload_json ->> '$.file_id' AS file_id,
        coalesce(oi.payload_json ->> '$.reason', '') AS broken_reason,
        CASE WHEN oi.created_at_ns > 0 THEN oi.created_at_ns ELSE max(oi.updated_at_ns, 1) END AS requested_at_ns,
        ROW_NUMBER() OVER (
            PARTITION BY oi.item_id, oi.payload_json ->> '$.file_id'
            ORDER BY oi.created_at_ns DESC, oi.id DESC
        ) AS rn
    FROM outbox_intents oi
    JOIN library_items li ON li.id = oi.item_id AND li.bad != 0
    WHERE oi.kind = 'arr_reacquire'
      AND oi.payload_json ->> '$.file_id' IS NOT NULL
      AND oi.payload_json ->> '$.file_id' != ''
      AND coalesce(oi.payload_json ->> '$.recovered', 0) = 0
)
UPDATE library_files
SET broken = 1,
    broken_reason = ranked.broken_reason,
    reacquire_requested_at_ns = ranked.requested_at_ns
FROM ranked
WHERE ranked.rn = 1
  AND library_files.deleted = 0
  AND library_files.item_id = ranked.item_id
  AND library_files.file_id = ranked.file_id`
	if _, err := tx.ExecContext(ctx, backfillFiles); err != nil {
		return fmt.Errorf("backfill library_files health to v4: %w", err)
	}
	const backfillLegacyBad = `
WITH legacy_bad AS MATERIALIZED (
    SELECT li.id
    FROM library_items li
    WHERE li.bad != 0
      AND NOT EXISTS (
          SELECT 1
          FROM library_files lf
          WHERE lf.item_id = li.id AND lf.deleted = 0 AND lf.broken != 0
      )
)
UPDATE library_files
SET broken = 1
WHERE deleted = 0
  AND item_id IN (SELECT id FROM legacy_bad)`
	if _, err := tx.ExecContext(ctx, backfillLegacyBad); err != nil {
		return fmt.Errorf("backfill legacy bad library_files to v4: %w", err)
	}
	return nil
}

func verifyForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("verify foreign keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		var table, parent string
		var rowid, fkid sql.NullInt64
		if scanErr := rows.Scan(&table, &rowid, &parent, &fkid); scanErr != nil {
			return fmt.Errorf("foreign key violation after migration: %w", scanErr)
		}
		return fmt.Errorf("foreign key violation after migration: table=%s rowid=%v parent=%s fkid=%v",
			table, rowid.Int64, parent, fkid.Int64)
	}
	return rows.Err()
}
