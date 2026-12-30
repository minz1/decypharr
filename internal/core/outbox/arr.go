package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type ArrClient interface {
	FailGrab(ctx context.Context, request arr.FailGrabRequest) arr.DeliveryResult
	ImportedFiles(ctx context.Context, downloadID string) ([]arr.ImportedFile, arr.DeliveryResult)
	Reacquire(ctx context.Context, request arr.ReacquireRequest) arr.DeliveryResult
	RestoreMonitoring(ctx context.Context, episodeIDs []int) arr.DeliveryResult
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
	if current := e.stillFailed(ctx, held.ID); !current.Done() {
		return fromDelivery(current)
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
		Confirm: func(ctx context.Context) arr.DeliveryResult { return e.stillFailed(ctx, held.ID) },
	}))
}

func (e *Executor) stillFailed(ctx context.Context, intentID int64) arr.DeliveryResult {
	current, err := e.store.ArrFailStillCurrent(ctx, intentID)
	switch {
	case err != nil:
		return arr.DeliveryResult{Kind: arr.Retryable, Reason: fmt.Sprintf("check the failure is current: %v", err)}
	case !current:
		return arr.DeliveryResult{Kind: arr.Withdrawn, Reason: "the grab moved on from this failure"}
	}
	return arr.DeliveryResult{Kind: arr.Delivered}
}

func (e *Executor) reacquire(ctx context.Context, held store.OutboxIntent) decision {
	intent := held.Intent
	client, _, configured := e.arrOf(intent.Arr)
	if !configured {
		return cancel("the arr is not configured")
	}
	var progress arr.ReacquireProgress
	if held.CheckpointJSON != "" {
		if err := json.Unmarshal([]byte(held.CheckpointJSON), &progress); err != nil {
			return dead(fmt.Sprintf("read the checkpoint: %v", err))
		}
	}
	if !progress.Deleted {
		var stop decision
		var stopped bool
		if progress, stop, stopped = e.beforeDelete(ctx, client, held, progress); stopped {
			return stop
		}
	}
	return fromDelivery(client.Reacquire(ctx, arr.ReacquireRequest{
		Progress: progress,
		Save:     e.checkpoint(held.ID),
		Confirm: func(ctx context.Context, current arr.ReacquireProgress) arr.DeliveryResult {
			return e.confirmReacquire(ctx, client, held, current)
		},
	}))
}

func (e *Executor) confirmReacquire(
	ctx context.Context, client ArrClient, held store.OutboxIntent, progress arr.ReacquireProgress,
) arr.DeliveryResult {
	_, _, stale, err := e.libraryFileState(ctx, held)
	if err != nil {
		return arr.DeliveryResult{Kind: arr.Retryable, Reason: fmt.Sprintf("read the library item: %v", err)}
	}
	if stale != "" {
		if restored := client.RestoreMonitoring(ctx, progress.MonitoredIDs); !restored.Done() {
			return restored
		}
		return arr.DeliveryResult{Kind: arr.Withdrawn, Reason: stale}
	}
	return arr.DeliveryResult{Kind: arr.Delivered}
}

func (e *Executor) libraryFileState(
	ctx context.Context, held store.OutboxIntent,
) (store.LibraryItemSnapshot, int, string, error) {
	intent := held.Intent
	item, found, err := e.store.GetLibraryItem(ctx, intent.ItemID)
	if err != nil {
		return store.LibraryItemSnapshot{}, -1, "", err
	}
	current, _, err := e.store.GetIntent(ctx, held.ID)
	if err != nil {
		return store.LibraryItemSnapshot{}, -1, "", err
	}
	at := slices.IndexFunc(item.Files, func(f store.LibraryFileSnapshot) bool { return f.ID == intent.FileID })
	switch {
	case !found || at < 0:
		return item, -1, "the library file is gone", nil
	case item.Files[at].Deleted:
		return item, at, "the library file was deleted", nil
	case !item.Bad:
		return item, at, "the library item recovered", nil
	case current.Intent.Recovered:
		return item, at, "the library file recovered from this failure", nil
	case !servedAs(item, intent):
		return item, at, "the library item has another source than the one that failed", nil
	}
	return item, at, "", nil
}

