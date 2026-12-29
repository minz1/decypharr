package grab

import (
	"cmp"
	"slices"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/state"
)

const (
	refusedPhase    = "not accepted in this phase"
	refusedProtocol = "it belongs to the other protocol"
)

func Transition(st State, ev Event) (State, []Intent, error) {
	name, given := describe(ev)
	refuse := func(reason string) (State, []Intent, error) {
		return st, nil, &RefusedEventError{Phase: st.Phase, Event: name, Reason: reason}
	}
	at, dated := instant(given)
	if !dated {
		return refuse("it is unknown or has no time")
	}
	if len(Successors(st.Phase)) == 0 && st.Phase != PhaseDeleting {
		return refuse(refusedPhase)
	}
	next, intents, refusal := step(st, ev, at)
	if refusal != "" {
		return refuse(refusal)
	}
	if next == st {
		return st, intents, nil
	}
	if next.Phase != st.Phase && !state.Legal(Successors, st.Phase, next.Phase) {
		return refuse("it may not move to " + next.Phase.String())
	}
	next.UpdatedAt = later(at, st.UpdatedAt.Add(time.Nanosecond))
	return next, intents, nil
}

func step(st State, ev Event, at time.Time) (State, []Intent, string) {
	switch e := ev.(type) {
	case SubmitStarted:
		return submitStarted(st, at)
	case SubmitObserved:
		return submitObserved(st, e, at)
	case PlacementAttached:
		return placementAttached(st, e, at)
	case ProviderObserved:
		return providerObserved(st, e, at)
	case UsenetReady:
		return usenetReady(st, e, at)
	case UsenetFailed:
		return usenetFailed(st, e, at)
	case ActionCompleted:
		return actionCompleted(st, at)
	case ActionFailed:
		return actionFailed(st, e, at)
	case RetryRequested:
		return retryRequested(st, at)
	case DeleteRequested:
		return deleteRequested(st, e.KeepFiles, at)
	case DeadlineExpired:
		return deadlineExpired(st, e, at)
	}
	return st, nil, "it is unknown"
}

func in(phase Phase, phases ...Phase) bool { return slices.Contains(phases, phase) }

func late(st State) (State, []Intent, string) {
	if st.Phase == PhaseDeleting {
		return st, nil, ""
	}
	return st, nil, refusedPhase
}

func submitStarted(st State, at time.Time) (State, []Intent, string) {
	if !in(st.Phase, PhaseQueued, PhaseThrottled) {
		return st, nil, refusedPhase
	}
	return st.enter(PhaseSubmitting, at), nil, ""
}

func submitObserved(st State, ev SubmitObserved, at time.Time) (State, []Intent, string) {
	if st.Phase != PhaseSubmitting {
		return late(st)
	}
	switch ev.Observation.Kind() {
	case outcome.ObsInvalid:
		return st, nil, ""
	case outcome.ObsThrottled:
		return throttle(st, at), nil, ""
	case outcome.ObsTransientError, outcome.ObsAccountError, outcome.ObsConfirmedAbsent:
		return st.enter(PhaseQueued, at), nil, ""
	case outcome.ObsProviderRejected:
		if st.Protocol != ProtocolTorrent {
			return st, nil, refusedProtocol
		}
		next, intents := condemn(st, ev.Observation, at)
		return next, intents, ""
	case outcome.ObsQueued, outcome.ObsDownloading, outcome.ObsFinalizingNoLinks, outcome.ObsReady,
		outcome.ObsNotYetVisible:
	}
	return st, nil, "an accepted submit is attached as a placement"
}

func placementAttached(st State, ev PlacementAttached, at time.Time) (State, []Intent, string) {
	_, added := instant(ev.AddedAt)
	switch {
	case st.Protocol != ProtocolTorrent:
		return st, nil, refusedProtocol
	case !ev.Placement.Named() || !added || !ev.ProviderPhase.Valid():
		return st, nil, "the placement has no identity, add time or known phase"
	case ev.Placement == st.Active:
		return st, nil, ""
	}
	same := st.Active.Named() && ev.Placement.Key() == st.Active.Key()
	if !in(st.Phase, PhaseQueued, PhaseThrottled, PhaseSubmitting) {
		if same {
			return st, nil, ""
		}
		return st, []Intent{deletePlacement(st, ev.Placement, "the grab had moved on when it was added")}, ""
	}
	var intents []Intent
	if st.Active.Named() && !same {
		intents = append(intents, deletePlacement(st, st.Active, "replaced by another placement"))
	}
	return st.hold(ev.Placement, ev.ProviderPhase).enter(PhaseProvider, at), intents, ""
}

