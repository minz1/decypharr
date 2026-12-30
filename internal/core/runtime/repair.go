package runtime

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type RepairReport struct {
	RunID     string
	Checked   int
	Broken    []string
	Recovered []string
	Unknown   []string
	Missing   []string
	Switched  []string
	Tripped   []string
}

type finding struct {
	item      store.LibraryItemSnapshot
	broken    []FileHealth
	missing   []FileHealth
	good      []string
	healthy   bool
	backup    store.LibraryPlacement
	recovered []string
	owed      []store.OutboxIntent
	bucket    string
	uncounted bool
}

func (r *Runtime) Repair(
	ctx context.Context, source store.SightingSource, itemIDs ...string,
) (RepairReport, error) {
	run := r.newRepairRun(source)
	if err := r.repairs.wait(ctx, run); err != nil {
		return RepairReport{RunID: run.ID}, err
	}
	defer r.repairs.release()
	return r.runRepair(ctx, run, itemIDs)
}

func (r *Runtime) newRepairRun(source store.SightingSource) RepairRun {
	return RepairRun{ID: rand.Text(), Source: source, StartedAt: r.now()}
}

func (r *Runtime) runRepair(ctx context.Context, run RepairRun, itemIDs []string) (RepairReport, error) {
	if r.config.Prober == nil {
		return RepairReport{RunID: run.ID}, errors.New("repair: no prober is configured")
	}
	bounded, stop := context.WithCancel(ctx)
	defer stop()
	r.repairs.start(stop)
	report, err := r.repair(bounded, run.ID, run.Source, itemIDs)
	if r.config.OnRepair != nil {
		r.config.OnRepair(run, report, err)
	}
	return report, err
}

func (r *Runtime) repair(
	ctx context.Context, runID string, source store.SightingSource, itemIDs []string,
) (RepairReport, error) {
	report := RepairReport{RunID: runID}
	items, err := r.store.ListLibraryItems(ctx)
	if err != nil {
		return report, fmt.Errorf("repair: %w", err)
	}
	var found []finding
	for _, item := range items {
		if len(itemIDs) > 0 && !slices.Contains(itemIDs, item.ID) {
			continue
		}
		seen := r.probe(ctx, item)
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		found = append(found, seen)
	}
	report.Checked = len(found)
	var problems []error
	unseen := map[string]bool{}
	for i := range found {
		if err = r.sight(ctx, source, &found[i], &report); err != nil {
			problems = append(problems, err)
			found[i].uncounted, unseen[found[i].bucket] = true, true
		}
	}
	for _, seen := range found {
		if seen.uncounted || len(seen.owed) > 0 && unseen[seen.bucket] {
			r.log.Warn().Str("item_id", seen.item.ID).Str("bucket", seen.bucket).Str("run_id", report.RunID).
				Msg("Left a broken item alone: the breaker could not count every failure")
			seen.owed = nil
			if len(seen.recovered) == 0 && !seen.backup.Key.Named() {
				continue
			}
		}
		problems = append(problems, r.record(ctx, seen, &report))
	}
	return report, errors.Join(problems...)
}

func (r *Runtime) probe(ctx context.Context, item store.LibraryItemSnapshot) finding {
	bounded, cancel := context.WithTimeout(ctx, r.timing.ProbeTimeout)
	defer cancel()
	health := map[string]FileHealth{}
	for _, file := range r.config.Prober.Probe(bounded, item) {
		health[file.FileID()] = file
	}
	out := finding{item: item}
	wanted := 0
	for _, file := range item.Files {
		if file.Deleted {
			continue
		}
		wanted++
		switch health[file.ID].Health() {
		case HealthGood:
			out.good = append(out.good, file.ID)
		case HealthBroken:
			out.broken = append(out.broken, health[file.ID])
		case HealthMissing:
			out.missing = append(out.missing, health[file.ID])
		case HealthUnknown:
		}
	}
	out.healthy = wanted > 0 && len(out.good) == wanted
	if len(out.broken)+len(out.missing) > 0 {
		out.backup = r.backup(ctx, item)
	}
	return out
}

func (r *Runtime) backup(ctx context.Context, item store.LibraryItemSnapshot) store.LibraryPlacement {
	for _, held := range item.Placements {
		client, known := r.client(held.Key.Bucket())
		if held.Key == item.Active || !known {
			continue
		}
		if _, paused := r.accounts.pausedUntil(held.Key.Bucket(), r.now()); paused {
			continue
		}
		if placement, complete := r.verified(ctx, item, held.LibraryPlacement, client); complete {
			return placement
		}
	}
	return store.LibraryPlacement{}
}