func servedAs(item store.LibraryItemSnapshot, intent grab.Intent) bool {
	samePlacement := !intent.LibraryPlacement.Named() || intent.LibraryPlacement == item.Active
	return samePlacement && (intent.NZBMetaID == "" || intent.NZBMetaID == item.NZBMetaID)
}

func (e *Executor) beforeDelete(
	ctx context.Context, client ArrClient, held store.OutboxIntent, progress arr.ReacquireProgress,
) (arr.ReacquireProgress, decision, bool) {
	intent := held.Intent
	item, at, stale, err := e.libraryFileState(ctx, held)
	if err != nil {
		return progress, retry(fmt.Sprintf("read the library item: %v", err)), true
	}
	if stale != "" {
		if restored := client.RestoreMonitoring(ctx, progress.MonitoredIDs); !restored.Done() {
			return progress, fromDelivery(restored), true
		}
		return progress, cancel(stale), true
	}
	state, err := e.breaker.Check(ctx, intent.TargetBucket())
	if err != nil {
		return progress, retry(fmt.Sprintf("read the breaker sightings: %v", err)), true
	}
	if state.Tripped {
		open := fmt.Sprintf("the circuit breaker is open: %d distinct sightings", state.Distinct)
		return progress, deferUntil(state.ClearsAt, open), true
	}
	if progress.Prepared {
		return progress, decision{}, false
	}
	imports, looked := client.ImportedFiles(ctx, intent.ItemID)
	if !looked.Done() {
		return progress, fromDelivery(looked), true
	}
	progress, problem := bind(item, item.Files[at], imports)
	if problem != "" {
		return progress, dead(problem), true
	}
	return progress, decision{}, false
}

func (e *Executor) checkpoint(intentID int64) func(context.Context, arr.ReacquireProgress) arr.DeliveryResult {
	return func(ctx context.Context, progress arr.ReacquireProgress) arr.DeliveryResult {
		payload, err := json.Marshal(progress)
		var saved bool
		if err == nil {
			_, saved, err = e.store.SetIntentCheckpoint(context.WithoutCancel(ctx), intentID, string(payload), e.now())
		}
		switch {
		case err != nil:
			return arr.DeliveryResult{Kind: arr.Retryable, Reason: fmt.Sprintf("save the checkpoint: %v", err)}
		case !saved:
			return arr.DeliveryResult{Kind: arr.Withdrawn, Reason: "the intent is no longer running"}
		}
		return arr.DeliveryResult{Kind: arr.Delivered}
	}
}

