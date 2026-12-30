package runtime

import (
	"context"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/store"
)

func (r *Runtime) LibraryItems(ctx context.Context) ([]store.LibraryItemSnapshot, error) {
	return r.store.ListLibraryItems(ctx)
}

func (r *Runtime) LibraryItem(ctx context.Context, itemID string) (store.LibraryItemSnapshot, bool, error) {
	return r.store.GetLibraryItem(ctx, itemID)
}

func (r *Runtime) Grabs(ctx context.Context, filter store.GrabFilter) ([]store.GrabSnapshot, error) {
	return r.store.ListGrabs(ctx, filter)
}

func (r *Runtime) OutboxIntents(ctx context.Context, filter store.OutboxFilter) ([]store.OutboxIntent, error) {
	return r.store.ListIntents(ctx, filter)
}

func (r *Runtime) CountOutboxIntents(ctx context.Context, filter store.OutboxFilter) (int, error) {
	return r.store.CountIntents(ctx, filter)
}

func (r *Runtime) OutboxIntentsPage(ctx context.Context, filter store.OutboxFilter) ([]store.OutboxIntent, int, error) {
	return r.store.ListIntentsPage(ctx, filter)
}

func (r *Runtime) BreakerSightings(
	ctx context.Context, bucket string, since time.Time,
) ([]store.BreakerSighting, error) {
	return r.store.ListBreakerSightings(ctx, strings.ToLower(bucket), since)
}

func (r *Runtime) PruneLedger(ctx context.Context) ([]store.PruneLedgerEntry, error) {
	return r.store.ListPruneLedger(ctx)
}