func (r *Runtime) sight(
	ctx context.Context, source store.SightingSource, seen *finding, report *RepairReport,
) error {
	item := seen.item
	brokenFiles, requested := askedFiles(item)
	for _, fileID := range seen.good {
		if brokenFiles[fileID] || requested[fileID] {
			seen.recovered = append(seen.recovered, fileID)
		}
	}
	for _, file := range seen.missing {
		if (brokenFiles[file.FileID()] || requested[file.FileID()]) && !slices.Contains(seen.recovered, file.FileID()) {
			seen.recovered = append(seen.recovered, file.FileID())
		}
	}
	owner, known := r.config.Profiles.ByCategory(item.Category)
	if len(seen.broken) == 0 || !known || owner.Arr == nil {
		return nil
	}
	servedBy := cmp.Or(item.Active.Provider, usenetScope)
	for _, file := range seen.broken {
		intent := grab.ReacquireLibraryFile(
			owner.Name, servedBy, item.ID, file.FileID(), "repair:"+report.RunID, file.Reason())
		intent.LibraryPlacement, intent.NZBMetaID = item.Active, item.NZBMetaID
		seen.bucket = intent.TargetBucket()
		if !requested[file.FileID()] && !seen.backup.Key.Named() {
			seen.owed = append(seen.owed, store.OutboxIntent{Intent: intent, CreatedAt: r.now()})
		}
	}
	state, err := r.Breaker().Record(ctx, store.BreakerSighting{
		Bucket: seen.bucket, Source: source, RunID: report.RunID, ItemID: item.ID, Provider: servedBy,
		PlacementID: cmp.Or(item.Active.ProviderTorrentID, item.NZBMetaID), Reason: seen.broken[0].Reason(),
	})
	if err != nil {
		return err
	}
	if state.Tripped && !slices.Contains(report.Tripped, seen.bucket) {
		report.Tripped = append(report.Tripped, seen.bucket)
	}
	return nil
}

func askedFiles(item store.LibraryItemSnapshot) (map[string]bool, map[string]bool) {
	broken := map[string]bool{}
	requested := map[string]bool{}
	if !item.Bad {
		return broken, requested
	}
	for _, file := range item.Files {
		if file.Deleted {
			continue
		}
		if file.Broken {
			broken[file.ID] = true
		}
		if !file.ReacquireRequestedAt.IsZero() {
			requested[file.ID] = true
		}
	}
	return broken, requested
}

func brokenFilesChanged(item store.LibraryItemSnapshot, broken []store.BrokenLibraryFile) bool {
	if len(broken) == 0 {
		return false
	}
	existing := make(map[string]store.LibraryFileSnapshot, len(item.Files))
	for _, file := range item.Files {
		if !file.Deleted {
			existing[file.ID] = file
		}
	}
	for _, file := range broken {
		prev, found := existing[file.FileID]
		if !found {
			continue
		}
		if !prev.Broken || (file.Reason != "" && prev.BrokenReason != file.Reason) {
			return true
		}
	}
	return false
}

func (r *Runtime) record(ctx context.Context, seen finding, report *RepairReport) error {
	item, broken := seen.item, len(seen.broken) > 0
	defer r.items.lock(item.ID)()
	if seen.backup.Key.Named() {
		if _, err := r.switchTo(ctx, item, seen.backup, nil); err != nil {
			return err
		}
		report.Switched = append(report.Switched, item.ID)
		return nil
	}
	switch {
	case broken:
		report.Broken = append(report.Broken, item.ID)
	case len(seen.missing) > 0:
		report.Missing = append(report.Missing, item.ID)
		r.log.Warn().Str("item_id", item.ID).Str("name", item.Name).Int("missing_files", len(seen.missing)).
			Str("run_id", report.RunID).Msg("The provider no longer lists some files of a library item")
	case !seen.healthy:
		report.Unknown = append(report.Unknown, item.ID)
	}
	brokenFiles := make([]store.BrokenLibraryFile, 0, len(seen.broken))
	for _, file := range seen.broken {
		brokenFiles = append(brokenFiles, store.BrokenLibraryFile{
			FileID: file.FileID(), Reason: file.Reason(),
		})
	}
	bad := broken || item.Bad && !seen.healthy
	if bad == item.Bad && len(seen.owed)+len(seen.recovered) == 0 && !brokenFilesChanged(item, brokenFiles) {
		return nil
	}
	if _, err := r.store.RecordLibraryHealth(ctx, store.LibraryHealth{
		ItemID: item.ID, Bad: bad, Broken: brokenFiles, Healthy: seen.recovered,
		ExpectedUpdatedAt: item.UpdatedAt, UpdatedAt: latest(r.now(), item.UpdatedAt), Owed: seen.owed,
	}); err != nil {
		return err
	}
	if !bad {
		report.Recovered = append(report.Recovered, item.ID)
	}
	r.log.Info().Str("item_id", item.ID).Str("name", item.Name).Bool("bad", bad).Str("run_id", report.RunID).
		Int("broken_files", len(seen.broken)).Int("reacquires", len(seen.owed)).
		Int("recovered_files", len(seen.recovered)).Msg("A library item changed health")
	r.executor.Wake()
	r.changes.announce(LibraryChange{Changed: []string{item.ID}})
	return nil
}
