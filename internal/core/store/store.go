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
	SchemaVersion  = 2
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
	case 1, schemaVersion:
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin the schema transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	version, checkErr := initialized(ctx, tx)
	if checkErr != nil || version == schemaVersion {
		return checkErr
	}
	if version == 0 {
		if _, err = tx.ExecContext(ctx, schema); err != nil {
			return fmt.Errorf("create the schema: %w", err)
		}
		if _, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", applicationID)); err != nil {
			return fmt.Errorf("record the application id: %w", err)
		}
	} else if err = migrateV1ToV2(ctx, tx); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("record the schema version: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit the schema: %w", err)
	}
	return nil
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
