package outbox

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	addClockSkew    = 2 * time.Minute
	addUpperHorizon = 10 * time.Minute
	reconcileMinAge = 3*time.Minute + 30*time.Second
)

type listingClient interface {
	ProviderClient
	List(ctx context.Context) provider.ListResult
}

type queueingClient interface {
	queuedAddClient
	QueuedAdd(infoHash string) string
}

func (e *Executor) reconcileAdd(ctx context.Context, held store.OutboxIntent) decision {
	intent := held.Intent
	client, ok := e.providers[intent.TargetBucket()]
	if !ok {
		return retry(fmt.Sprintf("no provider client for %q", intent.TargetBucket()))
	}
	lister, can := client.(listingClient)
	if !can {
		return dead("the provider account cannot list its torrents")
	}
	if queueing, queues := client.(queueingClient); queues {
		_, seen := queueing.WithdrawQueuedHash(ctx, outcome.PlacementContext{
			Provider: intent.Provider, AccountID: intent.LibraryPlacement.AccountID,
			ProviderTorrentID: queueing.QueuedAdd(intent.InfoHash), AddedAt: intent.PlacementAddedAt,
		})
		if seen.Kind() != outcome.ObsConfirmedAbsent {
			return retry("the queued add is not withdrawn: " + seen.Kind().String() + ": " + seen.Reason())
		}
	}
	listing := lister.List(ctx)
	if listing.Failure.Kind() != outcome.ObsInvalid || !listing.Settled {
		return retry("the torrents could not all be listed: " + listing.Reason)
	}
	return e.removeUnclaimed(ctx, held, lister, listing.Torrents)
}

func (e *Executor) removeUnclaimed(
	ctx context.Context, held store.OutboxIntent, client listingClient, torrents []provider.ListedTorrent,
) decision {
	removed, unproven := 0, 0
	key := held.Intent.LibraryPlacement
	since := held.Intent.PlacementAddedAt.Add(-addClockSkew)
	until := held.Intent.PlacementAddedAt.Add(addUpperHorizon)
	for _, torrent := range torrents {
		dated, named := !torrent.AddedAt.IsZero(), torrent.InfoHash != ""
		if dated && (torrent.AddedAt.Before(since) || torrent.AddedAt.After(until)) ||
			named && !strings.EqualFold(torrent.InfoHash, held.Intent.InfoHash) {
			continue
		}
		key.ProviderTorrentID = torrent.ProviderTorrentID
		references, err := e.references(ctx, key)
		switch {
		case err != nil:
			return retry(fmt.Sprintf("count placement references: %v", err))
		case references > 0:
			continue
		case !dated || !named:
			unproven++
			continue
		}
		seen := client.DeleteTorrent(ctx, outcome.PlacementContext{
			Provider: key.Provider, AccountID: key.AccountID, ProviderTorrentID: key.ProviderTorrentID,
			AddedAt: torrent.AddedAt,
		})
		if seen.Kind() != outcome.ObsConfirmedAbsent {
			return retry(fmt.Sprintf("the torrent %q of an interrupted add is not deleted: %s: %s",
				key.ProviderTorrentID, seen.Kind(), seen.Reason()))
		}
		removed++
	}
	if removed == 0 && unproven == 0 && !held.Intent.PlacementAddedAt.IsZero() {
		if settleAt := held.Intent.PlacementAddedAt.Add(reconcileMinAge); e.now().Before(settleAt) {
			return deferUntil(settleAt, "waiting for any late provider listing before settling the add")
		}
	}
	if unproven > 0 {
		e.describe(e.log.Warn(), held).Int("torrents", unproven).
			Msg("Left unreferenced torrents alone: the provider does not say which add made them")
	}
	return ack(fmt.Sprintf("%d torrents of the interrupted add were deleted, %d could not be told apart",
		removed, unproven))
}
