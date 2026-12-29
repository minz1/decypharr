package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type Reference uint8

const (
	ReferenceUnknown Reference = iota
	Referenced
	Unreferenced
)

type ReferenceChecker interface {
	References(ctx context.Context, items []store.LibraryItemSnapshot) (map[string]Reference, error)
}

type PruneReport struct {
	Marked  []string
	Cleared []string
	Retired []string
	Unknown []string
}

func (r *Runtime) prunes() bool { return r.config.References != nil && r.timing.PruneRetention > 0 }

func (r *Runtime) Prune(ctx context.Context) (PruneReport, error) {
	if !r.prunes() {
		return PruneReport{}, errors.New("prune: a reference checker and a retention are required")
	}
	r.pruning.Lock()
	defer r.pruning.Unlock()
	report, err := r.prune(ctx)
	if r.config.OnPrune != nil && ctx.Err() == nil {
		r.config.OnPrune(report, err)
	}
	return report, err
}

func (r *Runtime) prune(ctx context.Context) (PruneReport, error) {
	items, err := r.store.ListLibraryItems(ctx)
	if err != nil {
		return PruneReport{}, fmt.Errorf("prune: %w", err)
	}
	seen, err := r.references(ctx, items)
	if err != nil {
		return PruneReport{}, fmt.Errorf("prune: %w", err)
	}
	var report PruneReport
	var problems []error
	for _, item := range items {
		if err = ctx.Err(); err != nil {
			return report, errors.Join(append(problems, err)...)
		}
		switch seen[item.ID] {
		case ReferenceUnknown:
			report.Unknown = append(report.Unknown, item.ID)
		case Referenced:
			problems = append(problems, r.referenced(ctx, item.ID, &report))
		case Unreferenced:
			problems = append(problems, r.pruneItem(ctx, item.ID, &report))
		}
	}
	return report, errors.Join(problems...)
}

func (r *Runtime) references(
	ctx context.Context, items []store.LibraryItemSnapshot,
) (map[string]Reference, error) {
	seen, err := r.config.References.References(ctx, items)
	if err != nil {
		return nil, fmt.Errorf("check the references: %w", err)
	}
	grabs, err := r.store.ListGrabs(ctx, store.GrabFilter{})
	if err != nil {
		return nil, err
	}
	out := make(map[string]Reference, len(items))
	for _, item := range items {
		out[item.ID] = seen[item.ID]
	}
	for _, snapshot := range grabs {
		st := snapshot.State
		if _, listed := out[st.LookupKey]; listed && st.Phase != grab.PhaseFailed && st.Phase != grab.PhaseDeleting {
			out[st.LookupKey] = Referenced
		}
	}
	return out, nil
}

func (r *Runtime) referenced(ctx context.Context, itemID string, report *PruneReport) error {
	cleared, err := r.store.ClearUnreferenced(ctx, itemID)
	if cleared {
		report.Cleared = append(report.Cleared, itemID)
	}
	return err
}

func (r *Runtime) pruneItem(ctx context.Context, itemID string, report *PruneReport) error {
	defer r.items.lock(itemID)()
	entry, err := r.store.MarkUnreferenced(ctx, itemID, r.now())
	if err != nil {
		return err
	}
	expired := r.now().Add(-r.timing.PruneRetention)
	if entry.UnreferencedSince.After(expired) {
		report.Marked = append(report.Marked, itemID)
		return nil
	}
	item, found, err := r.store.GetLibraryItem(ctx, itemID)
	if err != nil || !found {
		return err
	}
	again, err := r.references(ctx, []store.LibraryItemSnapshot{item})
	if err != nil {
		return err
	}
	switch again[itemID] {
	case Referenced:
		return r.referenced(ctx, itemID, report)
	case ReferenceUnknown:
		report.Unknown = append(report.Unknown, itemID)
		return nil
	case Unreferenced:
	}
	retired, err := r.store.PruneLibraryItem(ctx, store.PruneLibraryItemParams{
		ItemID: itemID, ExpectedUpdatedAt: item.UpdatedAt, UnreferencedBefore: expired, At: r.now(),
		Reason: "nothing has referred to the library item within the retention",
	})
	if err != nil {
		return err
	}
	if !retired {
		report.Marked = append(report.Marked, itemID)
		return nil
	}
	report.Retired = append(report.Retired, itemID)
	r.log.Info().Str("item_id", itemID).Str("name", item.Name).Time("unreferenced_since", entry.UnreferencedSince).
		Msg("Retired a library item nothing refers to")
	r.executor.Wake()
	r.changes.announce(LibraryChange{Removed: []string{itemID}})
	return nil
}
