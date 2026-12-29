package grab_test

import (
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

func TestNextDeadline(t *testing.T) {
	t.Parallel()
	stalled := move(t, inPhase(t, grab.PhaseProvider), polled(t, 5, outcome.Queued(seen(), 0)))
	preparing := move(t, admit(t, grab.ProtocolNZB), grab.SubmitStarted{At: clockAt(1)})
	throttled := func(count int) grab.State {
		st := inPhase(t, grab.PhaseThrottled)
		st.ThrottleCount = count
		return st
	}
	awaiting := inPhase(t, grab.PhaseAwaitingLinks)
	for name, tc := range map[string]struct {
		st   grab.State
		held time.Time
		want grab.Deadline
	}{
		"queued":     {st: inPhase(t, grab.PhaseQueued)},
		"submitting": {inPhase(t, grab.PhaseSubmitting), time.Time{}, due(grab.DeadlineSubmitting, 1, 61)},
		"preparing":  {preparing, time.Time{}, due(grab.DeadlineSubmitting, 1, 121)},
		"throttled":  {throttled(1), time.Time{}, due(grab.DeadlineThrottled, 2, 32)},
		"again":      {throttled(2), time.Time{}, due(grab.DeadlineThrottled, 2, 62)},
		"capped":     {throttled(900), time.Time{}, due(grab.DeadlineThrottled, 2, 122)},
		"moving":     {st: inPhase(t, grab.PhaseProvider)},
		"stalled":    {stalled, clockAt(4), due(grab.DeadlineStalled, 5, 185)},
		"stalled before a restart": {
			stalled, clockAt(1000), due(grab.DeadlineStalled, 5, 1180),
		},
		"awaiting links": {awaiting, clockAt(2), due(grab.DeadlineAwaitingLinks, 3, 243)},
		"awaiting links before a restart": {
			awaiting, clockAt(1000), due(grab.DeadlineAwaitingLinks, 3, 1240),
		},
		"held elsewhere": {inPhase(t, grab.PhaseSubmitting), clockAt(1000), due(grab.DeadlineSubmitting, 1, 61)},
		"acting":         {st: inPhase(t, grab.PhaseActing)},
		"complete":       {st: inPhase(t, grab.PhaseComplete)},
		"failed":         {st: inPhase(t, grab.PhaseFailed)},
		"deleting":       {st: inPhase(t, grab.PhaseDeleting)},
		"invalid":        {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := grab.NextDeadline(tc.st, limits(), tc.held)
			if got != tc.want || ok != (tc.want.Kind != grab.DeadlineNone) {
				t.Errorf("NextDeadline = %+v, %v; want %+v", got, ok, tc.want)
			}
			if none, set := grab.NextDeadline(tc.st, grab.Deadlines{}, tc.held); set {
				t.Errorf("without limits it is due %+v", none)
			}
		})
	}
}

func due(kind grab.DeadlineKind, since, at int) grab.Deadline {
	return grab.Deadline{Kind: kind, Since: clockAt(since), Due: clockAt(at)}
}

func TestDeadlineExpired(t *testing.T) {
	t.Parallel()
	stalled := move(t, inPhase(t, grab.PhaseProvider), polled(t, 5, outcome.Queued(seen(), 0)))
	for name, tc := range map[string]struct {
		st   grab.State
		want grab.Phase
	}{
		"submitting": {inPhase(t, grab.PhaseSubmitting), grab.PhaseQueued},
		"throttled":  {inPhase(t, grab.PhaseThrottled), grab.PhaseQueued},
		"stalled":    {stalled, grab.PhaseFailed},
		"awaiting":   {inPhase(t, grab.PhaseAwaitingLinks), grab.PhaseFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			deadline, ok := grab.NextDeadline(tc.st, limits(), time.Time{})
			if !ok {
				t.Fatal("no deadline")
			}
			refuseStale(t, tc.st, deadline)
			next, intents, err := grab.Transition(tc.st, grab.DeadlineExpired{Deadline: deadline, At: deadline.Due})
			if err != nil || next.Phase != tc.want || next.Active != tc.st.Active ||
				next.FailureVerdict != (outcome.ReleaseVerdict{}) {
				t.Errorf("expired = %+v, %v; want %v with its placement and no verdict", next, err, tc.want)
			}
			var want []grab.Intent
			if tc.want == grab.PhaseFailed {
				want = []grab.Intent{{
					Kind: grab.IntentArrFail, GrabID: "g", FailureSeq: 1, Arr: "sonarr", Provider: provider,
					DownloadID: "hash", ReleaseName: "Release", Placement: tc.st.Active, Reason: next.FailureReason,
				}}
			}
			if !slices.Equal(intents, want) {
				t.Errorf("expired owes %+v, want %+v", intents, want)
			}
		})
	}
}

func refuseStale(tb testing.TB, st grab.State, deadline grab.Deadline) {
	tb.Helper()
	early, moved, wrong := deadline, deadline, deadline
	early.Due = early.Due.Add(time.Hour)
	moved.Since = moved.Since.Add(time.Second)
	wrong.Kind++
	for _, stale := range []grab.Deadline{{}, early, moved, wrong} {
		next, intents, err := grab.Transition(st, grab.DeadlineExpired{Deadline: stale, At: deadline.Due})
		if err != nil || next != st || intents != nil {
			tb.Errorf("a stale deadline %+v = %+v, %+v, %v", stale, next, intents, err)
		}
	}
}

func TestDeadlineKindNames(t *testing.T) {
	t.Parallel()
	for kind, want := range []string{"none", "submitting", "throttled", "stalled", "awaiting_links", "unknown"} {
		if got := grab.DeadlineKind(kind).String(); got != want {
			t.Errorf("deadline kind %d = %q, want %q", kind, got, want)
		}
	}
}
