package outbox

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type ArrClient interface {
	FailGrab(ctx context.Context, request arr.FailGrabRequest) arr.DeliveryResult
	ImportedFiles(ctx context.Context, downloadID string) ([]arr.ImportedFile, arr.DeliveryResult)
	Reacquire(ctx context.Context, request arr.ReacquireRequest) arr.DeliveryResult
}

func (e *Executor) arrOf(name string) (ArrClient, profile.ArrConfig, bool) {
	found, ok := e.profiles.ByName(name)
	if !ok || found.Arr == nil {
		return nil, profile.ArrConfig{}, false
	}
	client := e.arrs[found.Name]
	return client, *found.Arr, client != nil
}

func (e *Executor) arrFail(ctx context.Context, held store.OutboxIntent) decision {
	intent := held.Intent
	current, err := e.store.ArrFailStillCurrent(ctx, held.ID)
	if err != nil {
		return retry(fmt.Sprintf("check the failure is current: %v", err))
	}
	if !current {
		return cancel("the grab moved on from this failure")
	}
	client, config, configured := e.arrOf(intent.Arr)
	switch {
	case !configured:
		return cancel("the arr is not configured")
	case !config.AutoFailBadReleases:
		return cancel("the arr does not auto-fail bad releases")
	case !arr.AuthorizesBlocklist(intent.Verdict):
		return cancel("no verdict authorizes a blocklist")
	}
	return fromDelivery(client.FailGrab(ctx, arr.FailGrabRequest{
		DownloadID: intent.DownloadID, Verdict: intent.Verdict,
	}))
}

func (e *Executor) reacquire(ctx context.Context, held store.OutboxIntent) decision {
	intent := held.Intent
	client, _, configured := e.arrOf(intent.Arr)
	if !configured {
		return cancel("the arr is not configured")
	}
	state, err := e.breaker.Check(ctx, intent.TargetBucket())
	if err != nil {
		return retry(fmt.Sprintf("read the breaker sightings: %v", err))
	}
	if state.Tripped {
		open := fmt.Sprintf("the circuit breaker is open: %d distinct sightings", state.Distinct)
		return deferUntil(state.ClearsAt, open)
	}
	file, found, err := e.store.GetLibraryFile(ctx, intent.FileID)
	if err != nil {
		return retry(fmt.Sprintf("read the library file: %v", err))
	}
	if !found || file.ItemID != intent.ItemID {
		return cancel("the library file is gone")
	}
	imports, looked := client.ImportedFiles(ctx, intent.ItemID)
	if !looked.Done() {
		return fromDelivery(looked)
	}
	request, problem := bind(file, imports)
	if problem != "" {
		return dead(problem)
	}
	return fromDelivery(client.Reacquire(ctx, request))
}

func bind(file store.LibraryFileSnapshot, imports []arr.ImportedFile) (arr.ReacquireRequest, string) {
	slashed := func(name string) string { return strings.ReplaceAll(name, `\`, "/") }
	named := slices.DeleteFunc(slices.Clone(imports), func(i arr.ImportedFile) bool {
		return path.Base(slashed(i.DroppedPath)) != path.Base(file.RelPath)
	})
	exact := slices.DeleteFunc(slices.Clone(named), func(i arr.ImportedFile) bool {
		return !strings.HasSuffix(slashed(i.DroppedPath), "/"+file.RelPath)
	})
	if len(exact) > 0 {
		named = exact
	}
	if len(named) == 0 {
		return arr.ReacquireRequest{}, "the arr history shows no import of " + file.RelPath
	}
	newest := named[0]
	for _, candidate := range named {
		if candidate.DroppedPath != newest.DroppedPath {
			return arr.ReacquireRequest{}, "the arr imported several files that could be " + file.RelPath
		}
		if candidate.HistoryID > newest.HistoryID {
			newest = candidate
		}
	}
	request := arr.ReacquireRequest{FileID: newest.FileID}
	for _, imported := range imports {
		if imported.FileID == newest.FileID && !slices.Contains(request.MediaIDs, imported.MediaID) {
			request.MediaIDs = append(request.MediaIDs, imported.MediaID)
		}
	}
	slices.Sort(request.MediaIDs)
	return request, ""
}
