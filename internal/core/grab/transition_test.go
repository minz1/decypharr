package grab_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
	"github.com/sirrobot01/decypharr/internal/state/statetest"
)

const (
	provider = "realdebrid"
	account  = "main"
	torrent  = "ABC"
	why      = "why"
)

func clockAt(second int) time.Time { return time.Unix(1_800_000_000+int64(second), 0).UTC() }

func params(protocol grab.Protocol) grab.NewParams {
	return grab.NewParams{
		ID: "g", LookupKey: "HASH", Protocol: protocol, ReleaseName: "Release", At: clockAt(0),
		Admission: grab.Admission{
			ProfileName: "sonarr", Category: "tv", DownloadAction: profile.ActionSymlink, DownloadUncached: true,
			OwningArr: "sonarr", DownloadDir: "/downloads/tv/g",
		},
	}
}

func admit(tb testing.TB, protocol grab.Protocol, edits ...func(*grab.NewParams)) grab.State {
	tb.Helper()
	p := params(protocol)
	for _, edit := range edits {
		edit(&p)
	}
	st, err := grab.New(p)
	if err != nil {
		tb.Fatal(err)
	}
	return st
}

func manual(p *grab.NewParams) { p.Admission.OwningArr, p.Admission.Manual = "", true }

func reference(tb testing.TB, torrentID string, attempt grab.AttemptID) grab.PlacementRef {
	tb.Helper()
	ref, err := grab.NewPlacementRef(provider, account, torrentID, attempt)
	if err != nil {
		tb.Fatal(err)
	}
	return ref
}

func seen() outcome.PlacementContext {
	return outcome.PlacementContext{
		Provider: provider, AccountID: account, ProviderTorrentID: torrent, AddedAt: clockAt(2),
	}
}

func attached(tb testing.TB, second int) grab.PlacementAttached {
	tb.Helper()
	return grab.PlacementAttached{
		Placement: reference(tb, torrent, 1), AddedAt: clockAt(second), ProviderPhase: grab.ProviderQueued,
		At: clockAt(second),
	}
}

func polled(tb testing.TB, second int, obs outcome.Observation) grab.ProviderObserved {
	tb.Helper()
	return grab.ProviderObserved{Placement: reference(tb, torrent, 1), Observation: obs, At: clockAt(second)}
}

func move(tb testing.TB, st grab.State, events ...grab.Event) grab.State {
	tb.Helper()
	for _, ev := range events {
		next, _, err := grab.Transition(st, ev)
		if err != nil {
			tb.Fatal(err)
		}
		st = next
	}
	return st
}

func inPhase(tb testing.TB, phase grab.Phase) grab.State {
	tb.Helper()
	st := admit(tb, grab.ProtocolTorrent)
	submitting := move(tb, st, grab.SubmitStarted{At: clockAt(1)})
	switch phase {
	case grab.PhaseQueued:
		return st
	case grab.PhaseSubmitting:
		return submitting
	case grab.PhaseThrottled:
		return move(tb, submitting, grab.SubmitObserved{Observation: outcome.Throttled(seen(), why), At: clockAt(2)})
	case grab.PhaseProvider:
		return move(tb, submitting, attached(tb, 2))
	case grab.PhaseAwaitingLinks:
		return move(tb, submitting, attached(tb, 2), polled(tb, 3, outcome.FinalizingNoLinks(seen())))
	case grab.PhaseActing:
		return move(tb, submitting, attached(tb, 2), polled(tb, 3, outcome.Ready(seen())))
	case grab.PhaseComplete:
		return move(tb, inPhase(tb, grab.PhaseActing), grab.ActionCompleted{At: clockAt(4)})
	case grab.PhaseFailed:
		return move(tb, inPhase(tb, grab.PhaseActing),
			grab.ActionFailed{Permanent: true, Reason: why, At: clockAt(4)})
	case grab.PhaseDeleting:
		return move(tb, inPhase(tb, grab.PhaseProvider), grab.DeleteRequested{At: clockAt(4)})
	case grab.PhaseInvalid:
	}
	return grab.State{}
}

func allPhases() []grab.Phase { return append([]grab.Phase{grab.PhaseInvalid}, grab.Phases()...) }

func legalEdges() []statetest.Edge[grab.Phase] {
	type edge = statetest.Edge[grab.Phase]
	return []edge{
		{From: grab.PhaseQueued, To: grab.PhaseSubmitting},
		{From: grab.PhaseQueued, To: grab.PhaseProvider},
		{From: grab.PhaseQueued, To: grab.PhaseActing},
		{From: grab.PhaseQueued, To: grab.PhaseFailed},
		{From: grab.PhaseQueued, To: grab.PhaseDeleting},
		{From: grab.PhaseThrottled, To: grab.PhaseQueued},
		{From: grab.PhaseThrottled, To: grab.PhaseSubmitting},
		{From: grab.PhaseThrottled, To: grab.PhaseProvider},
		{From: grab.PhaseThrottled, To: grab.PhaseDeleting},
		{From: grab.PhaseSubmitting, To: grab.PhaseQueued},
		{From: grab.PhaseSubmitting, To: grab.PhaseThrottled},
		{From: grab.PhaseSubmitting, To: grab.PhaseProvider},
		{From: grab.PhaseSubmitting, To: grab.PhaseActing},
		{From: grab.PhaseSubmitting, To: grab.PhaseFailed},
		{From: grab.PhaseSubmitting, To: grab.PhaseDeleting},
		{From: grab.PhaseProvider, To: grab.PhaseQueued},
		{From: grab.PhaseProvider, To: grab.PhaseThrottled},
		{From: grab.PhaseProvider, To: grab.PhaseAwaitingLinks},
		{From: grab.PhaseProvider, To: grab.PhaseActing},
		{From: grab.PhaseProvider, To: grab.PhaseFailed},
		{From: grab.PhaseProvider, To: grab.PhaseDeleting},
		{From: grab.PhaseAwaitingLinks, To: grab.PhaseQueued},
		{From: grab.PhaseAwaitingLinks, To: grab.PhaseThrottled},
		{From: grab.PhaseAwaitingLinks, To: grab.PhaseActing},
		{From: grab.PhaseAwaitingLinks, To: grab.PhaseFailed},
		{From: grab.PhaseAwaitingLinks, To: grab.PhaseDeleting},
		{From: grab.PhaseActing, To: grab.PhaseComplete},
		{From: grab.PhaseActing, To: grab.PhaseFailed},
		{From: grab.PhaseActing, To: grab.PhaseDeleting},
		{From: grab.PhaseComplete, To: grab.PhaseDeleting},
		{From: grab.PhaseFailed, To: grab.PhaseQueued},
		{From: grab.PhaseFailed, To: grab.PhaseDeleting},
	}
}

