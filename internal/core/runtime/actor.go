package runtime

import (
	"context"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task/keyed"
)

type signal uint8

const (
	signalNone signal = iota
	signalWake
	signalNudge
	signalTick
	signalNow
	signalSettled
	signalWithdrawn
	signalStillWanted
)

type message struct {
	signal signal
	plan   plan
}

func (m message) class() keyed.Class {
	if m.signal == signalWake || m.signal == signalNudge {
		return keyed.Observation
	}
	return keyed.Command
}

func (m message) coalesceKey() string {
	if m.signal == signalNudge {
		return "nudge"
	}
	return "wake"
}

type plan struct {
	phase  grab.Phase
	tries  int
	due    time.Time
	nudged bool
}

func (p plan) holds(why signal, now time.Time) bool {
	if !now.Before(p.due) || p.phase == grab.PhaseDeleting {
		return false
	}
	polling := p.phase == grab.PhaseProvider || p.phase == grab.PhaseAwaitingLinks
	return why == signalWake || why == signalNudge && (p.nudged || p.tries > 0 || !polling)
}

func (p plan) idle() bool { return p.due.IsZero() }

type flight struct {
	child   keyed.ChildID
	aloft   bool
	pending signal
}

type appointment struct {
	timer keyed.TimerID
	plan  plan
}

type timetable struct {
	mu      sync.Mutex
	entries map[string]appointment
}

func (t *timetable) book(grabID string, entry appointment) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries[grabID] = entry
}

func (t *timetable) take(grabID string) (appointment, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, found := t.entries[grabID]
	delete(t.entries, grabID)
	return entry, found
}

func (t *timetable) booked(grabID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, found := t.entries[grabID]
	return found
}

type effects = keyed.Effects[string, message]

type grabHandler struct {
	runtime *Runtime
}

func (h *grabHandler) Activate(context.Context, string) flight { return flight{} }

func (h *grabHandler) Handle(_ context.Context, grabID string, held *flight, received message, fx *effects) {
	switch received.signal {
	case signalWake, signalNudge, signalTick, signalNow:
		if held.aloft {
			held.pending = max(held.pending, received.signal)
			h.reconsider(grabID, fx)
			return
		}
		h.launch(grabID, held, received.signal, h.recall(grabID, fx), fx)
	case signalSettled:
		h.settled(grabID, held, received.plan, fx)
	case signalWithdrawn:
		if held.aloft {
			fx.CancelAwait(held.child)
		}
	case signalNone, signalStillWanted:
	}
}

func (h *grabHandler) recall(grabID string, fx *effects) plan {
	entry, found := h.runtime.timetable.take(grabID)
	if found {
		fx.CancelTimer(entry.timer)
	}
	return entry.plan
}

func (h *grabHandler) launch(grabID string, held *flight, why signal, prior plan, fx *effects) {
	run := func(ctx context.Context) message {
		return message{signal: signalSettled, plan: h.runtime.step(ctx, grabID, why, prior)}
	}
	broken := func(error) message {
		tries := prior.tries + 1
		due := h.runtime.now().Add(h.runtime.timing.retry(tries))
		return message{signal: signalSettled, plan: plan{phase: prior.phase, tries: tries, due: due}}
	}
	child, err := fx.GoTracked("step", run, broken)
	if err != nil {
		return
	}
	held.child, held.aloft, held.pending = child, true, signalNone
}

func (h *grabHandler) settled(grabID string, held *flight, next plan, fx *effects) {
	pending := held.pending
	*held = flight{}
	if pending != signalNone {
		h.launch(grabID, held, pending, next, fx)
		return
	}
	if next.idle() {
		return
	}
	wait := max(0, next.due.Sub(h.runtime.now()))
	timer := fx.After(wait, message{signal: signalTick})
	h.runtime.timetable.book(grabID, appointment{timer: timer, plan: next})
}

