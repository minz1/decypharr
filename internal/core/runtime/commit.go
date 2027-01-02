package runtime

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
)

const commitAttempts = 8

type change struct {
	event grab.Event
	files *store.PlacementFilesUpdate
}

func (r *Runtime) commit(
	ctx context.Context, grabID string, decide func(store.GrabSnapshot) change,
) (grab.State, error) {
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	var failure error
	for range commitAttempts {
		held, found, err := r.store.GetGrab(bounded, grabID)
		if err != nil || !found {
			return grab.State{}, err
		}
		var done bool
		var next grab.State
		if next, done, failure = r.apply(bounded, held, decide(held)); done {
			return next, failure
		}
		if bounded.Err() != nil {
			break
		}
	}
	return grab.State{}, fmt.Errorf("commit grab %s: %w", grabID, failure)
}

func (r *Runtime) apply(ctx context.Context, held store.GrabSnapshot, wanted change) (grab.State, bool, error) {
	if wanted.event == nil {
		return held.State, true, nil
	}
	next, intents, err := grab.Transition(held.State, wanted.event)
	if err != nil {
		return held.State, true, fmt.Errorf("grab %s: %w", held.State.ID, err)
	}
	if wanted.files != nil && wanted.files.Placement != next.Active {
		wanted.files = nil
	}
	if next == held.State && len(intents) == 0 && wanted.files == nil {
		return next, true, nil
	}
	committed, err := r.store.CommitTransition(ctx, store.CommitTransitionParams{
		From: held.State, Next: next, Intents: intents, PlacementFiles: wanted.files, At: r.now(),
	})
	if err != nil {
		return grab.State{}, false, err
	}
	if len(committed.Intents) > 0 {
		r.executor.Wake()
	}
	r.moved(ctx, held.State, committed.Grab.State)
	return committed.Grab.State, true, nil
}

func (r *Runtime) moved(ctx context.Context, from, to grab.State) {
	if from.Phase == to.Phase {
		return
	}
	if to.Phase == grab.PhaseComplete || to.Phase == grab.PhaseFailed || to.Phase == grab.PhaseDeleting {
		r.refusals.forget(to.ID)
	}
	r.log.Info().Str("grab_id", to.ID).Str("release", to.ReleaseName).Stringer("from", from.Phase).
		Stringer("to", to.Phase).Str("reason", to.FailureReason).Stringer("verdict", to.FailureVerdict).
		Msg("A grab moved")
	if r.config.OnMove != nil {
		r.config.OnMove(from, to)
	}
	if from.Phase == grab.PhaseProvider {
		r.slotFreed(ctx, from.Active.Provider())
	}
}

func (r *Runtime) settle(
	ctx context.Context, grabID string, tries int, decide func(store.GrabSnapshot) change,
) plan {
	st, err := r.commit(ctx, grabID, decide)
	if err != nil {
		r.log.Error().Err(err).Str("grab_id", grabID).Msg("Could not store what happened to a grab")
		return r.again(st.Phase, tries+1)
	}
	if st.Phase == grab.PhaseQueued && tries > 0 {
		return r.again(st.Phase, tries)
	}
	return r.follow(st)
}

func (r *Runtime) slotFreed(ctx context.Context, providerName string) {
	waiting, err := r.store.ListGrabs(ctx, store.GrabFilter{
		Phases: []grab.Phase{grab.PhaseThrottled}, Protocol: grab.ProtocolTorrent,
	})
	if err != nil {
		r.log.Warn().Err(err).Msg("Could not look for a grab to take the freed slot")
		return
	}
	waiting = slices.DeleteFunc(waiting, func(s store.GrabSnapshot) bool {
		pin := api.DecodePayload(s).Provider
		return pin != "" && !strings.EqualFold(pin, providerName)
	})
	if len(waiting) == 0 {
		return
	}
	oldest := slices.MinFunc(waiting, func(a, b store.GrabSnapshot) int {
		return a.State.CreatedAt.Compare(b.State.CreatedAt)
	})
	r.send(oldest.State.ID, message{signal: signalNow})
}
