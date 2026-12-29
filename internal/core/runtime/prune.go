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
			cleared, clearErr := r.store.ClearUnreferenced(ctx, item.ID)
			if cleared {
				report.Cleared = append(report.Cleared, item.ID)
			}
			problems = append(problems, clearErr)
		case Unreferenced:
			retired, pruneErr := r.pruneItem(ctx, item.ID)
			if retired {
				report.Retired = append(report.Retired, item.ID)
			} else if pruneErr == nil {
				report.Marked = append(report.Marked, item.ID)
			}
			problems = append(problems, pruneErr)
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

func (r *Runtime) pruneItem(ctx context.Context, itemID string) (bool, error) {
	defer r.items.lock(itemID)()
	entry, err := r.store.MarkUnreferenced(ctx, itemID, r.now())
	if err != nil {
		return false, err
	}
	if r.now().Before(entry.UnreferencedSince.Add(r.timing.PruneRetention)) {
		return false, nil
	}
	item, found, err := r.store.GetLibraryItem(ctx, itemID)
	if err != nil || !found {
		return false, err
	}
	again, err := r.references(ctx, []store.LibraryItemSnapshot{item})
	if err != nil {
		return false, err
	}
	if again[itemID] != Unreferenced {
		return false, nil
	}
	r.log.Info().Str("item_id", itemID).Str("name", item.Name).Time("unreferenced_since", entry.UnreferencedSince).
		Msg("Retiring a library item nothing refers to")
	return r.retire(ctx, item, "prune", "nothing has referred to the library item within the retention")
}
