package runtime

import (
	"cmp"
	"context"
	"slices"
	"sync"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const linkRefused = "link refused: "

type refusals struct {
	mu      sync.Mutex
	buckets map[string]map[string]bool
}

func (f *refusals) add(grabID, bucket string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.buckets[grabID] == nil {
		f.buckets[grabID] = map[string]bool{}
	}
	f.buckets[grabID][bucket] = true
}

func (f *refusals) has(grabID, bucket string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buckets[grabID][bucket]
}

func (f *refusals) forget(grabID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.buckets, grabID)
}

func (r *Runtime) askable(snapshot store.GrabSnapshot, pin string) []provider.Client {
	open := slices.DeleteFunc(r.candidates(pin), func(client provider.Client) bool {
		return r.refusals.has(snapshot.State.ID, bucketOf(client))
	})
	tried := func(client provider.Client) int {
		if slices.ContainsFunc(snapshot.Placements, func(placement store.PlacementSnapshot) bool {
			return placement.Ref.Key().Bucket() == bucketOf(client)
		}) {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(open, func(a, b provider.Client) int { return cmp.Compare(tried(a), tried(b)) })
	return open
}

func (r *Runtime) passOver(snapshot store.GrabSnapshot, bucket string) bool {
	another := slices.ContainsFunc(r.askable(snapshot, api.DecodePayload(snapshot).Provider),
		func(client provider.Client) bool { return bucketOf(client) != bucket })
	if another {
		r.refusals.add(snapshot.State.ID, bucket)
	}
	return another
}

func largestLink(filesJSON string) string {
	files, err := provider.DecodeFiles(filesJSON)
	if err != nil {
		return ""
	}
	var chosen provider.File
	for _, file := range files {
		if file.Link != "" && (chosen.Link == "" || file.Size > chosen.Size) {
			chosen = file
		}
	}
	return chosen.Link
}

func (r *Runtime) checkLink(
	ctx context.Context, client provider.Client, snapshot store.GrabSnapshot, placement outcome.PlacementContext,
	filesJSON string, ready outcome.Observation,
) (outcome.Observation, bool) {
	link := largestLink(filesJSON)
	if link == "" {
		return ready, false
	}
	_, resolved := client.ResolveLink(ctx, placement, link)
	switch resolved.Kind() {
	case outcome.ObsAccountError:
		return resolved, false
	case outcome.ObsConfirmedAbsent:
		return outcome.ConfirmedAbsent(placement, resolved.Reason()), true
	case outcome.ObsProviderRejected:
		if len(snapshot.Placements) < r.config.Limits.Placements && r.passOver(snapshot, bucketOf(client)) {
			return outcome.ConfirmedAbsent(placement, resolved.Reason()), true
		}
		return resolved, false
	case outcome.ObsInvalid, outcome.ObsQueued, outcome.ObsDownloading, outcome.ObsFinalizingNoLinks,
		outcome.ObsReady, outcome.ObsNotYetVisible, outcome.ObsThrottled, outcome.ObsTransientError:
	}
	return ready, false
}