func TestSuccessors(t *testing.T) {
	t.Parallel()
	statetest.Table(t, grab.Successors, allPhases(), legalEdges())
}

func observations() []outcome.Observation {
	p := seen()
	return []outcome.Observation{
		{}, outcome.Queued(p, 0), outcome.Downloading(p, 0.5), outcome.FinalizingNoLinks(p), outcome.Ready(p),
		outcome.NotYetVisible(p, why), outcome.ConfirmedAbsent(p, why), outcome.ProviderRejected(p, why),
		outcome.Throttled(p, why), outcome.TransientError(p, why), outcome.AccountError(p, why),
	}
}

func sampleEvents(tb testing.TB, st grab.State) []grab.Event {
	tb.Helper()
	at := clockAt(1000)
	events := []grab.Event{
		grab.SubmitStarted{At: at}, attached(tb, 1000),
		grab.PlacementAttached{
			Placement: reference(tb, "DEF", 2), AddedAt: at, ProviderPhase: grab.ProviderDownloading, At: at,
		},
		grab.UsenetReady{NZBMetaID: "meta", At: at},
		grab.UsenetFailed{Verdict: outcome.ArticlesMissing(answertest.Missing(tb)), Reason: why, At: at},
		grab.UsenetFailed{Reason: why, At: at},
		grab.ActionCompleted{At: at}, grab.ActionFailed{Permanent: true, Reason: why, At: at},
		grab.ActionFailed{Reason: why, At: at}, grab.RetryRequested{At: at}, grab.DeleteRequested{At: at},
	}
	for _, obs := range observations() {
		poll := polled(tb, 1000, obs)
		exhausted := poll
		exhausted.RecoveryExhausted = true
		events = append(events, grab.SubmitObserved{Observation: obs, At: at}, poll, exhausted)
	}
	if deadline, ok := grab.NextDeadline(st, limits(), time.Time{}); ok {
		events = append(events, grab.DeadlineExpired{Deadline: deadline, At: at})
	}
	return events
}

func limits() grab.Deadlines {
	return grab.Deadlines{
		Submitting: time.Minute, Preparing: 2 * time.Minute, Throttled: 30 * time.Second, ThrottledMax: 2 * time.Minute,
		Stalled: 3 * time.Minute, AwaitingLinks: 4 * time.Minute,
	}
}

func TestEveryListedMoveHappensAndNoOther(t *testing.T) {
	t.Parallel()
	type edge = statetest.Edge[grab.Phase]
	taken := map[edge]bool{}
	for _, protocol := range []grab.Protocol{grab.ProtocolTorrent, grab.ProtocolNZB} {
		for _, phase := range grab.Phases() {
			st := inPhase(t, phase)
			if phase == grab.PhaseProvider {
				st = move(t, st, polled(t, 5, outcome.Downloading(seen(), 0)))
			}
			st.Protocol = protocol
			for _, ev := range sampleEvents(t, st) {
				if next := checkMove(t, st, ev); next.Phase != phase {
					taken[edge{From: phase, To: next.Phase}] = true
				}
			}
		}
	}
	want := map[edge]bool{}
	for _, listed := range legalEdges() {
		want[listed] = true
	}
	if !maps.Equal(taken, want) {
		t.Errorf("events make the moves %v, want exactly %v", taken, want)
	}
}

func checkMove(tb testing.TB, st grab.State, ev grab.Event) grab.State {
	tb.Helper()
	what := fmt.Sprintf("%s %v %T", st.Protocol, st.Phase, ev)
	next, intents, err := grab.Transition(st, ev)
	if err != nil && (next != st || intents != nil) {
		tb.Errorf("%s: refused but answered %+v, %+v", what, next, intents)
	}
	if next != st && !next.UpdatedAt.After(st.UpdatedAt) {
		tb.Errorf("%s: changed without moving UpdatedAt", what)
	}
	if next.Phase != st.Phase && next.PhaseSince != clockAt(1000) {
		tb.Errorf("%s: moved with PhaseSince %v", what, next.PhaseSince)
	}
	if next.Admission != st.Admission || next.ID != st.ID || next.LookupKey != st.LookupKey {
		tb.Errorf("%s: changed a frozen fact", what)
	}
	if !next.Active.Named() && (next.Progress != 0 || !next.DownloadedAt.IsZero() || !next.LinksReadyAt.IsZero() ||
		next.ProviderPhase != grab.ProviderUnknown) {
		tb.Errorf("%s: keeps facts of a placement it does not hold: %+v", what, next)
	}
	var fails []grab.Intent
	for _, intent := range intents {
		if err = intent.Validate(); err != nil {
			tb.Errorf("%s: %v", what, err)
		}
		if intent.Kind == grab.IntentArrFail {
			fails = append(fails, intent)
		}
	}
	failed := next.FailureSeq > st.FailureSeq
	if failed != (next.Phase == grab.PhaseFailed && st.Phase != grab.PhaseFailed) || failed != (len(fails) == 1) {
		tb.Errorf("%s: failure %d after %d in %v with %d arr_fail intents",
			what, next.FailureSeq, st.FailureSeq, next.Phase, len(fails))
	}
	return next
}

