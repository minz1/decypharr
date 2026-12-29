package runtime

import (
	"context"
	"crypto/rand"
	"errors"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
)

type begunAdds struct {
	owner grab.AddOwner
	ids   []int64
}

type guardedClient struct {
	provider.Client

	submit func(ctx context.Context, request provider.SubmitRequest) provider.SubmitResult
}

func (g guardedClient) Submit(ctx context.Context, request provider.SubmitRequest) provider.SubmitResult {
	return g.submit(ctx, request)
}

func (r *Runtime) guarded(wanted context.Context, begun *begunAdds, client provider.Client) provider.Client {
	if _, paused := client.(pausedClient); paused {
		return client
	}
	refused := func(reason string) provider.SubmitResult {
		scope := outcome.PlacementContext{Provider: client.Provider(), AccountID: client.AccountID()}
		return provider.SubmitResult{Observation: outcome.TransientError(scope, reason)}
	}
	return guardedClient{Client: client, submit: func(
		ctx context.Context, request provider.SubmitRequest,
	) provider.SubmitResult {
		if wanted.Err() != nil {
			return refused("the submit was cancelled before this provider")
		}
		guard, err := r.beginAdd(wanted, begun.owner, client, request.InfoHash)
		if err != nil {
			r.log.Info().Err(err).Str("account", bucketOf(client)).Str("info_hash", request.InfoHash).
				Msg("A provider was not asked for a torrent")
			return refused("an earlier add of this torrent is not settled")
		}
		result := client.Submit(ctx, request)
		ambiguous := ctx.Err() != nil ||
			result.Observation.Kind() == outcome.ObsTransientError ||
			result.Observation.Kind() == outcome.ObsInvalid
		if ambiguous && !result.Accepted() && !result.Leftover.Named() {
			r.log.Warn().Str("account", bucketOf(client)).Str("info_hash", request.InfoHash).
				Time("reconciled", guard.NextAttemptAt).
				Msg("An add had an uncertain outcome; the provider is searched for it later")
			r.executor.Wake()
			return result
		}
		begun.ids = append(begun.ids, guard.ID)
		return result
	}}
}

func (r *Runtime) beginAdd(
	ctx context.Context, owner grab.AddOwner, client provider.Client, infoHash string,
) (store.OutboxIntent, error) {
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	now := r.now()
	account := grab.PlacementKey{Provider: client.Provider(), AccountID: client.AccountID()}
	return r.store.BeginAdd(bounded, store.OutboxIntent{
		Intent:        grab.ReconcileAdd(owner, account, infoHash, "add:"+rand.Text(), now),
		CreatedAt:     now,
		NextAttemptAt: now.Add(r.timing.SubmitTimeout + r.timing.SubmitGrace + addSettle),
	})
}

func (r *Runtime) endAdds(ctx context.Context, begun *begunAdds, untracked error) {
	if untracked != nil {
		r.executor.Wake()
		return
	}
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	var problems []error
	for _, id := range begun.ids {
		_, err := r.store.EndAdd(bounded, id)
		problems = append(problems, err)
	}
	if err := errors.Join(problems...); err != nil {
		r.executor.Wake()
		r.log.Warn().Err(err).Msg("Could not store that an add ended; the provider is searched for it later")
	}
}