func providerObserved(st State, ev ProviderObserved, at time.Time) (State, []Intent, string) {
	obs := ev.Observation
	if ev.Placement != st.Active || !about(obs, st.Active) ||
		!in(st.Phase, PhaseProvider, PhaseAwaitingLinks) {
		return st, nil, ""
	}
	switch obs.Kind() {
	case outcome.ObsQueued:
		return advance(st, ProviderQueued, obs.Progress(), at), nil, ""
	case outcome.ObsDownloading:
		return advance(st, ProviderDownloading, obs.Progress(), at), nil, ""
	case outcome.ObsFinalizingNoLinks:
		return downloaded(st, PhaseAwaitingLinks, ProviderFinalizing, at).stall(at), nil, ""
	case outcome.ObsReady:
		next := downloaded(st, PhaseActing, ProviderReady, at)
		next.LinksReadyAt = at
		return next, nil, ""
	case outcome.ObsConfirmedAbsent:
		if !ev.RecoveryExhausted {
			return st.letGo().enter(PhaseQueued, at), nil, ""
		}
		next, intents := fail(st, failure{reason: obs.Reason(), provider: st.Active.Provider()}, at)
		return next.letGo(), intents, ""
	case outcome.ObsProviderRejected:
		next, intents := condemn(st, obs, at)
		return next, intents, ""
	case outcome.ObsThrottled:
		return throttle(st, at), nil, ""
	case outcome.ObsNotYetVisible, outcome.ObsTransientError, outcome.ObsAccountError:
		st.StalledSince = time.Time{}
	case outcome.ObsInvalid:
	}
	return st, nil, ""
}

func about(obs outcome.Observation, active PlacementRef) bool {
	seen := obs.Placement()
	return seen.Provider == active.Provider() &&
		(seen.AccountID == "" || seen.AccountID == active.AccountID()) &&
		(seen.ProviderTorrentID == "" || seen.ProviderTorrentID == active.ProviderTorrentID())
}

func advance(st State, phase ProviderPhase, progress float64, at time.Time) State {
	if st.Phase != PhaseProvider {
		return st.stall(at)
	}
	if progress > st.Progress {
		st.StalledSince = time.Time{}
	} else {
		st = st.stall(at)
	}
	st.ProviderPhase, st.Progress = phase, progress
	return st
}

func downloaded(st State, to Phase, phase ProviderPhase, at time.Time) State {
	if st.DownloadedAt.IsZero() {
		st.DownloadedAt = at
	}
	st.ProviderPhase, st.Progress = phase, 1
	if st.Phase == to {
		return st
	}
	return st.enter(to, at)
}

func throttle(st State, at time.Time) State {
	st.ThrottleCount++
	return st.enter(PhaseThrottled, at)
}

type failure struct {
	reason   string
	verdict  outcome.ReleaseVerdict
	provider string
}

func fail(st State, why failure, at time.Time) (State, []Intent) {
	st.FailureSeq++
	st.FailureReason, st.FailureVerdict, st.FailureAt = cmp.Or(readable(why.reason), "no reason given"), why.verdict, at
	next := st.enter(PhaseFailed, at)
	if st.Admission.OwningArr == "" {
		return next, nil
	}
	return next, []Intent{{
		Kind: IntentArrFail, GrabID: st.ID, FailureSeq: st.FailureSeq, Arr: st.Admission.OwningArr,
		Provider: why.provider, DownloadID: st.LookupKey, ReleaseName: st.ReleaseName,
		Placement: st.Active, Verdict: why.verdict, Reason: st.FailureReason,
	}}
}