func foldedPath(name string) string {
	return strings.ToLower(strings.ReplaceAll(name, `\`, "/"))
}

// anchorSet locates the item inside a historical import path. The item ID is
// the authoritative boundary; wrappers are the legacy directory names that may
// sit directly beneath it (or stand in for it when the ID is absent).
type anchorSet struct {
	id       string
	wrappers []string
}

func newAnchorSet(item store.LibraryItemSnapshot) anchorSet {
	set := anchorSet{id: foldedPath(item.ID)}
	add := func(wrapper string) {
		usable := wrapper != "" && wrapper != "." && wrapper != "/" && wrapper != set.id
		if usable && !slices.Contains(set.wrappers, wrapper) {
			set.wrappers = append(set.wrappers, wrapper)
		}
	}
	add(foldedPath(item.Name))
	add(path.Base(foldedPath(item.MountPath)))
	return set
}

func matchAnchored(dropped, rel string, anchors anchorSet) (bool, bool) {
	if anchors.id != "" {
		if _, after, ok := strings.CutLast(dropped, "/"+anchors.id+"/"); ok {
			return after == rel || slices.ContainsFunc(anchors.wrappers, func(wrapper string) bool {
				return after == wrapper+"/"+rel
			}), true
		}
	}
	anchored := false
	for _, wrapper := range anchors.wrappers {
		if _, after, ok := strings.CutLast(dropped, "/"+wrapper+"/"); ok {
			anchored = true
			if after == rel {
				return true, true
			}
		}
	}
	return false, anchored
}

func commonImportDir(imports []arr.ImportedFile) string {
	var root []string
	for i, imp := range imports {
		dir := path.Dir(foldedPath(imp.DroppedPath))
		parts := strings.Split(dir, "/")
		if i == 0 {
			root = parts
			continue
		}
		limit := min(len(root), len(parts))
		keep := 0
		for keep < limit && root[keep] == parts[keep] {
			keep++
		}
		root = root[:keep]
	}
	if len(root) == 0 {
		return ""
	}
	joined := strings.Join(root, "/")
	if joined == "" || joined == "." {
		return ""
	}
	return strings.TrimSuffix(joined, "/") + "/"
}

func names(dropped, rel, commonDir string, anchors anchorSet) bool {
	if matched, anchored := matchAnchored(dropped, rel, anchors); anchored {
		return matched
	}
	if !strings.Contains(rel, "/") {
		if commonDir != "" && strings.HasPrefix(dropped, commonDir) {
			return strings.TrimPrefix(dropped, commonDir) == rel
		}
		return path.Base(dropped) == rel
	}
	return dropped == rel || strings.HasSuffix(dropped, "/"+rel)
}

func candidates(relPath string) []string {
	rel := foldedPath(relPath)
	out := []string{rel}
	if short := foldedPath(strmPath(relPath, false)); short != rel {
		out = append(out, short)
	}
	if full := foldedPath(strmPath(relPath, true)); !slices.Contains(out, full) {
		out = append(out, full)
	}
	return out
}

func strmPath(relPath string, keepExt bool) string {
	dir, base := path.Split(strings.ReplaceAll(relPath, `\`, "/"))
	if !keepExt {
		if ext := path.Ext(base); ext != "" {
			base = strings.TrimSuffix(base, ext)
		}
	}
	return dir + base + ".strm"
}

func claimedByOther(
	files []store.LibraryFileSnapshot, fileID, dropped, matched string,
) bool {
	return slices.ContainsFunc(files, func(other store.LibraryFileSnapshot) bool {
		if other.ID == fileID {
			return false
		}
		return slices.ContainsFunc(candidates(other.RelPath), func(claim string) bool {
			return len(claim) >= len(matched) && (dropped == claim || strings.HasSuffix(dropped, "/"+claim))
		})
	})
}

func matchesAnyCandidate(
	item store.LibraryItemSnapshot, fileID string, wanted []string, dropped, commonDir string, anchors anchorSet,
) bool {
	return slices.ContainsFunc(wanted, func(candidate string) bool {
		return names(dropped, candidate, commonDir, anchors) && !claimedByOther(item.Files, fileID, dropped, candidate)
	})
}

func bind(
	item store.LibraryItemSnapshot, file store.LibraryFileSnapshot, imports []arr.ImportedFile,
) (arr.ReacquireProgress, string) {
	wanted := candidates(file.RelPath)
	anchors := newAnchorSet(item)
	commonDir := commonImportDir(imports)
	named := slices.DeleteFunc(slices.Clone(imports), func(i arr.ImportedFile) bool {
		return !matchesAnyCandidate(item, file.ID, wanted, foldedPath(i.DroppedPath), commonDir, anchors)
	})
	if len(named) == 0 {
		return arr.ReacquireProgress{}, "the arr history shows no import of " + file.RelPath
	}
	newest := named[0]
	for _, candidate := range named {
		if foldedPath(candidate.DroppedPath) != foldedPath(newest.DroppedPath) {
			return arr.ReacquireProgress{}, "the arr imported several files that could be " + file.RelPath
		}
		if candidate.HistoryID > newest.HistoryID {
			newest = candidate
		}
	}
	progress := arr.ReacquireProgress{FileID: newest.FileID}
	for _, imported := range imports {
		if imported.FileID == newest.FileID && !slices.Contains(progress.MediaIDs, imported.MediaID) {
			progress.MediaIDs = append(progress.MediaIDs, imported.MediaID)
		}
	}
	slices.Sort(progress.MediaIDs)
	return progress, ""
}
