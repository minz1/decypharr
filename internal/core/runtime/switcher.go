package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
)

type SwitchResult struct {
	Item    store.LibraryItemSnapshot
	Retired []grab.PlacementKey
}

func (r *Runtime) SwitchProvider(ctx context.Context, itemID, providerName, accountID string) (SwitchResult, error) {
	defer r.items.lock(itemID)()
	out, err := r.switchProvider(ctx, itemID, providerName, accountID)
	if err != nil {
		return out, fmt.Errorf("switch library item %s to %s: %w", itemID, providerName, err)
	}
	return out, nil
}

func (r *Runtime) switchProvider(
	ctx context.Context, itemID, providerName, accountID string,
) (SwitchResult, error) {
	item, found, err := r.store.GetLibraryItem(ctx, itemID)
	switch {
	case err != nil:
		return SwitchResult{}, err
	case !found:
		return SwitchResult{}, errors.New("there is no such item")
	case item.Protocol != grab.ProtocolTorrent:
		return SwitchResult{}, errors.New("only a torrent has a debrid provider")
	}
	target, err := r.switchTarget(providerName, accountID)
	if err != nil {
		return SwitchResult{}, err
	}
	placement, err := r.offer(ctx, item, target)
	if err != nil {
		return SwitchResult{}, err
	}
	out := SwitchResult{}
	for _, held := range item.Placements {
		if held.Key != placement.Key {
			out.Retired = append(out.Retired, held.Key)
		}
	}
	out.Item, err = r.switchTo(ctx, item, placement, out.Retired)
	if err != nil {
		return SwitchResult{}, err
	}
	return out, nil
}

func (r *Runtime) switchTo(
	ctx context.Context, item store.LibraryItemSnapshot, to store.LibraryPlacement, retire []grab.PlacementKey,
) (store.LibraryItemSnapshot, error) {
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	switched, err := r.store.SwitchLibraryItem(bounded, store.SwitchLibraryItemParams{
		ItemID: item.ID, Placement: to, Retire: retire, Reason: "replaced by another provider",
		ExpectedUpdatedAt: item.UpdatedAt, UpdatedAt: latest(r.now(), item.UpdatedAt),
	})
	if err != nil {
		return store.LibraryItemSnapshot{}, err
	}
	r.log.Info().Str("item_id", item.ID).Str("from", item.Active.Bucket()).Str("to", to.Key.Bucket()).
		Int("retired", len(retire)).Msg("A library item switched provider")
	r.executor.Wake()
	r.changes.announce(LibraryChange{Changed: []string{item.ID}})
	return switched, nil
}

func (r *Runtime) switchTarget(providerName, accountID string) (provider.Client, error) {
	for _, client := range r.clients {
		if !strings.EqualFold(client.Provider(), providerName) || accountID != "" && client.AccountID() != accountID {
			continue
		}
		if _, paused := r.accounts.pausedUntil(bucketOf(client), r.now()); paused {
			return nil, errors.New("the provider account is paused")
		}
		return client, nil
	}
	return nil, errors.New("the provider is not configured")
}

func (r *Runtime) offer(
	ctx context.Context, item store.LibraryItemSnapshot, target provider.Client,
) (store.LibraryPlacement, error) {
	for _, held := range item.Placements {
		if held.Key.Bucket() != bucketOf(target) {
			continue
		}
		if placement, complete := r.verified(ctx, item, held.LibraryPlacement, target); complete {
			return placement, nil
		}
	}
	return r.place(ctx, item, target)
}

func (r *Runtime) verified(
	ctx context.Context, item store.LibraryItemSnapshot, held store.LibraryPlacement, client provider.Client,
) (store.LibraryPlacement, bool) {
	bounded, cancel := context.WithTimeout(ctx, r.timing.PollTimeout)
	defer cancel()
	polled := client.Poll(bounded, placedAt(held.Key, held.DownloadedAt, item.CreatedAt))
	if polled.Observation.Kind() != outcome.ObsReady || !covers(polled.FilesJSON, item.Files) {
		return store.LibraryPlacement{}, false
	}
	held.FilesJSON = polled.FilesJSON
	return held, true
}

func (r *Runtime) place(
	ctx context.Context, item store.LibraryItemSnapshot, target provider.Client,
) (store.LibraryPlacement, error) {
	result, begun := r.submitAcross(ctx, grab.AddOwner{ItemID: item.ID}, provider.SubmitRequest{
		InfoHash: item.ID, Name: item.Name, Category: item.Category,
	}, []provider.Client{target}, "")
	unwanted := result.Leftovers
	ready := result.Accepted() && result.Observation.Kind() == outcome.ObsReady
	usable := ready && covers(result.FilesJSON, item.Files)
	if result.Accepted() && !usable {
		unwanted = append(unwanted, result.Placement)
	}
	now := r.now()
	dropped := r.discard(ctx, item.ID, unwanted, now, false)
	if !usable {
		r.endAdds(ctx, begun, dropped)
	}
	switch {
	case !result.Accepted():
		return store.LibraryPlacement{}, errors.Join(
			fmt.Errorf(
				"the provider did not take it: %s: %s",
				result.Observation,
				result.Observation.Reason(),
			),
			dropped,
		)
	case !ready:
		return store.LibraryPlacement{}, errors.Join(errors.New("the provider does not have it cached"), dropped)
	case !usable:
		return store.LibraryPlacement{}, errors.Join(errors.New("the provider lacks some of its files"), dropped)
	}
	accepted := []outcome.PlacementContext{result.Placement}
	err := r.discard(ctx, item.ID, accepted, now.Add(r.timing.SwitchGrace), true)
	r.endAdds(ctx, begun, errors.Join(dropped, err))
	if err != nil {
		return store.LibraryPlacement{}, err
	}
	return store.LibraryPlacement{Key: keyOf(result.Placement), FilesJSON: result.FilesJSON, DownloadedAt: now}, nil
}

func (r *Runtime) discard(
	ctx context.Context, itemID string, unwanted []outcome.PlacementContext, due time.Time, provisional bool,
) error {
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	var problems []error
	for _, placement := range unwanted {
		now := r.now()
		intent := grab.DeleteLibraryPlacement(itemID, fmt.Sprintf("switch:%d", now.UnixNano()), keyOf(placement),
			"added for a provider switch that did not happen")
		intent.PlacementAddedAt, intent.Provisional = placement.AddedAt, provisional
		_, err := r.store.EnqueueIntent(bounded, store.OutboxIntent{Intent: intent, CreatedAt: now, NextAttemptAt: due})
		problems = append(problems, err)
	}
	r.executor.Wake()
	return errors.Join(problems...)
}
