package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
)

const unknownProvider = "none"

func interrupted() outcome.Observation {
	return outcome.TransientError(outcome.PlacementContext{Provider: unknownProvider}, "the submit was interrupted")
}

type accounts struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (a *accounts) pause(bucket string, until time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.until[bucket] = until
}

func (a *accounts) pausedUntil(bucket string, now time.Time) (time.Time, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	until := a.until[bucket]
	if !until.After(now) {
		delete(a.until, bucket)
		return time.Time{}, false
	}
	return until, true
}

func bucketOf(client provider.Client) string {
	return grab.PlacementKey{Provider: client.Provider(), AccountID: client.AccountID()}.Bucket()
}

type pausedClient struct {
	provider.Client
}

func (p pausedClient) Submit(context.Context, provider.SubmitRequest) provider.SubmitResult {
	scope := outcome.PlacementContext{Provider: p.Provider(), AccountID: p.AccountID()}
	return provider.SubmitResult{Observation: outcome.AccountError(scope, "the provider account is paused")}
}

func (r *Runtime) pauseAccount(bucket string, seen outcome.Observation) {
	until := r.now().Add(r.timing.AccountPause)
	r.accounts.pause(bucket, until)
	r.log.Warn().Str("account", bucket).Str("reason", seen.Reason()).Time("until", until).
		Msg("A provider account is paused")
}

func (r *Runtime) client(bucket string) (provider.Client, bool) {
	for _, client := range r.clients {
		if bucketOf(client) == bucket {
			return client, true
		}
	}
	return nil, false
}

func (r *Runtime) candidates(pin string) []provider.Client {
	var out []provider.Client
	for _, client := range r.clients {
		if pin != "" && !strings.EqualFold(pin, client.Provider()) {
			continue
		}
		if _, paused := r.accounts.pausedUntil(bucketOf(client), r.now()); paused {
			client = pausedClient{Client: client}
		}
		out = append(out, client)
	}
	return out
}

func (r *Runtime) obtain(ctx context.Context, snapshot store.GrabSnapshot, tries int) plan {
	if snapshot.State.Protocol == grab.ProtocolNZB {
		return r.unpack(ctx, snapshot, tries)
	}
	return r.submit(ctx, snapshot, tries)
}

func submission(st grab.State, payload api.Payload) (provider.SubmitRequest, error) {
	request := provider.SubmitRequest{
		InfoHash: st.LookupKey, Magnet: payload.Magnet, Name: st.ReleaseName, Category: st.Admission.Category,
		DownloadUncached: st.Admission.DownloadUncached,
	}
	if payload.SourceFile == "" {
		return request, nil
	}
	content, err := os.ReadFile(payload.SourceFile)
	if err != nil {
		return request, fmt.Errorf("read the staged torrent: %w", err)
	}
	request.TorrentBytes = content
	return request, nil
}

func (r *Runtime) submit(ctx context.Context, snapshot store.GrabSnapshot, tries int) plan {
	st, payload := snapshot.State, api.DecodePayload(snapshot)
	request, err := submission(st, payload)
	if err != nil {
		r.log.Error().Err(err).Str("grab_id", st.ID).Msg("Could not read what to submit")
		return r.again(st.Phase, tries+1)
	}
	started, err := r.begin(ctx, st)
	if err != nil {
		r.log.Error().Err(err).Str("grab_id", st.ID).Msg("Could not store that a submit started")
		return r.again(st.Phase, tries+1)
	}
	if started.Phase != grab.PhaseSubmitting {
		return r.follow(started)
	}
	result, begun := r.submitAcross(
		ctx, grab.AddOwner{GrabID: st.ID}, request, r.askable(snapshot, payload.Provider), payload.Provider)
	untracked := r.release(ctx, st.ID, result.Leftovers, "the provider kept a torrent it did not accept")
	if !result.Accepted() {
		r.endAdds(ctx, begun, untracked)
		return r.settle(ctx, st.ID, tries+1, func(store.GrabSnapshot) change {
			return change{event: grab.SubmitObserved{Observation: result.Observation, At: r.now()}}
		})
	}
	attached, held, lost := r.attach(ctx, started, result.SubmitResult)
	r.endAdds(ctx, begun, errors.Join(untracked, lost))
	if !held {
		return r.settle(ctx, st.ID, tries+1, func(store.GrabSnapshot) change {
			unheld := outcome.TransientError(result.Placement, "the accepted torrent could not be attached")
			return change{event: grab.SubmitObserved{Observation: unheld, At: r.now()}}
		})
	}
	if attached.Phase != grab.PhaseProvider {
		return r.follow(attached)
	}
	if st.Phase == grab.PhaseThrottled {
		r.slotFreed(ctx, result.Placement.Provider)
	}
	if result.Observation.Kind() == outcome.ObsReady {
		return r.at(grab.PhaseProvider, 0)
	}
	return r.at(grab.PhaseProvider, r.timing.Poll)
}