func TestTransitionRefusesWhatIsNoEvent(t *testing.T) {
	t.Parallel()
	at := clockAt(9)
	for name, ev := range map[string]grab.Event{
		"none":                    nil,
		"submit_started":          grab.SubmitStarted{},
		"submit_observed":         grab.SubmitObserved{},
		"placement_attached":      grab.PlacementAttached{},
		"provider_observed":       grab.ProviderObserved{At: time.Unix(0, 0)},
		"usenet_ready":            grab.UsenetReady{NZBMetaID: "meta", At: time.Date(2263, 1, 1, 0, 0, 0, 0, time.UTC)},
		"usenet_failed":           grab.UsenetFailed{},
		"action_completed":        grab.ActionCompleted{},
		"action_failed":           grab.ActionFailed{},
		"retry_requested":         grab.RetryRequested{},
		"delete_requested":        grab.DeleteRequested{},
		"deadline_expired":        grab.DeadlineExpired{},
		"*grab.SubmitStarted":     (*grab.SubmitStarted)(nil),
		"*grab.SubmitObserved":    (*grab.SubmitObserved)(nil),
		"*grab.PlacementAttached": (*grab.PlacementAttached)(nil),
		"*grab.ProviderObserved":  (*grab.ProviderObserved)(nil),
		"*grab.UsenetReady":       (*grab.UsenetReady)(nil),
		"*grab.UsenetFailed":      (*grab.UsenetFailed)(nil),
		"*grab.ActionCompleted":   (*grab.ActionCompleted)(nil),
		"*grab.ActionFailed":      (*grab.ActionFailed)(nil),
		"*grab.RetryRequested":    (*grab.RetryRequested)(nil),
		"*grab.DeleteRequested":   &grab.DeleteRequested{At: at},
		"*grab.DeadlineExpired":   (*grab.DeadlineExpired)(nil),
	} {
		for _, phase := range grab.Phases() {
			st := inPhase(t, phase)
			next, intents, err := grab.Transition(st, ev)
			refused, ok := errors.AsType[*grab.RefusedEventError](err)
			if !ok || refused.Event != name || refused.Phase != phase || refused.Reason == "" {
				t.Errorf("Transition(%s) in %v = %v", name, phase, err)
			}
			if next != st || intents != nil {
				t.Errorf("Transition(%s) in %v = %+v, %+v; want nothing moved", name, phase, next, intents)
			}
		}
	}
	for _, phase := range []grab.Phase{grab.PhaseInvalid, grab.PhaseDeleting + 1} {
		for _, ev := range sampleEvents(t, grab.State{}) {
			st := grab.State{ID: "g", Phase: phase}
			if next, intents, err := grab.Transition(st, ev); err == nil || next != st || intents != nil {
				t.Errorf("%T in %v = %+v, %+v, %v; want a refusal", ev, phase, next, intents, err)
			}
		}
	}
}

func TestNewFreezesTheAdmission(t *testing.T) {
	t.Parallel()
	local := time.FixedZone("local", 3600)
	st := admit(t, grab.ProtocolTorrent, func(p *grab.NewParams) { p.At = clockAt(0).In(local) })
	want := grab.State{
		ID: "g", LookupKey: "hash", Protocol: grab.ProtocolTorrent, ReleaseName: "Release",
		Admission: params(grab.ProtocolTorrent).Admission, Phase: grab.PhaseQueued,
		PhaseSince: clockAt(0), CreatedAt: clockAt(0), UpdatedAt: clockAt(0),
	}
	if st != want {
		t.Errorf("New = %+v, want %+v", st, want)
	}
	if nzb := admit(t, grab.ProtocolNZB); nzb.LookupKey != "HASH" {
		t.Errorf("an NZB id became %q", nzb.LookupKey)
	}
	for name, tc := range map[string]struct {
		edit func(*grab.NewParams)
		want string
	}{
		"no id":           {func(p *grab.NewParams) { p.ID = "" }, "no readable id"},
		"broken id":       {func(p *grab.NewParams) { p.ID = "\xff" }, "no readable id"},
		"no lookup key":   {func(p *grab.NewParams) { p.LookupKey = "" }, "no readable lookup key"},
		"broken key":      {func(p *grab.NewParams) { p.LookupKey = "\xff" }, "no readable lookup key"},
		"no protocol":     {func(p *grab.NewParams) { p.Protocol = "" }, "protocol"},
		"other protocol":  {func(p *grab.NewParams) { p.Protocol = "usenet" }, "protocol"},
		"no release name": {func(p *grab.NewParams) { p.ReleaseName = "" }, "no release name"},
		"no time":         {func(p *grab.NewParams) { p.At = time.Time{} }, "no admission time"},
		"no directory":    {func(p *grab.NewParams) { p.Admission.DownloadDir = "" }, "download root"},
		"shared directory": {
			func(p *grab.NewParams) { p.Admission.DownloadDir = "/downloads/tv/Release" }, "does not end in",
		},
		"a time past 2262": {
			func(p *grab.NewParams) { p.At = time.Date(2263, 1, 1, 0, 0, 0, 0, time.UTC) }, "no admission time",
		},
		"no action": {func(p *grab.NewParams) { p.Admission.DownloadAction = "" }, "download action"},
	} {
		p := params(grab.ProtocolTorrent)
		tc.edit(&p)
		if got, err := grab.New(p); err == nil || !strings.Contains(err.Error(), tc.want) || got != (grab.State{}) {
			t.Errorf("%s: New = %+v, %v; want %q", name, got, err, tc.want)
		}
	}
}

