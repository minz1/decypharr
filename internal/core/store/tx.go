package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

type NotFoundError struct {
	Entity string
	ID     string
}

func (e *NotFoundError) Error() string { return e.Entity + " " + e.ID + " is not in the store" }

type ConflictError struct {
	Entity string
	ID     string
	Reason string
}

func (e *ConflictError) Error() string {
	return e.Entity + " " + e.ID + " was not changed: " + e.Reason
}

const (
	entityGrab   = "grab"
	entityItem   = "library item"
	entityFile   = "library file"
	entityIntent = "outbox intent"
	emptyObject  = "{}"
	emptyList    = "[]"
)

type scanner interface {
	Scan(dest ...any) error
}

func inTx[T any](
	ctx context.Context, s *Store, what string, options sql.TxOptions, work func(*sql.Tx) (T, error),
) (T, error) {
	var none T
	tx, err := s.db.BeginTx(ctx, &options)
	if err != nil {
		return none, fmt.Errorf("%s: begin: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }()
	out, err := work(tx)
	if err != nil {
		return none, fmt.Errorf("%s: %w", what, err)
	}
	if err = tx.Commit(); err != nil {
		return none, fmt.Errorf("%s: commit: %w", what, err)
	}
	return out, nil
}

func reading[T any](ctx context.Context, s *Store, what string, work func(*sql.Tx) (T, error)) (T, error) {
	return inTx(ctx, s, what, sql.TxOptions{ReadOnly: true}, work)
}

func writing[T any](ctx context.Context, s *Store, what string, work func(*sql.Tx) (T, error)) (T, error) {
	return inTx(ctx, s, what, sql.TxOptions{}, work)
}

func collect[T any](
	ctx context.Context, tx *sql.Tx, scan func(scanner) (T, error), query string, args ...any,
) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		value, scanErr := scan(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

func first[T any](found []T, err error) (T, bool, error) {
	if err != nil || len(found) == 0 {
		var none T
		return none, false, err
	}
	return found[0], true, nil
}

func count(ctx context.Context, tx *sql.Tx, query string, args ...any) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

func nanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func instant(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

func dated(t time.Time, what string) error {
	switch {
	case t.Unix() <= 0:
		return errors.New("no " + what)
	case t.After(time.Unix(0, math.MaxInt64)):
		return fmt.Errorf("the %s %v is too late to store", what, t.UTC())
	}
	return nil
}

func datedIfSet(t time.Time, what string) error {
	if t.IsZero() {
		return nil
	}
	return dated(t, what)
}

func jsonText(text, fallback string) (string, error) {
	if text == "" {
		return fallback, nil
	}
	if !json.Valid([]byte(text)) {
		return "", errors.New("the payload is not valid JSON")
	}
	return text, nil
}

func jsonList[T ~string](values []T) (string, error) {
	if len(values) == 0 {
		return emptyList, nil
	}
	text, err := json.Marshal(values)
	return string(text), err
}