func (r *Runtime) begin(ctx context.Context, st grab.State) (grab.State, error) {
	return r.commit(ctx, st.ID, func(now store.GrabSnapshot) change {
		if now.State.Phase != grab.PhaseQueued && now.State.Phase != grab.PhaseThrottled {
			return change{}
		}
		return change{event: grab.SubmitStarted{At: r.now()}}
	})
}

func (r *Runtime) submitAcross(
	ctx context.Context, owner grab.AddOwner, request provider.SubmitRequest, candidates []provider.Client, pin string,
) (provider.MultiResult, *begunAdds) {
	begun := &begunAdds{owner: owner}
	if len(candidates) == 0 {
		scope := outcome.PlacementContext{Provider: cmp.Or(pin, unknownProvider)}
		return provider.MultiResult{
			Observation: outcome.TransientError(scope, "no configured provider account can take the grab"),
		}, begun
	}
	guarded := make([]provider.Client, 0, len(candidates))
	for _, candidate := range candidates {
		guarded = append(guarded, r.guarded(ctx, begun, candidate))
	}
	patient, release := task.Grace(ctx, r.timing.SubmitGrace)
	defer release()
	bounded, cancel := context.WithTimeout(patient, r.timing.SubmitTimeout)
	defer cancel()
	result := provider.SubmitAcross(bounded, request, guarded)
	for _, attempt := range result.Attempts {
		bucket := grab.PlacementKey{Provider: attempt.Provider, AccountID: attempt.AccountID}.Bucket()
		_, paused := r.accounts.pausedUntil(bucket, r.now())
		if !paused && attempt.Result.Observation.Kind() == outcome.ObsAccountError {
			r.pauseAccount(bucket, attempt.Result.Observation)
		}
	}
	return result, begun
}

func keyOf(placement outcome.PlacementContext) grab.PlacementKey {
	return grab.PlacementKey{
		Provider: placement.Provider, AccountID: placement.AccountID, ProviderTorrentID: placement.ProviderTorrentID,
	}
}

func (r *Runtime) attach(
	ctx context.Context, from grab.State, result provider.SubmitResult,
) (grab.State, bool, error) {
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	key := keyOf(result.Placement)
	added := result.Placement.AddedAt
	if added.IsZero() {
		added = r.now()
	}
	var failure error
	for range commitAttempts {
		held, found, err := r.store.GetGrab(bounded, from.ID)
		if err == nil && found {
			from = held.State
		}
		if from.Active.Named() && from.Active.Key() == key {
			return from, true, nil
		}
		committed, err := r.store.AttachPlacement(bounded, store.AttachPlacementParams{
			From: from, Provider: key.Provider, AccountID: key.AccountID, ProviderTorrentID: key.ProviderTorrentID,
			ProviderPhase: result.ProviderPhase, AddedAt: added, At: r.now(), FilesJSON: result.FilesJSON,
		})
		if err == nil {
			if len(committed.Intents) > 0 {
				r.executor.Wake()
			}
			r.moved(bounded, from, committed.Grab.State)
			return committed.Grab.State, true, nil
		}
		failure = err
		if !found || bounded.Err() != nil {
			break
		}
	}
	r.log.Warn().Err(failure).Str("grab_id", from.ID).Str("account", key.Bucket()).
		Str("placement_id", key.ProviderTorrentID).Msg("Could not attach an accepted torrent")
	unwanted := []outcome.PlacementContext{result.Placement}
	return from, false, r.release(ctx, from.ID, unwanted, "the accepted torrent was not attached")
}

