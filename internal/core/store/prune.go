package store

import (
	"context"
	"database/sql"
	"time"
)

type PruneLedgerEntry struct {
	ItemID            string
	UnreferencedSince time.Time
	LastSeenScan      time.Time
}

const selectPruneLedger = `SELECT item_id, unreferenced_since_ns, last_seen_scan_ns FROM prune_ledger `

func (s *Store) MarkUnreferenced(ctx context.Context, itemID string, seenAt time.Time) (PruneLedgerEntry, error) {
	return writing(ctx, s, "mark library item "+itemID+" unreferenced", func(tx *sql.Tx) (PruneLedgerEntry, error) {
		if err := dated(seenAt, "scan time"); err != nil {
			return PruneLedgerEntry{}, err
		}
		if _, err := mustFindItem(ctx, tx, itemID); err != nil {
			return PruneLedgerEntry{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO prune_ledger (item_id, unreferenced_since_ns, last_seen_scan_ns)
			VALUES (:item, :seen_at, :seen_at)
			ON CONFLICT (item_id) DO UPDATE SET
				last_seen_scan_ns = max(last_seen_scan_ns, excluded.last_seen_scan_ns)`,
			sql.Named("item", itemID), sql.Named("seen_at", nanos(seenAt))); err != nil {
			return PruneLedgerEntry{}, err
		}
		entry, _, err := first(collect(ctx, tx, scanPruneEntry,
			selectPruneLedger+"WHERE item_id = :item", sql.Named("item", itemID)))
		return entry, err
	})
}

func (s *Store) ClearUnreferenced(ctx context.Context, itemID string) (bool, error) {
	return writing(ctx, s, "clear library item "+itemID, func(tx *sql.Tx) (bool, error) {
		return clearUnreferenced(ctx, tx, itemID)
	})
}

func clearUnreferenced(ctx context.Context, tx *sql.Tx, itemID string) (bool, error) {
	cleared, err := tx.ExecContext(ctx, "DELETE FROM prune_ledger WHERE item_id = :item", sql.Named("item", itemID))
	if err != nil {
		return false, err
	}
	n, err := cleared.RowsAffected()
	return n > 0, err
}

func (s *Store) ListPruneLedger(ctx context.Context) ([]PruneLedgerEntry, error) {
	return reading(ctx, s, "list the prune ledger", func(tx *sql.Tx) ([]PruneLedgerEntry, error) {
		return collect(ctx, tx, scanPruneEntry, selectPruneLedger+"ORDER BY unreferenced_since_ns, item_id")
	})
}

func scanPruneEntry(row scanner) (PruneLedgerEntry, error) {
	var (
		out         PruneLedgerEntry
		since, seen int64
	)
	err := row.Scan(&out.ItemID, &since, &seen)
	out.UnreferencedSince, out.LastSeenScan = instant(since), instant(seen)
	return out, err
}
