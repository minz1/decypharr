package store

import (
	"context"
	"database/sql"
	"time"
)

type SightingSource string

const (
	SightingAdmit  SightingSource = "admit"
	SightingSweep  SightingSource = "sweep"
	SightingStream SightingSource = "stream"
	SightingManual SightingSource = "manual"
)

type BreakerSighting struct {
	ID          int64
	Bucket      string
	Source      SightingSource
	RunID       string
	ItemID      string
	Provider    string
	PlacementID string
	Reason      string
	SeenAt      time.Time
}

func (s *Store) RecordBreakerSighting(ctx context.Context, sighting BreakerSighting) (BreakerSighting, error) {
	return writing(ctx, s, "record a breaker sighting", func(tx *sql.Tx) (BreakerSighting, error) {
		if err := dated(sighting.SeenAt, "sighting time"); err != nil {
			return BreakerSighting{}, err
		}
		inserted, err := tx.ExecContext(ctx, `INSERT INTO breaker_sightings
				(bucket, source, run_id, item_id, provider, placement_id, reason, seen_at_ns)
			VALUES (:bucket, :source, :run, :item, :provider, :placement, :reason, :seen_at)`,
			sql.Named("bucket", sighting.Bucket), sql.Named("source", string(sighting.Source)),
			sql.Named("run", sighting.RunID), sql.Named("item", sighting.ItemID),
			sql.Named("provider", sighting.Provider), sql.Named("placement", sighting.PlacementID),
			sql.Named("reason", sighting.Reason), sql.Named("seen_at", nanos(sighting.SeenAt)))
		if err != nil {
			return BreakerSighting{}, err
		}
		sighting.SeenAt = instant(nanos(sighting.SeenAt))
		sighting.ID, err = inserted.LastInsertId()
		return sighting, err
	})
}

func (s *Store) ListBreakerSightings(ctx context.Context, bucket string, since time.Time) ([]BreakerSighting, error) {
	return reading(ctx, s, "list breaker sightings", func(tx *sql.Tx) ([]BreakerSighting, error) {
		if err := datedIfSet(since, "start time"); err != nil {
			return nil, err
		}
		return collect(ctx, tx, scanSighting, `SELECT id, bucket, source, run_id, item_id, provider, placement_id,
				reason, seen_at_ns FROM breaker_sightings
			WHERE bucket = :bucket AND seen_at_ns >= :since ORDER BY seen_at_ns, id`,
			sql.Named("bucket", bucket), sql.Named("since", nanos(since)))
	})
}

func scanSighting(row scanner) (BreakerSighting, error) {
	var (
		out  BreakerSighting
		seen int64
	)
	err := row.Scan(&out.ID, &out.Bucket, &out.Source, &out.RunID, &out.ItemID, &out.Provider, &out.PlacementID,
		&out.Reason, &seen)
	out.SeenAt = instant(seen)
	return out, err
}
