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
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	files := make([]store.LibraryFile, 0, len(item.Files))
	for _, file := range item.Files {
		files = append(files, file.LibraryFile)
	}
	published, err := r.store.PublishLibraryItem(bounded, store.PublishLibraryItemParams{
		ID: item.ID, Protocol: item.Protocol, Name: item.Name, Category: item.Category, MountPath: item.MountPath,
		Active: placement.Key, Files: files, Placements: []store.LibraryPlacement{placement},
		PublishedAt: latest(r.now(), item.UpdatedAt), ExpectedUpdatedAt: item.UpdatedAt,
	})
	if err != nil {
		return SwitchResult{}, err
	}
	r.log.Info().Str("item_id", item.ID).Str("from", item.Active.Bucket()).Str("to", placement.Key.Bucket()).
		Msg("A library item switched provider")
	return r.retireSpares(bounded, published)
}

func (r *Runtime) retireSpares(ctx context.Context, item store.LibraryItemSnapshot) (SwitchResult, error) {
	defer r.changes.announce(LibraryChange{Changed: []string{item.ID}})
	defer r.executor.Wake()
	out := SwitchResult{Item: item}
	for _, spare := range item.Placements {
		if spare.Key == item.Active {
			continue
		}
		after, err := r.store.RemoveLibraryPlacement(
			ctx, item.ID, spare.Key, "replaced by another provider", out.Item.UpdatedAt,
			latest(r.now(), out.Item.UpdatedAt))
		if err != nil {
			return out, fmt.Errorf("the item switched, but the replaced placement is kept: %w", err)
		}
		out.Item, out.Retired = after, append(out.Retired, spare.Key)
	}
	return out, nil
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
		bounded, cancel := context.WithTimeout(ctx, r.timing.PollTimeout)
		polled := target.Poll(bounded, placedAt(held.Key, held.DownloadedAt, item.CreatedAt))
		cancel()
		if polled.Observation.Kind() == outcome.ObsReady && covers(polled.FilesJSON, item.Files) {
			return store.LibraryPlacement{
				Key: held.Key, FilesJSON: polled.FilesJSON, DownloadedAt: held.DownloadedAt,
			}, nil
		}
	}
	return r.place(ctx, item, target)
}

func (r *Runtime) place(
	ctx context.Context, item store.LibraryItemSnapshot, target provider.Client,
) (store.LibraryPlacement, error) {
	result := r.submitAcross(ctx, provider.SubmitRequest{
		InfoHash: item.ID, Name: item.Name, Category: item.Category,
	}, []provider.Client{target}, "")
	unwanted := result.Leftovers
	ready := result.Accepted() && result.Observation.Kind() == outcome.ObsReady
	usable := ready && covers(result.FilesJSON, item.Files)
	if result.Accepted() && !usable {
		unwanted = append(unwanted, result.Placement)
	}
	now := r.now()
	dropped := r.discard(ctx, item.ID, unwanted, now)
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
	if err := r.discard(ctx, item.ID, accepted, now.Add(r.timing.SwitchGrace)); err != nil {
		return store.LibraryPlacement{}, err
	}
	return store.LibraryPlacement{Key: keyOf(result.Placement), FilesJSON: result.FilesJSON, DownloadedAt: now}, nil
}

func (r *Runtime) discard(
	ctx context.Context, itemID string, unwanted []outcome.PlacementContext, due time.Time,
) error {
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	var problems []error
	for _, placement := range unwanted {
		now := r.now()
		intent := grab.DeleteLibraryPlacement(itemID, fmt.Sprintf("switch:%d", now.UnixNano()), keyOf(placement),
			"added for a provider switch that did not happen")
		intent.PlacementAddedAt = placement.AddedAt
		_, err := r.store.EnqueueIntent(bounded, store.OutboxIntent{Intent: intent, CreatedAt: now, NextAttemptAt: due})
		problems = append(problems, err)
	}
	r.executor.Wake()
	return errors.Join(problems...)
}

func covers(filesJSON string, wanted []store.LibraryFileSnapshot) bool {
	offered, err := provider.DecodeFiles(filesJSON)
	if err != nil {
		return false
	}
	for _, file := range wanted {
		if file.Deleted {
			continue
		}
		matched := false
		for _, candidate := range offered {
			named := candidate.Name == file.Name || candidate.Path == file.RelPath
			sized := candidate.Size <= 0 || file.SizeBytes <= 0 || candidate.Size == file.SizeBytes
			matched = matched || named && sized
		}
		if !matched {
			return false
		}
	}
	return true
}
