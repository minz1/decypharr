package runtime

import (
	"context"
	"fmt"
	"os"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet"
)

const usenetScope = "usenet"

func (r *Runtime) unpack(ctx context.Context, snapshot store.GrabSnapshot, tries int) plan {
	st := snapshot.State
	select {
	case r.parsing <- struct{}{}:
	case <-ctx.Done():
		return r.at(st.Phase, 0)
	}
	defer func() { <-r.parsing }()
	started, err := r.begin(ctx, st)
	if err != nil {
		r.log.Error().Err(err).Str("grab_id", st.ID).Msg("Could not store that a release is being read")
		return r.again(st.Phase, tries+1)
	}
	if started.Phase != grab.PhaseSubmitting {
		return r.follow(started)
	}
	bounded, cancel := context.WithTimeout(ctx, r.timing.Deadlines.Preparing)
	defer cancel()
	result := r.parse(bounded, snapshot)
	if bounded.Err() != nil {
		if result.NZBMetaID != "" && r.config.Manifests != nil {
			_ = r.config.Manifests.Delete(result.NZBMetaID)
		}
		result = usenet.PipelineResult{FailureReason: "the release was not read in time", Retryable: true}
	}
	if ctx.Err() != nil {
		return r.at(started.Phase, 0)
	}
	if result.Retryable && tries+1 < r.config.Limits.UsenetAttempts {
		r.log.Warn().Str("grab_id", st.ID).Str("reason", result.FailureReason).Msg("A release is read again later")
		return r.settle(ctx, st.ID, tries+1, func(store.GrabSnapshot) change {
			scope := outcome.PlacementContext{Provider: usenetScope}
			return change{event: grab.SubmitObserved{
				Observation: outcome.TransientError(scope, result.FailureReason), At: r.now(),
			}}
		})
	}
	return r.settle(ctx, st.ID, 0, func(store.GrabSnapshot) change {
		if result.NZBMetaID != "" {
			return change{event: grab.UsenetReady{NZBMetaID: result.NZBMetaID, At: r.now()}}
		}
		return change{event: grab.UsenetFailed{
			Verdict: result.ReleaseVerdict, Reason: result.FailureReason, At: r.now(),
		}}
	})
}

func (r *Runtime) parse(ctx context.Context, snapshot store.GrabSnapshot) usenet.PipelineResult {
	st, payload := snapshot.State, api.DecodePayload(snapshot)
	if r.config.Usenet == nil {
		return usenet.PipelineResult{FailureReason: "usenet is not configured"}
	}
	content, err := os.ReadFile(payload.SourceFile)
	if err != nil {
		return usenet.PipelineResult{FailureReason: fmt.Sprintf("read the staged NZB: %v", err), Retryable: true}
	}
	result := r.config.Usenet.Run(ctx, usenet.Request{
		ID: st.ID, Filename: st.ReleaseName, Content: content, Password: payload.ArchivePassword,
		Rules: r.config.UsenetRules(st.Admission),
	})
	if result.NZBMetaID == "" {
		return result
	}
	written, err := r.config.Manifests.Exists(result.NZBMetaID)
	if err != nil || !written {
		return usenet.PipelineResult{FailureReason: "the manifest was not stored", Retryable: true}
	}
	return result
}