func TestSubmitObserved(t *testing.T) {
	t.Parallel()
	before := inPhase(t, grab.PhaseSubmitting)
	rejection := outcome.ProviderRejected(outcome.PlacementContext{Provider: provider}, "not cached")
	accepted := []outcome.ObservationKind{
		outcome.ObsQueued, outcome.ObsDownloading, outcome.ObsFinalizingNoLinks, outcome.ObsReady,
		outcome.ObsNotYetVisible,
	}
	for _, obs := range observations() {
		next, intents, err := grab.Transition(before, grab.SubmitObserved{Observation: obs, At: clockAt(5)})
		want, count := grab.PhaseQueued, 0
		switch obs.Kind() {
		case outcome.ObsThrottled:
			want = grab.PhaseThrottled
			if next.ThrottleCount != 1 {
				t.Errorf("throttle count = %d", next.ThrottleCount)
			}
		case outcome.ObsProviderRejected:
			want, count = grab.PhaseFailed, 1
		case outcome.ObsInvalid, outcome.ObsQueued, outcome.ObsDownloading, outcome.ObsFinalizingNoLinks,
			outcome.ObsReady, outcome.ObsNotYetVisible:
			want = grab.PhaseSubmitting
			if next != before {
				t.Errorf("%v changed the grab to %+v", obs, next)
			}
		case outcome.ObsConfirmedAbsent, outcome.ObsTransientError, outcome.ObsAccountError:
		}
		if refused := slices.Contains(accepted, obs.Kind()); (err != nil) != refused {
			t.Errorf("%v: %v", obs, err)
		}
		if next.Phase != want || len(intents) != count {
			t.Errorf("%v: phase %v with %d intents, want %v with %d", obs, next.Phase, len(intents), want, count)
		}
	}
	next, intents, err := grab.Transition(before, grab.SubmitObserved{Observation: rejection, At: clockAt(5)})
	if err != nil {
		t.Fatal(err)
	}
	if next.FailureSeq != 1 || next.FailureReason != "not cached" || next.FailureAt != clockAt(5) ||
		next.FailureVerdict.Kind() != outcome.VerdictProviderRejected {
		t.Errorf("a rejected submit became %+v", next)
	}
	want := []grab.Intent{{
		Kind: grab.IntentArrFail, GrabID: "g", FailureSeq: 1, Arr: "sonarr", Provider: provider, DownloadID: "hash",
		ReleaseName: "Release", Verdict: outcome.VerdictOnRelease(rejection), Reason: "not cached",
	}}
	if !slices.Equal(intents, want) {
		t.Errorf("intents = %+v, want %+v", intents, want)
	}
}

func TestAnNZBNeverCarriesAProviderVerdict(t *testing.T) {
	t.Parallel()
	rejected := outcome.ProviderRejected(seen(), why)
	st := move(t, admit(t, grab.ProtocolNZB), grab.SubmitStarted{At: clockAt(1)})
	for _, ev := range []grab.Event{
		grab.SubmitObserved{Observation: rejected, At: clockAt(2)}, attached(t, 2),
		grab.UsenetFailed{Verdict: outcome.VerdictOnRelease(rejected), At: clockAt(2)},
		grab.UsenetReady{At: clockAt(2)},
	} {
		if next, intents, err := grab.Transition(st, ev); err == nil || next != st || intents != nil {
			t.Errorf("%T on an NZB = %+v, %+v, %v; want a refusal", ev, next, intents, err)
		}
	}
	if next := move(t, st, polled(t, 2, rejected)); next != st {
		t.Errorf("a poll changed an NZB to %+v", next)
	}
}