func condemn(st State, obs outcome.Observation, at time.Time) (State, []Intent) {
	next, intents := fail(st, failure{
		reason: obs.Reason(), verdict: outcome.VerdictOnRelease(obs), provider: obs.Placement().Provider,
	}, at)
	if st.Active.Named() {
		remove := deletePlacement(st, st.Active, next.FailureReason)
		remove.Verdict = next.FailureVerdict
		intents = append(intents, remove)
	}
	return next.letGo(), intents
}

func deletePlacement(st State, placement PlacementRef, reason string) Intent {
	return Intent{
		Kind: IntentProviderDelete, GrabID: st.ID, Provider: placement.Provider(), DownloadID: st.LookupKey,
		ReleaseName: st.ReleaseName, Placement: placement, Reason: reason,
	}
}

func usenetReady(st State, ev UsenetReady, at time.Time) (State, []Intent, string) {
	switch {
	case st.Protocol != ProtocolNZB:
		return st, nil, refusedProtocol
	case !in(st.Phase, PhaseQueued, PhaseSubmitting):
		return late(st)
	case ev.NZBMetaID == "":
		return st, nil, "it names no manifest"
	}
	st.NZBMetaID = ev.NZBMetaID
	return st.enter(PhaseActing, at), nil, ""
}

func usenetFailed(st State, ev UsenetFailed, at time.Time) (State, []Intent, string) {
	switch {
	case st.Protocol != ProtocolNZB:
		return st, nil, refusedProtocol
	case !in(st.Phase, PhaseQueued, PhaseSubmitting, PhaseActing):
		return late(st)
	case ev.Verdict.Kind() == outcome.VerdictProviderRejected:
		return st, nil, "a provider rejection is no verdict on articles"
	}
	next, intents := fail(st, failure{reason: ev.Reason, verdict: ev.Verdict, provider: "usenet"}, at)
	return next, intents, ""
}

func actionCompleted(st State, at time.Time) (State, []Intent, string) {
	if st.Phase != PhaseActing {
		return late(st)
	}
	return st.enter(PhaseComplete, at), nil, ""
}

func actionFailed(st State, ev ActionFailed, at time.Time) (State, []Intent, string) {
	if st.Phase != PhaseActing {
		return late(st)
	}
	if !ev.Permanent {
		return st, nil, ""
	}
	next, intents := fail(st, failure{reason: ev.Reason}, at)
	return next, intents, ""
}

func retryRequested(st State, at time.Time) (State, []Intent, string) {
	if st.Phase != PhaseFailed {
		return st, nil, refusedPhase
	}
	st.FailureReason, st.FailureVerdict, st.FailureAt = "", outcome.ReleaseVerdict{}, time.Time{}
	st.ThrottleCount = 0
	return st.enter(PhaseQueued, at), nil, ""
}

func deleteRequested(st State, keepFiles bool, at time.Time) (State, []Intent, string) {
	if st.Phase == PhaseDeleting {
		return st, nil, ""
	}
	const reason = "the grab was deleted"
	var intents []Intent
	if !keepFiles {
		intents = append(intents, Intent{
			Kind: IntentDirCleanup, GrabID: st.ID, DownloadID: st.LookupKey, ReleaseName: st.ReleaseName,
			DownloadDir: st.Admission.DownloadDir, Reason: reason,
		})
	}
	if st.Active.Named() {
		intents = append(intents, deletePlacement(st, st.Active, reason))
	}
	return st.letGo().enter(PhaseDeleting, at), intents, ""
}

func deadlineExpired(st State, ev DeadlineExpired, at time.Time) (State, []Intent, string) {
	if !ev.Deadline.expired(st, at) {
		return st, nil, ""
	}
	why := failure{provider: st.Active.Provider()}
	switch ev.Deadline.Kind {
	case DeadlineSubmitting, DeadlineThrottled:
		return st.enter(PhaseQueued, at), nil, ""
	case DeadlineStalled:
		why.reason = "the download made no progress at the provider"
	case DeadlineAwaitingLinks:
		why.reason = "the provider gave no links after the download finished"
	case DeadlineNone:
		return st, nil, ""
	}
	next, intents := fail(st, why, at)
	return next, intents, ""
}
