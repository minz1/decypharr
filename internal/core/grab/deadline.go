package grab

import "time"

type DeadlineKind uint8

const (
	DeadlineNone DeadlineKind = iota
	DeadlineSubmitting
	DeadlineThrottled
	DeadlineStalled
	DeadlineAwaitingLinks
)

func (k DeadlineKind) String() string {
	switch k {
	case DeadlineNone:
		return "none"
	case DeadlineSubmitting:
		return "submitting"
	case DeadlineThrottled:
		return "throttled"
	case DeadlineStalled:
		return "stalled"
	case DeadlineAwaitingLinks:
		return "awaiting_links"
	}
	return "unknown"
}

type Deadline struct {
	Kind  DeadlineKind
	Since time.Time
	Due   time.Time
}

type Deadlines struct {
	Submitting    time.Duration
	Preparing     time.Duration
	Throttled     time.Duration
	ThrottledMax  time.Duration
	Stalled       time.Duration
	AwaitingLinks time.Duration
}

func NextDeadline(st State, cfg Deadlines, heldSince time.Time) (Deadline, bool) {
	kind, since := clock(st)
	from, limit := since, time.Duration(0)
	switch kind {
	case DeadlineSubmitting:
		limit = cfg.Submitting
		if st.Protocol == ProtocolNZB {
			limit = cfg.Preparing
		}
	case DeadlineThrottled:
		limit = backoff(cfg.Throttled, cfg.ThrottledMax, st.ThrottleCount)
	case DeadlineStalled:
		from, limit = later(since, heldSince), cfg.Stalled
	case DeadlineAwaitingLinks:
		from, limit = later(since, heldSince), cfg.AwaitingLinks
	case DeadlineNone:
	}
	if since.IsZero() || limit <= 0 {
		return Deadline{}, false
	}
	return Deadline{Kind: kind, Since: since, Due: from.Add(limit)}, true
}

func clock(st State) (DeadlineKind, time.Time) {
	switch st.Phase {
	case PhaseSubmitting:
		return DeadlineSubmitting, st.PhaseSince
	case PhaseThrottled:
		return DeadlineThrottled, st.PhaseSince
	case PhaseProvider:
		return DeadlineStalled, st.StalledSince
	case PhaseAwaitingLinks:
		return DeadlineAwaitingLinks, st.StalledSince
	case PhaseInvalid, PhaseQueued, PhaseActing, PhaseComplete, PhaseFailed, PhaseDeleting:
	}
	return DeadlineNone, time.Time{}
}

func (d Deadline) expired(st State, at time.Time) bool {
	kind, since := clock(st)
	return kind != DeadlineNone && kind == d.Kind && since.Equal(d.Since) && !at.Before(d.Due)
}

func backoff(base, ceiling time.Duration, count int) time.Duration {
	wait := base
	for range count - 1 {
		if wait <= 0 || wait >= ceiling {
			break
		}
		wait = min(ceiling, wait+wait)
	}
	return wait
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
