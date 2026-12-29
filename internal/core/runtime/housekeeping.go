package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
)

func (r *Runtime) reap(ctx context.Context, snapshot store.GrabSnapshot, tries int) plan {
	st := snapshot.State
	if tries == 0 {
		if err := r.dropDangling(ctx, st); err != nil && ctx.Err() == nil {
			r.log.Warn().Err(err).Str("grab_id", st.ID).Msg("Could not look for outputs that point at nothing")
		}
	}
	owed, err := r.store.ListIntents(ctx, store.OutboxFilter{
		GrabID: st.ID, States: []store.IntentState{store.IntentPending, store.IntentRunning},
	})
	if err == nil && len(owed) == 0 {
		_, err = r.store.DeleteGrab(ctx, st.ID)
		if err == nil {
			r.log.Info().Str("grab_id", st.ID).Str("release", st.ReleaseName).Msg("A deleted grab was reaped")
			for _, placement := range snapshot.Placements {
				r.slotFreed(ctx, placement.Ref.Provider())
			}
			return plan{}
		}
	}
	if err != nil && ctx.Err() == nil {
		r.log.Error().Err(err).Str("grab_id", st.ID).Msg("Could not reap a deleted grab")
	}
	return plan{phase: st.Phase, tries: tries + 1, due: r.now().Add(r.timing.reap(tries + 1))}
}

func (r *Runtime) schedulePasses(group *task.Group) error {
	passes := []struct {
		name     string
		interval time.Duration
		run      func(ctx context.Context) error
	}{
		{"housekeeping", r.timing.Housekeeping, r.Housekeep},
		{"prune", r.timing.PruneInterval, func(ctx context.Context) error {
			_, err := r.Prune(ctx)
			return err
		}},
		{"repair", r.timing.RepairInterval, func(ctx context.Context) error {
			_, err := r.Repair(ctx, store.SightingSweep)
			return err
		}},
	}
	for _, pass := range passes {
		off := pass.name == "prune" && !r.prunes() || pass.name == "repair" && r.config.Prober == nil
		if off || pass.interval == 0 {
			continue
		}
		err := group.Go(pass.name+" schedule", func(ctx context.Context) error {
			return repeat(ctx, pass.interval, func() error { return once(group, pass.name, pass.run) })
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func repeat(ctx context.Context, interval time.Duration, start func() error) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := start(); err != nil {
				return err
			}
		}
	}
}

func once(group *task.Group, name string, run func(ctx context.Context) error) error {
	finished := make(chan struct{})
	err := group.Go(name, func(ctx context.Context) error {
		defer close(finished)
		return run(ctx)
	})
	if err == nil {
		<-finished
	}
	return err
}

func (r *Runtime) Housekeep(ctx context.Context) error {
	return errors.Join(
		r.wakeUnfinished(ctx),
		r.expireFailed(ctx),
		r.collectPayloads(ctx),
		r.collectManifests(ctx),
	)
}

func (r *Runtime) expireFailed(ctx context.Context) error {
	failed, err := r.store.ListGrabs(ctx, store.GrabFilter{Phases: []grab.Phase{grab.PhaseFailed}})
	if err != nil {
		return err
	}
	var problems []error
	for _, snapshot := range failed {
		st := snapshot.State
		if st.Admission.OwningArr != "" || r.now().Before(st.FailureAt.Add(r.timing.FailedRetention)) {
			continue
		}
		problems = append(problems, r.commander.Delete(ctx, st.ID, api.DeleteOptions{
			DeleteFiles: true, OnlyPhase: grab.PhaseFailed, OnlyFailureSeq: st.FailureSeq,
		}))
	}
	return errors.Join(problems...)
}

func (r *Runtime) collectPayloads(ctx context.Context) error {
	removed, err := r.commander.CleanOrphanPayloads(ctx, r.timing.OrphanMinAge, r.now())
	if len(removed) > 0 {
		r.log.Info().Strs("files", removed).Msg("Removed staged uploads no grab needs")
	}
	return err
}

func (r *Runtime) collectManifests(ctx context.Context) error {
	if r.config.Manifests == nil {
		return nil
	}
	grabs, err := r.store.ListGrabs(ctx, store.GrabFilter{Protocol: grab.ProtocolNZB})
	if err != nil {
		return err
	}
	items, err := r.store.ListLibraryItems(ctx)
	if err != nil {
		return err
	}
	keep := make(map[string]bool, len(grabs)+len(items))
	for _, snapshot := range grabs {
		keep[snapshot.State.ID], keep[snapshot.State.NZBMetaID] = true, true
	}
	for _, item := range items {
		keep[item.NZBMetaID] = true
	}
	removed, err := r.config.Manifests.GCOrphans(ctx, keep, r.timing.OrphanMinAge, r.now())
	if len(removed) > 0 {
		r.log.Info().Strs("files", removed).Msg("Removed manifests nothing refers to")
	}
	return err
}
