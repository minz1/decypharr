package outbox

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type queuedAddClient interface {
	QueuedHash(providerTorrentID string) (string, bool)
	WithdrawQueuedHash(ctx context.Context, placement outcome.PlacementContext) (bool, outcome.Observation)
	List(ctx context.Context) provider.ListResult
}

func (e *Executor) providerDelete(ctx context.Context, held store.OutboxIntent) decision {
	if held.Intent.InfoHash != "" {
		return e.reconcileAdd(ctx, held)
	}
	target := held.Intent.Target()
	if !target.Named() {
		return dead("the intent names no placement")
	}
	references, err := e.references(ctx, target)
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
	placement := outcome.PlacementContext{
		Provider: target.Provider, AccountID: target.AccountID,
		ProviderTorrentID: target.ProviderTorrentID, AddedAt: addedAt,
	}
	if queued, can := client.(queuedAddClient); can {
		if hash, byHash := queued.QueuedHash(target.ProviderTorrentID); byHash {
			return e.deleteQueuedHash(ctx, held, queued, placement, hash)
		}
	}
	observation := client.DeleteTorrent(ctx, placement)
	detail := observation.Kind().String() + ": " + observation.Reason()
	if observation.Kind() != outcome.ObsConfirmedAbsent {
		return retry(detail)
	}
	return ack(detail)
}

func (e *Executor) deleteQueuedHash(
	ctx context.Context,
	held store.OutboxIntent,
	queued queuedAddClient,
	placement outcome.PlacementContext,
	hash string,
) decision {
	withdrawn, observation := queued.WithdrawQueuedHash(ctx, placement)
	detail := observation.Kind().String() + ": " + observation.Reason()
	if observation.Kind() != outcome.ObsConfirmedAbsent {
		return retry(detail)
	}
	if withdrawn {
		return ack(detail)
	}
	return e.releasePromoted(ctx, held, queued, hash)
}

func (e *Executor) references(ctx context.Context, key grab.PlacementKey) (int, error) {
	return e.store.PlacementReferenceCount(ctx, key.Provider, key.AccountID, key.ProviderTorrentID)
}

func (e *Executor) releasePromoted(
	ctx context.Context, held store.OutboxIntent, client queuedAddClient, hash string,
) decision {
	listing := client.List(ctx)
	if listing.Failure.Kind() != outcome.ObsInvalid || !listing.Settled {
		return retry("the queued add is gone, but the active torrents could not all be listed: " + listing.Reason)
	}
	key := held.Intent.Target()
	owed := 0
	for _, torrent := range listing.Torrents {
		if !strings.EqualFold(torrent.InfoHash, hash) {
			continue
		}
		key.ProviderTorrentID = torrent.ProviderTorrentID
		references, err := e.references(ctx, key)
		if err != nil {
			return retry(fmt.Sprintf("count placement references: %v", err))
		}
		if references > 0 {
			continue
		}
		if err = e.enqueuePromoted(ctx, held, key); err != nil {
			return retry(fmt.Sprintf("delete the promoted torrent %q: %v", key.ProviderTorrentID, err))
		}
		owed++
	}
	return ack(fmt.Sprintf("the queued add is gone; %d promoted torrents are to be deleted", owed))
}

func (e *Executor) enqueuePromoted(ctx context.Context, held store.OutboxIntent, key grab.PlacementKey) error {
	const reason = "the provider promoted an abandoned queued add"
	intent := grab.DeleteOrphanPlacement(held.Intent.GrabID, key, reason)
	if held.Intent.ItemID != "" {
		intent = grab.DeleteLibraryPlacement(held.Intent.ItemID, fmt.Sprintf("promoted:%d", held.ID), key, reason)
	}
	_, err := e.store.EnqueueIntent(ctx, store.OutboxIntent{Intent: intent, CreatedAt: e.now()})
	return err
}

func (e *Executor) addedAt(ctx context.Context, held store.OutboxIntent) (time.Time, error) {
	intent := held.Intent
	if !intent.PlacementAddedAt.IsZero() {
		return intent.PlacementAddedAt, nil
	}
	if intent.GrabID != "" {
		owner, found, err := e.store.GetGrab(ctx, intent.GrabID)
		if err != nil {
			return time.Time{}, err
		}
		for _, placement := range owner.Placements {
			wanted := placement.Ref.Key() == intent.Target() &&
				(!intent.Placement.Named() || placement.Ref == intent.Placement)
			if wanted && !placement.AddedAt.IsZero() {
				return placement.AddedAt, nil
			}
		}
		if found {
			return held.CreatedAt, nil
		}
	}
	if !intent.Placement.Named() && intent.ItemID == "" {
		return held.CreatedAt, nil
	}
	return time.Time{}, nil
}
