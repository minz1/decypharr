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
	Broken    []string
	Recovered []string
	Unknown   []string
	Tripped   []string
}

type finding struct {
	item    store.LibraryItemSnapshot
	broken  []FileHealth
	healthy bool
	owed    []store.OutboxIntent
}

func (r *Runtime) Repair(
	ctx context.Context, source store.SightingSource, itemIDs ...string,
) (RepairReport, error) {
	if r.config.Prober == nil {
		return RepairReport{}, errors.New("repair: no prober is configured")
	}
	r.repairing.Lock()
	defer r.repairing.Unlock()
	report := RepairReport{RunID: rand.Text()}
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
	var problems []error
	for i := range found {
		problems = append(problems, r.sight(ctx, source, &found[i], &report))
	}
	for _, seen := range found {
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
	wanted, good := 0, 0
	for _, file := range item.Files {
		if file.Deleted {
			continue
		}
		wanted++
		switch health[file.ID].Health() {
		case HealthGood:
			good++
		case HealthBroken:
			out.broken = append(out.broken, health[file.ID])
		case HealthUnknown:
		}
	}
	out.healthy = wanted > 0 && good == wanted
	return out
}

func (r *Runtime) sight(
	ctx context.Context, source store.SightingSource, seen *finding, report *RepairReport,
) error {
	if len(seen.broken) == 0 {
		return nil
	}
	item := seen.item
	owner, known := r.config.Profiles.ByCategory(item.Category)
	if !known || owner.Arr == nil {
		return nil
	}
	servedBy := cmp.Or(item.Active.Provider, usenetScope)
	occurrence, asked, err := r.asked(ctx, item, report.RunID)
	if err != nil {
		return err
	}
	for _, file := range seen.broken {
		intent := grab.ReacquireLibraryFile(owner.Name, servedBy, item.ID, file.FileID(), occurrence, file.Reason())
		if !asked[file.FileID()] {
			seen.owed = append(seen.owed, store.OutboxIntent{Intent: intent, CreatedAt: r.now()})
		}
	}
	bucket := grab.ReacquireLibraryFile(
		owner.Name, servedBy, item.ID, seen.broken[0].FileID(), occurrence, "").TargetBucket()
	state, err := r.Breaker().Record(ctx, store.BreakerSighting{
		Bucket: bucket, Source: source, RunID: report.RunID, ItemID: item.ID, Provider: servedBy,
		PlacementID: cmp.Or(item.Active.ProviderTorrentID, item.NZBMetaID), Reason: seen.broken[0].Reason(),
	})
	if err != nil {
		return err
	}
	if state.Tripped && !slices.Contains(report.Tripped, bucket) {
		report.Tripped = append(report.Tripped, bucket)
	}
	return nil
}

func (r *Runtime) asked(
	ctx context.Context, item store.LibraryItemSnapshot, runID string,
) (string, map[string]bool, error) {
	fresh := "repair:" + runID
	if !item.Bad {
		return fresh, nil, nil
	}
	held, err := r.store.ListIntents(ctx, store.OutboxFilter{
		ItemID: item.ID, Kinds: []grab.IntentKind{grab.IntentArrReacquire},
	})
	if err != nil || len(held) == 0 {
		return fresh, nil, err
	}
	occurrence := held[len(held)-1].Intent.Occurrence
	files := map[string]bool{}
	for _, intent := range held {
		if intent.Intent.Occurrence == occurrence {
			files[intent.Intent.FileID] = true
		}
	}
	return occurrence, files, nil
}

func (r *Runtime) record(ctx context.Context, seen finding, report *RepairReport) error {
	item, broken := seen.item, len(seen.broken) > 0
	switch {
	case broken:
		report.Broken = append(report.Broken, item.ID)
		if item.Bad && len(seen.owed) == 0 {
			return nil
		}
	case !seen.healthy:
		report.Unknown = append(report.Unknown, item.ID)
		return nil
	case !item.Bad:
		return nil
	}
	defer r.items.lock(item.ID)()
	_, err := r.store.MarkLibraryItemBad(
		ctx, item.ID, broken, item.UpdatedAt, latest(r.now(), item.UpdatedAt), seen.owed...)
	if err != nil {
		return err
	}
	if !broken {
		report.Recovered = append(report.Recovered, item.ID)
	}
	r.log.Info().Str("item_id", item.ID).Str("name", item.Name).Bool("bad", broken).Str("run_id", report.RunID).
		Int("broken_files", len(seen.broken)).Int("reacquires", len(seen.owed)).Msg("A library item changed health")
	r.executor.Wake()
	r.changes.announce(LibraryChange{Changed: []string{item.ID}})
	return nil
}
