package grab

import "fmt"

type Phase uint8

const (
	PhaseInvalid Phase = iota
	PhaseQueued
	PhaseThrottled
	PhaseSubmitting
	PhaseProvider
	PhaseAwaitingLinks
	PhaseActing
	PhaseComplete
	PhaseFailed
	PhaseDeleting
)

func (p Phase) String() string {
	switch p {
	case PhaseInvalid:
		return "invalid"
	case PhaseQueued:
		return "queued"
	case PhaseThrottled:
		return "throttled"
	case PhaseSubmitting:
		return "submitting"
	case PhaseProvider:
		return "provider"
	case PhaseAwaitingLinks:
		return "awaiting_links"
	case PhaseActing:
		return "acting"
	case PhaseComplete:
		return "complete"
	case PhaseFailed:
		return "failed"
	case PhaseDeleting:
		return "deleting"
	}
	return fmt.Sprintf("phase(%d)", uint8(p))
}

func Phases() []Phase {
	return []Phase{
		PhaseQueued, PhaseThrottled, PhaseSubmitting, PhaseProvider, PhaseAwaitingLinks,
		PhaseActing, PhaseComplete, PhaseFailed, PhaseDeleting,
	}
}

func ParsePhase(name string) (Phase, error) {
	for _, phase := range Phases() {
		if phase.String() == name {
			return phase, nil
		}
	}
	return PhaseInvalid, fmt.Errorf("unknown grab phase %q", name)
}

func Successors(phase Phase) []Phase {
	switch phase {
	case PhaseQueued:
		return []Phase{PhaseSubmitting, PhaseProvider, PhaseActing, PhaseFailed, PhaseDeleting}
	case PhaseThrottled:
		return []Phase{PhaseQueued, PhaseSubmitting, PhaseProvider, PhaseDeleting}
	case PhaseSubmitting:
		return []Phase{PhaseQueued, PhaseThrottled, PhaseProvider, PhaseActing, PhaseFailed, PhaseDeleting}
	case PhaseProvider:
		return []Phase{PhaseQueued, PhaseThrottled, PhaseAwaitingLinks, PhaseActing, PhaseFailed, PhaseDeleting}
	case PhaseAwaitingLinks:
		return []Phase{PhaseQueued, PhaseThrottled, PhaseActing, PhaseFailed, PhaseDeleting}
	case PhaseActing:
		return []Phase{PhaseComplete, PhaseFailed, PhaseDeleting}
	case PhaseComplete:
		return []Phase{PhaseDeleting}
	case PhaseFailed:
		return []Phase{PhaseQueued, PhaseDeleting}
	case PhaseInvalid, PhaseDeleting:
	}
	return nil
}
