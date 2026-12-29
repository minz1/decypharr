package outbox

import (
	"context"
	"fmt"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func (e *Executor) providerDelete(ctx context.Context, held store.OutboxIntent) decision {
	target := held.Intent.Target()
	if !target.Named() {
		return dead("the intent names no placement")
	}
	references, err := e.store.PlacementReferenceCount(ctx,
		target.Provider, target.AccountID, target.ProviderTorrentID)
	if err != nil {
		return retry(fmt.Sprintf("count placement references: %v", err))
	}
	if references > 0 {
		return cancel("the placement is still referenced")
	}
	client, ok := e.providers[target.Bucket()]
	if !ok {
		return retry(fmt.Sprintf("no provider client for %q", target.Bucket()))
	}
	addedAt, err := e.addedAt(ctx, held)
	if err != nil {
		return retry(fmt.Sprintf("read the placement add time: %v", err))
	}
	observation := client.DeleteTorrent(ctx, outcome.PlacementContext{
		Provider: target.Provider, AccountID: target.AccountID,
		ProviderTorrentID: target.ProviderTorrentID, AddedAt: addedAt,
	})
	detail := observation.Kind().String() + ": " + observation.Reason()
	if observation.Kind() == outcome.ObsConfirmedAbsent {
		return ack(detail)
	}
	return retry(detail)
}

func (e *Executor) addedAt(ctx context.Context, held store.OutboxIntent) (time.Time, error) {
	intent := held.Intent
	if intent.GrabID == "" {
		return held.CreatedAt, nil
	}
	owner, _, err := e.store.GetGrab(ctx, intent.GrabID)
	if err != nil {
		return time.Time{}, err
	}
	at := held.CreatedAt
	for _, placement := range owner.Placements {
		wanted := placement.Ref.Key() == intent.Target() &&
			(!intent.Placement.Named() || placement.Ref == intent.Placement)
		if wanted && !placement.AddedAt.IsZero() {
			at = placement.AddedAt
		}
	}
	return at, nil
}
