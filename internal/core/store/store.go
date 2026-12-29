package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	"modernc.org/sqlite"
)

const schemaVersion = 1

//go:embed schema.sql
var schema string

func Schema() string { return schema }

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
	store, err := open(&url.URL{Scheme: "file", Path: full})
	if err != nil {
		return nil, fmt.Errorf("open store %s: %w", full, err)
	}
	if err = store.requireWAL(ctx); err == nil {
		err = store.initSchema(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("open store %s: %w", full, errors.Join(err, store.Close()))
	}
	return store, nil
}

func OpenMemory(ctx context.Context) (*Store, error) {
	store, err := open(&url.URL{Scheme: "file", Opaque: ":memory:"})
	if err != nil {
		return nil, fmt.Errorf("open memory store: %w", err)
	}
	store.db.SetMaxOpenConns(1)
	if err = store.initSchema(ctx); err != nil {
		return nil, fmt.Errorf("open memory store: %w", errors.Join(err, store.Close()))
	}
	return store, nil
}

func open(location *url.URL) (*Store, error) {
	location.RawQuery = url.Values{
		"_busy_timeout": {"5000"},
		"_foreign_keys": {"ON"},
		"_journal_mode": {"WAL"},
		"_synchronous":  {"NORMAL"},
		"_txlock":       {"immediate"},
	}.Encode()
	connector, err := sqlite.NewConnector(location.String())
	if err != nil {
		return nil, err
	}
	return &Store{db: sql.OpenDB(connector)}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) requireWAL(ctx context.Context) error {
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("read the journal mode: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("journal mode is %q, want wal", mode)
	}
	return nil
}

func (s *Store) initSchema(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin the schema transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read the schema version: %w", err)
	}
	switch version {
	case schemaVersion:
		return nil
	case 0:
	default:
		return fmt.Errorf("schema version %d is not %d", version, schemaVersion)
	}
	if _, err = tx.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("create the schema: %w", err)
	}
	if _, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("record the schema version: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit the schema: %w", err)
	}
	return nil
}