func (h *grabHandler) reconsider(grabID string, fx *effects) {
	look := func(ctx context.Context) message {
		snapshot, found, err := h.runtime.store.GetGrab(ctx, grabID)
		if err == nil && (!found || snapshot.State.Phase == grab.PhaseDeleting) {
			return message{signal: signalWithdrawn}
		}
		return message{signal: signalStillWanted}
	}
	unknown := func(any) message { return message{signal: signalStillWanted} }
	if _, err := fx.Go("reconsider", look, unknown); err != nil {
		return
	}
}

func (r *Runtime) step(ctx context.Context, grabID string, why signal, prior plan) plan {
	snapshot, found, err := r.store.GetGrab(ctx, grabID)
	if err != nil {
		r.log.Error().Err(err).Str("grab_id", grabID).Msg("Could not read a grab")
		return r.again(prior.phase, prior.tries+1)
	}
	if !found {
		return plan{}
	}
	phase := snapshot.State.Phase
	if prior.phase != phase {
		prior = plan{phase: phase}
	}
	if prior.holds(why, r.now()) {
		return prior
	}
	next := r.advance(ctx, snapshot, why, prior)
	next.nudged = why == signalNudge
	return next
}

func (r *Runtime) advance(ctx context.Context, snapshot store.GrabSnapshot, why signal, prior plan) plan {
	switch phase := snapshot.State.Phase; phase {
	case grab.PhaseQueued:
		return r.obtain(ctx, snapshot, prior.tries)
	case grab.PhaseThrottled:
		if due := r.deadline(snapshot.State); why != signalNow && r.now().Before(due) {
			return plan{phase: phase, due: due}
		}
		return r.obtain(ctx, snapshot, prior.tries)
	case grab.PhaseSubmitting:
		return r.resume(ctx, snapshot)
	case grab.PhaseProvider, grab.PhaseAwaitingLinks:
		return r.poll(ctx, snapshot, prior.tries)
	case grab.PhaseActing:
		return r.act(ctx, snapshot, prior.tries)
	case grab.PhaseDeleting:
		return r.reap(ctx, snapshot, prior.tries)
	case grab.PhaseInvalid, grab.PhaseComplete, grab.PhaseFailed:
	}
	return plan{}
}

func (r *Runtime) again(phase grab.Phase, tries int) plan {
	return plan{phase: phase, tries: tries, due: r.now().Add(r.timing.retry(tries))}
}

func (r *Runtime) at(phase grab.Phase, wait time.Duration) plan {
	return plan{phase: phase, due: r.now().Add(wait)}
}

func (r *Runtime) follow(st grab.State) plan {
	switch st.Phase {
	case grab.PhaseComplete, grab.PhaseFailed, grab.PhaseInvalid:
		return plan{}
	case grab.PhaseThrottled, grab.PhaseSubmitting:
		if due := r.deadline(st); !due.IsZero() {
			return plan{phase: st.Phase, due: due}
		}
	case grab.PhaseQueued, grab.PhaseProvider, grab.PhaseAwaitingLinks, grab.PhaseActing, grab.PhaseDeleting:
	}
	return r.at(st.Phase, 0)
}

func (r *Runtime) deadline(st grab.State) time.Time {
	deadline, found := grab.NextDeadline(st, r.timing.Deadlines, r.heldSince())
	if !found {
		return time.Time{}
	}
	return deadline.Due
}

func (r *Runtime) resume(ctx context.Context, snapshot store.GrabSnapshot) plan {
	st := snapshot.State
	event := grab.Event(grab.SubmitObserved{Observation: interrupted(), At: r.now()})
	if st.PhaseSince.After(r.heldSince()) {
		deadline, found := grab.NextDeadline(st, r.timing.Deadlines, r.heldSince())
		if found && r.now().Before(deadline.Due) {
			return plan{phase: st.Phase, due: deadline.Due}
		}
		event = grab.DeadlineExpired{Deadline: deadline, At: r.now()}
	}
	return r.settle(ctx, st.ID, 0, func(now store.GrabSnapshot) change {
		if now.State.Phase != st.Phase || !now.State.PhaseSince.Equal(st.PhaseSince) {
			return change{}
		}
		return change{event: event}
	})
}