func TestAStalePollIsIgnored(t *testing.T) {
	t.Parallel()
	other := func(provider, account, torrentID string, attempt grab.AttemptID) grab.PlacementRef {
		ref, err := grab.NewPlacementRef(provider, account, torrentID, attempt)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	stale := map[string]grab.PlacementRef{
		"attempt": other(provider, account, torrent, 2), "provider": other("torbox", account, torrent, 1),
		"account": other(provider, "spare", torrent, 1), "torrent": other(provider, account, "DEF", 1),
		"nothing": {},
	}
	for _, phase := range grab.Phases() {
		st := inPhase(t, phase)
		for name, ref := range stale {
			for _, obs := range observations() {
				ev := grab.ProviderObserved{Placement: ref, Observation: obs, RecoveryExhausted: true, At: clockAt(9)}
				if next, intents, err := grab.Transition(st, ev); err != nil || next != st || intents != nil {
					t.Errorf("%v on another %s in %v = %+v, %+v, %v", obs, name, phase, next, intents, err)
				}
			}
		}
	}
}

func TestAnAnswerAboutAnotherPlacementIsIgnored(t *testing.T) {
	t.Parallel()
	st := inPhase(t, grab.PhaseProvider)
	for name, edit := range map[string]func(*outcome.PlacementContext){
		"provider": func(p *outcome.PlacementContext) { p.Provider = "torbox" },
		"account":  func(p *outcome.PlacementContext) { p.AccountID = "spare" },
		"torrent":  func(p *outcome.PlacementContext) { p.ProviderTorrentID = "DEF" },
	} {
		about := seen()
		edit(&about)
		for _, obs := range []outcome.Observation{
			outcome.ProviderRejected(about, why), outcome.Ready(about), outcome.ConfirmedAbsent(about, why),
		} {
			next, intents, err := grab.Transition(st, polled(t, 9, obs))
			if err != nil || next != st || intents != nil {
				t.Errorf("%v about another %s = %+v, %+v, %v", obs, name, next, intents, err)
			}
		}
	}
	unnamed := outcome.ProviderRejected(outcome.PlacementContext{Provider: provider}, why)
	if next := move(t, st, polled(t, 9, unnamed)); next.Phase != grab.PhaseFailed {
		t.Errorf("a rejection that names only its provider left the grab in %v", next.Phase)
	}
}

func TestProviderObservedFromProvider(t *testing.T) {
	t.Parallel()
	before := inPhase(t, grab.PhaseProvider)
	before.Progress = 0.25
	for _, obs := range observations() {
		next, intents, err := grab.Transition(before, polled(t, 9, obs))
		if err != nil {
			t.Errorf("%v: %v", obs, err)
		}
		want := before
		want.UpdatedAt = clockAt(9)
		wantIntents := 0
		switch obs.Kind() {
		case outcome.ObsInvalid, outcome.ObsNotYetVisible, outcome.ObsTransientError, outcome.ObsAccountError:
			want = before
		case outcome.ObsQueued:
			want.ProviderPhase, want.Progress, want.StalledSince = grab.ProviderQueued, 0, clockAt(9)
		case outcome.ObsDownloading:
			want.ProviderPhase, want.Progress = grab.ProviderDownloading, 0.5
		case outcome.ObsFinalizingNoLinks:
			want.Phase, want.PhaseSince, want.DownloadedAt = grab.PhaseAwaitingLinks, clockAt(9), clockAt(9)
			want.ProviderPhase, want.Progress, want.StalledSince = grab.ProviderFinalizing, 1, clockAt(9)
		case outcome.ObsReady:
			want.Phase, want.PhaseSince, want.DownloadedAt = grab.PhaseActing, clockAt(9), clockAt(9)
			want.ProviderPhase, want.Progress, want.LinksReadyAt = grab.ProviderReady, 1, clockAt(9)
		case outcome.ObsConfirmedAbsent:
			want.Phase, want.PhaseSince, want.Active = grab.PhaseQueued, clockAt(9), grab.PlacementRef{}
			want.ProviderPhase, want.Progress = grab.ProviderUnknown, 0
		case outcome.ObsThrottled:
			want.Phase, want.PhaseSince, want.ThrottleCount = grab.PhaseThrottled, clockAt(9), 1
		case outcome.ObsProviderRejected:
			want.Phase, want.PhaseSince, want.Active = grab.PhaseFailed, clockAt(9), grab.PlacementRef{}
			want.ProviderPhase, want.Progress = grab.ProviderUnknown, 0
			want.FailureSeq, want.FailureReason, want.FailureAt = 1, why, clockAt(9)
			want.FailureVerdict = outcome.VerdictOnRelease(obs)
			wantIntents = 2
		}
		if next != want {
			t.Errorf("%v:\n got %+v\nwant %+v", obs, next, want)
		}
		if len(intents) != wantIntents {
			t.Errorf("%v: %d intents, want %d", obs, len(intents), wantIntents)
		}
	}
}

func TestARejectedPlacementIsFailedAndDeleted(t *testing.T) {
	t.Parallel()
	obs := outcome.ProviderRejected(seen(), "dead torrent")
	verdict := outcome.VerdictOnRelease(obs)
	remove := grab.Intent{
		Kind: grab.IntentProviderDelete, GrabID: "g", Provider: provider, DownloadID: "hash", ReleaseName: "Release",
		Placement: reference(t, torrent, 1), Verdict: verdict, Reason: "dead torrent",
	}
	tell := grab.Intent{
		Kind: grab.IntentArrFail, GrabID: "g", FailureSeq: 1, Arr: "sonarr", Provider: provider, DownloadID: "hash",
		ReleaseName: "Release", Placement: reference(t, torrent, 1), Verdict: verdict, Reason: "dead torrent",
	}
	for _, phase := range []grab.Phase{grab.PhaseProvider, grab.PhaseAwaitingLinks} {
		_, intents, err := grab.Transition(inPhase(t, phase), polled(t, 9, obs))
		if err != nil || !slices.Equal(intents, []grab.Intent{tell, remove}) {
			t.Errorf("%v: intents = %+v, %v", phase, intents, err)
		}
	}
	unowned := move(t, admit(t, grab.ProtocolTorrent, manual), grab.SubmitStarted{At: clockAt(1)}, attached(t, 2))
	next, intents, err := grab.Transition(unowned, polled(t, 9, obs))
	if err != nil || !slices.Equal(intents, []grab.Intent{remove}) || next.FailureSeq != 1 {
		t.Errorf("a manual grab: %+v, intents %+v, %v", next, intents, err)
	}
}

func TestAwaitingLinksKeepsTheFirstDownloadTime(t *testing.T) {
	t.Parallel()
	st := inPhase(t, grab.PhaseAwaitingLinks)
	for _, obs := range []outcome.Observation{
		{}, outcome.FinalizingNoLinks(seen()), outcome.Queued(seen(), 0), outcome.Downloading(seen(), 0.5),
	} {
		if next, intents, err := grab.Transition(st, polled(t, 9, obs)); err != nil || next != st || intents != nil {
			t.Errorf("%v while awaiting links = %+v, %+v, %v; want nothing changed", obs, next, intents, err)
		}
	}
	ready := move(t, st, polled(t, 9, outcome.Ready(seen())))
	if ready.Phase != grab.PhaseActing || ready.DownloadedAt != clockAt(3) || ready.LinksReadyAt != clockAt(9) {
		t.Errorf("ready after waiting = %+v", ready)
	}
}

func TestStalledSinceFollowsProgress(t *testing.T) {
	t.Parallel()
	st := inPhase(t, grab.PhaseProvider)
	for second, step := range []struct {
		progress float64
		stalled  time.Time
	}{
		{0.1, time.Time{}}, {0.1, clockAt(11)}, {0.1, clockAt(11)}, {0.2, time.Time{}}, {0.1, clockAt(14)},
		{0.1, clockAt(14)}, {0.3, time.Time{}},
	} {
		st = move(t, st, polled(t, 10+second, outcome.Downloading(seen(), step.progress)))
		if st.Progress != step.progress || st.StalledSince != step.stalled {
			t.Errorf("poll %d at %v: progress %v stalled since %v, want %v",
				second, step.progress, st.Progress, st.StalledSince, step.stalled)
		}
	}
	stalled := move(t, st, polled(t, 20, outcome.Downloading(seen(), 0.3)))
	for _, obs := range []outcome.Observation{
		outcome.Throttled(seen(), why), outcome.Ready(seen()), outcome.NotYetVisible(seen(), why),
		outcome.TransientError(seen(), why), outcome.AccountError(seen(), why),
	} {
		if next := move(t, stalled, polled(t, 21, obs)); stalled.StalledSince.IsZero() || !next.StalledSince.IsZero() {
			t.Errorf("%v left a download stalled since %v as %+v", obs, stalled.StalledSince, next)
		}
	}
}

func TestAnOutageNeverFailsAGrab(t *testing.T) {
	t.Parallel()
	p := seen()
	for _, given := range []struct {
		phase grab.Phase
		busy  outcome.Observation
	}{{grab.PhaseAwaitingLinks, outcome.FinalizingNoLinks(p)}, {grab.PhaseProvider, outcome.Downloading(p, 0)}} {
		for _, outage := range []outcome.Observation{
			outcome.TransientError(p, why), outcome.AccountError(p, why), outcome.NotYetVisible(p, why),
		} {
			t.Run(given.phase.String()+" "+outage.String(), func(t *testing.T) {
				t.Parallel()
				armed := move(t, inPhase(t, given.phase), polled(t, 5, given.busy))
				checkOutage(t, armed, given.busy, outage)
			})
		}
	}
}

func checkOutage(tb testing.TB, armed grab.State, busy, outage outcome.Observation) {
	tb.Helper()
	deadline, ok := grab.NextDeadline(armed, limits(), time.Time{})
	if !ok {
		tb.Fatal("no deadline while the provider answers")
	}
	out := move(tb, armed, polled(tb, 6, outage), polled(tb, 90_000, outage))
	if due, set := grab.NextDeadline(out, limits(), time.Time{}); set || out.Phase != armed.Phase ||
		out.DownloadedAt != armed.DownloadedAt {
		tb.Errorf("during the outage %+v is due %+v; want no deadline", out, due)
	}
	late, owes, err := grab.Transition(out, grab.DeadlineExpired{Deadline: deadline, At: clockAt(90_001)})
	if err != nil || late != out || owes != nil {
		tb.Errorf("the old deadline = %+v, %+v, %v; want nothing changed", late, owes, err)
	}
	ready := move(tb, out, polled(tb, 90_002, outcome.Ready(seen())))
	if ready.Phase != grab.PhaseActing || ready.FailureSeq != 0 {
		tb.Errorf("ready after the outage = %+v, want it acting", ready)
	}
	again := move(tb, out, polled(tb, 90_002, busy))
	if due, set := grab.NextDeadline(again, limits(), time.Time{}); !set || due.Since != clockAt(90_002) {
		tb.Errorf("after the outage it is due %+v, want it counted from the first answer", due)
	}
}

func TestAwaitingLinksIsTimedWhateverTheProviderAnswers(t *testing.T) {
	t.Parallel()
	out := move(t, inPhase(t, grab.PhaseAwaitingLinks), polled(t, 5, outcome.TransientError(seen(), why)))
	for _, obs := range []outcome.Observation{
		outcome.FinalizingNoLinks(seen()), outcome.Queued(seen(), 0), outcome.Downloading(seen(), 0.5),
	} {
		next := move(t, out, polled(t, 9, obs), polled(t, 12, obs))
		if next.Phase != grab.PhaseAwaitingLinks || next.StalledSince != clockAt(9) || next.DownloadedAt != clockAt(3) {
			t.Errorf("%v after an outage = %+v, want the wait counted from 9", obs, next)
		}
	}
}

func TestAnAbsentPlacementCarriesNoVerdict(t *testing.T) {
	t.Parallel()
	st := inPhase(t, grab.PhaseAwaitingLinks)
	poll := polled(t, 9, outcome.ConfirmedAbsent(seen(), "gone"))
	next, intents, err := grab.Transition(st, poll)
	if err != nil || next.Phase != grab.PhaseQueued || next.Active.Named() || intents != nil || next.FailureSeq != 0 {
		t.Errorf("absent = %+v, %+v, %v; want a clean requeue", next, intents, err)
	}
	poll.RecoveryExhausted = true
	next, intents, err = grab.Transition(st, poll)
	if err != nil || next.Phase != grab.PhaseFailed || next.Active.Named() || next.FailureReason != "gone" ||
		next.FailureVerdict != (outcome.ReleaseVerdict{}) {
		t.Errorf("absent for good = %+v, %v; want a failure without a verdict", next, err)
	}
	if len(intents) != 1 || intents[0].Kind != grab.IntentArrFail || intents[0].Placement != st.Active ||
		intents[0].Verdict != (outcome.ReleaseVerdict{}) {
		t.Errorf("absent for good owes %+v, want one arr_fail without a verdict", intents)
	}
}

func TestANamedPlacementIsAdoptedOrReleased(t *testing.T) {
	t.Parallel()
	incoming := grab.PlacementAttached{
		Placement: reference(t, "DEF", 2), AddedAt: clockAt(9), ProviderPhase: grab.ProviderDownloading, At: clockAt(9),
	}
	for _, phase := range grab.Phases() {
		st := inPhase(t, phase)
		next, intents, err := grab.Transition(st, incoming)
		if err != nil {
			t.Errorf("%v: %v", phase, err)
			continue
		}
		if slices.Contains([]grab.Phase{grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting}, phase) {
			if next.Phase != grab.PhaseProvider || next.Active != incoming.Placement || intents != nil ||
				next.ProviderPhase != grab.ProviderDownloading {
				t.Errorf("%v: %+v, %+v; want it adopted", phase, next, intents)
			}
			continue
		}
		if next != st || len(intents) != 1 || intents[0].Kind != grab.IntentProviderDelete ||
			intents[0].Placement != incoming.Placement {
			t.Errorf("%v: %+v, %+v; want it released", phase, next, intents)
		}
	}
}

func TestAReplacedPlacementIsReleasedOnceAnotherIsHeld(t *testing.T) {
	t.Parallel()
	throttled := move(t, inPhase(t, grab.PhaseProvider), polled(t, 3, outcome.Throttled(seen(), why)))
	if !throttled.Active.Named() {
		t.Fatal("a throttled poll forgot the placement")
	}
	submitting := move(t, throttled, grab.SubmitStarted{At: clockAt(4)})
	for torrentID, released := range map[string]int{torrent: 0, "DEF": 1} {
		ev := grab.PlacementAttached{Placement: reference(t, torrentID, 2), AddedAt: clockAt(5), At: clockAt(5)}
		next, intents, err := grab.Transition(submitting, ev)
		if err != nil || next.Active != ev.Placement || len(intents) != released {
			t.Errorf("resubmitted as %s = %+v, %+v, %v; want %d released", torrentID, next, intents, err, released)
		}
		if released == 1 && intents[0].Placement != throttled.Active {
			t.Errorf("released %+v, want the placement it replaced", intents[0].Placement)
		}
	}
	_, intents, err := grab.Transition(submitting,
		grab.SubmitObserved{Observation: outcome.ProviderRejected(seen(), why), At: clockAt(5)})
	if err != nil || len(intents) != 2 || intents[1].Kind != grab.IntentProviderDelete {
		t.Errorf("a rejected resubmit owes %+v, %v; want the old placement deleted too", intents, err)
	}
	same := attached(t, 9)
	same.Placement = reference(t, torrent, 2)
	acting := inPhase(t, grab.PhaseActing)
	if next, extra, sameErr := grab.Transition(acting, same); sameErr != nil || next != acting || extra != nil {
		t.Errorf("the held torrent added again = %+v, %+v, %v; want nothing", next, extra, sameErr)
	}
}

func TestPlacementAttachedNeedsAnIdentity(t *testing.T) {
	t.Parallel()
	st := inPhase(t, grab.PhaseSubmitting)
	for name, edit := range map[string]func(*grab.PlacementAttached){
		"no placement":  func(e *grab.PlacementAttached) { e.Placement = grab.PlacementRef{} },
		"no add time":   func(e *grab.PlacementAttached) { e.AddedAt = time.Time{} },
		"unknown phase": func(e *grab.PlacementAttached) { e.ProviderPhase = "stalled" },
	} {
		ev := attached(t, 5)
		edit(&ev)
		if next, intents, err := grab.Transition(st, ev); err == nil || next != st || intents != nil {
			t.Errorf("%s: %+v, %+v, %v; want a refusal", name, next, intents, err)
		}
	}
}

func TestUsenetFlow(t *testing.T) {
	t.Parallel()
	queued := admit(t, grab.ProtocolNZB)
	submitting := move(t, queued, grab.SubmitStarted{At: clockAt(1)})
	for _, st := range []grab.State{queued, submitting} {
		next, intents, err := grab.Transition(st, grab.UsenetReady{NZBMetaID: "meta", At: clockAt(2)})
		if err != nil || next.Phase != grab.PhaseActing || next.NZBMetaID != "meta" || intents != nil {
			t.Errorf("usenet ready = %+v, %+v, %v", next, intents, err)
		}
	}
	acting := move(t, submitting, grab.UsenetReady{NZBMetaID: "meta", At: clockAt(2)})
	missing := outcome.ArticlesMissing(answertest.Missing(t))
	for _, st := range []grab.State{queued, submitting, acting} {
		for _, verdict := range []outcome.ReleaseVerdict{{}, missing} {
			next, intents, err := grab.Transition(st, grab.UsenetFailed{Verdict: verdict, Reason: why, At: clockAt(3)})
			if err != nil || next.Phase != grab.PhaseFailed || next.FailureVerdict != verdict || next.FailureSeq != 1 {
				t.Errorf("usenet failed with %v = %+v, %v", verdict, next, err)
			}
			want := []grab.Intent{{
				Kind: grab.IntentArrFail, GrabID: "g", FailureSeq: 1, Arr: "sonarr", Provider: "usenet",
				DownloadID: "HASH", ReleaseName: "Release", Verdict: verdict, Reason: why,
			}}
			if !slices.Equal(intents, want) {
				t.Errorf("usenet failed with %v owes %+v, want %+v", verdict, intents, want)
			}
		}
	}
	complete := move(t, acting, grab.ActionCompleted{At: clockAt(4)})
	_, intents, err := grab.Transition(complete, grab.UsenetFailed{Verdict: missing, At: clockAt(5)})
	if err == nil || intents != nil {
		t.Errorf("a complete grab failed: %+v, %v", intents, err)
	}
}

func TestActionFailed(t *testing.T) {
	t.Parallel()
	st := inPhase(t, grab.PhaseActing)
	next, intents, err := grab.Transition(st, grab.ActionFailed{Reason: why, At: clockAt(9)})
	if err != nil || next != st || intents != nil {
		t.Errorf("a retryable failure = %+v, %+v, %v; want nothing changed", next, intents, err)
	}
	next, intents, err = grab.Transition(st, grab.ActionFailed{Permanent: true, At: clockAt(9)})
	if err != nil || next.Phase != grab.PhaseFailed || next.FailureVerdict != (outcome.ReleaseVerdict{}) ||
		next.FailureReason == "" || next.Active != st.Active {
		t.Errorf("a permanent failure = %+v, %v", next, err)
	}
	if len(intents) != 1 || intents[0].Kind != grab.IntentArrFail || intents[0].Verdict != next.FailureVerdict {
		t.Errorf("a permanent failure owes %+v, want one arr_fail", intents)
	}
}

func TestDeleteCleansUpWhatTheGrabHolds(t *testing.T) {
	t.Parallel()
	for _, phase := range grab.Phases() {
		st := inPhase(t, phase)
		want := []string{"dir_cleanup:g"}
		if st.Active.Named() {
			want = append(want, "provider_delete:g:1")
		}
		if phase == grab.PhaseDeleting {
			want = nil
		}
		next, intents, err := grab.Transition(st, grab.DeleteRequested{At: clockAt(9)})
		if err != nil || next.Phase != grab.PhaseDeleting || next.Active.Named() {
			t.Errorf("%v: %+v, %v", phase, next, err)
		}
		if got := keys(intents); !slices.Equal(got, want) {
			t.Errorf("%v: owes %q, want %q", phase, got, want)
		}
		if phase == grab.PhaseDeleting && next != st {
			t.Errorf("a second delete = %+v; want nothing changed", next)
		}
		if len(intents) > 0 && intents[0].DownloadDir != "/downloads/tv/g" {
			t.Errorf("%v: cleans up %q", phase, intents[0].DownloadDir)
		}
	}
}

func TestDeleteKeepingFilesOwesNoCleanup(t *testing.T) {
	t.Parallel()
	for _, phase := range grab.Phases() {
		st := inPhase(t, phase)
		var want []string
		if st.Active.Named() && phase != grab.PhaseDeleting {
			want = []string{"provider_delete:g:1"}
		}
		next, intents, err := grab.Transition(st, grab.DeleteRequested{At: clockAt(9), KeepFiles: true})
		if err != nil || next.Phase != grab.PhaseDeleting || next.Active.Named() {
			t.Errorf("%v: %+v, %v", phase, next, err)
		}
		if got := keys(intents); !slices.Equal(got, want) {
			t.Errorf("%v: owes %q, want %q", phase, got, want)
		}
	}
}

func keys(intents []grab.Intent) []string {
	var out []string
	for _, intent := range intents {
		out = append(out, intent.DedupeKey())
	}
	return out
}

func TestLateResultsOfADeletedGrabAreIgnored(t *testing.T) {
	t.Parallel()
	st := inPhase(t, grab.PhaseDeleting)
	for _, ev := range sampleEvents(t, st) {
		next, intents, err := grab.Transition(st, ev)
		_, starts := ev.(grab.SubmitStarted)
		_, retries := ev.(grab.RetryRequested)
		if next != st {
			t.Errorf("%T moved a deleting grab", ev)
		}
		if _, attaches := ev.(grab.PlacementAttached); !attaches && intents != nil {
			t.Errorf("%T owes %+v", ev, intents)
		}
		if (starts || retries) && err == nil {
			t.Errorf("%T was accepted by a deleting grab", ev)
		}
	}
}

func TestRetryKeepsTheFailureCount(t *testing.T) {
	t.Parallel()
	failed := inPhase(t, grab.PhaseFailed)
	failed.ThrottleCount = 4
	again := move(t, failed, grab.RetryRequested{At: clockAt(9)})
	if again.Phase != grab.PhaseQueued || again.FailureSeq != 1 || again.FailureReason != "" ||
		!again.FailureAt.IsZero() || again.ThrottleCount != 0 || again.Active != failed.Active {
		t.Errorf("retried = %+v", again)
	}
	next, intents, err := grab.Transition(move(t, again, grab.SubmitStarted{At: clockAt(10)}),
		grab.SubmitObserved{Observation: outcome.ProviderRejected(seen(), why), At: clockAt(11)})
	if err != nil || next.FailureSeq != 2 || intents[0].DedupeKey() != "arr_fail:g:2" {
		t.Errorf("a second failure = %+v, %+v, %v", next, intents, err)
	}
}

func TestUpdatedAtMovesEvenWhenTheClockDoesNot(t *testing.T) {
	t.Parallel()
	st := admit(t, grab.ProtocolTorrent)
	next := move(t, st, grab.SubmitStarted{At: st.UpdatedAt.Add(-time.Hour)})
	if want := st.UpdatedAt.Add(time.Nanosecond); next.UpdatedAt != want {
		t.Errorf("UpdatedAt = %v, want %v", next.UpdatedAt, want)
	}
	if next.PhaseSince != st.UpdatedAt.Add(-time.Hour) {
		t.Errorf("PhaseSince = %v, want the time of the event", next.PhaseSince)
	}
}