func (r *Runtime) release(
	ctx context.Context, grabID string, unwanted []outcome.PlacementContext, reason string,
) error {
	var problems []error
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	for _, placement := range unwanted {
		key, now := keyOf(placement), r.now()
		kept, err := r.enqueue(bounded, grab.DeleteOrphanPlacement(grabID, key, reason), placement.AddedAt)
		if err == nil && settled(kept.State) {
			occurrence := fmt.Sprintf("leftover:%s:%d", grabID, now.UnixNano())
			_, err = r.enqueue(bounded, grab.DeleteLibraryPlacement(grabID, occurrence, key, reason), placement.AddedAt)
		}
		if err != nil {
			r.log.Error().Err(err).Str("grab_id", grabID).Str("account", key.Bucket()).
				Str("placement_id", key.ProviderTorrentID).Msg("Could not queue the delete of an unwanted torrent")
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

func (r *Runtime) enqueue(ctx context.Context, intent grab.Intent, addedAt time.Time) (store.OutboxIntent, error) {
	intent.PlacementAddedAt = addedAt
	kept, err := r.store.EnqueueIntent(ctx, store.OutboxIntent{Intent: intent, CreatedAt: r.now()})
	if err == nil {
		r.executor.Wake()
	}
	return kept, err
}

func settled(held store.IntentState) bool { return len(store.IntentSuccessors(held)) == 0 }

func (r *Runtime) poll(ctx context.Context, snapshot store.GrabSnapshot, tries int) plan {
	st := snapshot.State
	placement, active := snapshot.ActivePlacement()
	client, known := r.client(st.Active.Key().Bucket())
	if !active || !known {
		r.log.Warn().Str("grab_id", st.ID).Str("account", st.Active.Key().Bucket()).
			Msg("No provider client can follow a grab")
		return r.again(st.Phase, tries+1)
	}
	if until, paused := r.accounts.pausedUntil(bucketOf(client), r.now()); paused {
		return plan{phase: st.Phase, tries: tries, due: until}
	}
	bounded, cancel := context.WithTimeout(ctx, r.timing.PollTimeout)
	defer cancel()
	polled := client.Poll(bounded, placement.Context())
	if ctx.Err() != nil {
		return r.at(st.Phase, r.timing.Poll)
	}
	seen, dropped := polled.Observation, false
	if seen.Kind() == outcome.ObsReady {
		files := cmp.Or(polled.FilesJSON, placement.FilesJSON)
		seen, dropped = r.checkLink(bounded, client, snapshot, placement.Context(), files, seen)
		if ctx.Err() != nil {
			return r.at(st.Phase, r.timing.Poll)
		}
	}
	if seen.Kind() == outcome.ObsAccountError {
		r.pauseAccount(bucketOf(client), seen)
	}
	r.reportLoss(st, seen)
	exhausted := len(snapshot.Placements) >= r.config.Limits.Placements
	after, err := r.commit(ctx, st.ID, func(now store.GrabSnapshot) change {
		wanted := change{event: grab.ProviderObserved{
			Placement: placement.Ref, Observation: seen, RecoveryExhausted: exhausted, At: r.now(),
		}}
		current, held := now.ActivePlacement()
		if held && current.Ref == placement.Ref && polled.FilesJSON != "" && polled.FilesJSON != current.FilesJSON {
			wanted.files = &store.PlacementFilesUpdate{Placement: placement.Ref, FilesJSON: polled.FilesJSON}
		}
		return wanted
	})
	if err != nil {
		r.log.Error().Err(err).Str("grab_id", st.ID).Msg("Could not store what the provider reported")
		return r.again(st.Phase, tries+1)
	}
	if dropped && (after.Phase == grab.PhaseQueued || after.Phase == grab.PhaseFailed) {
		unwanted := []outcome.PlacementContext{placement.Context()}
		_ = r.release(ctx, st.ID, unwanted, "the provider would not serve the file link")
	}
	return r.keepPolling(ctx, after, seen, tries)
}

func (r *Runtime) reportLoss(st grab.State, seen outcome.Observation) {
	if seen.Kind() != outcome.ObsConfirmedAbsent && seen.Kind() != outcome.ObsProviderRejected {
		return
	}
	r.log.Warn().Str("grab_id", st.ID).Str("release", st.ReleaseName).Str("account", st.Active.Key().Bucket()).
		Str("placement_id", st.Active.ProviderTorrentID()).Int64("attempt", int64(st.Active.AttemptID())).
		Stringer("observation", seen).Str("reason", seen.Reason()).Msg("A grab lost its torrent at the provider")
}

func (r *Runtime) keepPolling(ctx context.Context, st grab.State, seen outcome.Observation, tries int) plan {
	if st.Phase != grab.PhaseProvider && st.Phase != grab.PhaseAwaitingLinks {
		return r.follow(st)
	}
	next := r.at(st.Phase, r.timing.Poll)
	switch seen.Kind() {
	case outcome.ObsInvalid, outcome.ObsTransientError, outcome.ObsAccountError:
		return r.again(st.Phase, tries+1)
	case outcome.ObsQueued, outcome.ObsDownloading, outcome.ObsFinalizingNoLinks, outcome.ObsReady,
		outcome.ObsNotYetVisible, outcome.ObsConfirmedAbsent, outcome.ObsProviderRejected, outcome.ObsThrottled:
	}
	deadline, found := grab.NextDeadline(st, r.timing.Deadlines, r.heldSince())
	if !found {
		return next
	}
	if r.now().Before(deadline.Due) {
		if deadline.Due.Before(next.due) {
			next.due = deadline.Due
		}
		return next
	}
	return r.settle(ctx, st.ID, 0, func(store.GrabSnapshot) change {
		return change{event: grab.DeadlineExpired{Deadline: deadline, At: r.now()}}
	})
}
