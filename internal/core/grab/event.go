package grab

import (
	"fmt"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type Event interface {
	event()
}

type SubmitStarted struct {
	At time.Time
}

type SubmitObserved struct {
	Observation outcome.Observation
	At          time.Time
}

type PlacementAttached struct {
	Placement     PlacementRef
	AddedAt       time.Time
	ProviderPhase ProviderPhase
	At            time.Time
}

type ProviderObserved struct {
	Placement         PlacementRef
	Observation       outcome.Observation
	RecoveryExhausted bool
	At                time.Time
}

type UsenetReady struct {
	NZBMetaID string
	At        time.Time
}

type UsenetFailed struct {
	Verdict outcome.ReleaseVerdict
	Reason  string
	At      time.Time
}

type ActionCompleted struct {
	At time.Time
}

type ActionFailed struct {
	Permanent bool
	Reason    string
	At        time.Time
}

type RetryRequested struct {
	At time.Time
}

type DeleteRequested struct {
	At        time.Time
	KeepFiles bool
}

type DeadlineExpired struct {
	Deadline Deadline
	At       time.Time
}

func (SubmitStarted) event() {}

func (SubmitObserved) event() {}

func (PlacementAttached) event() {}

func (ProviderObserved) event() {}

func (UsenetReady) event() {}

func (UsenetFailed) event() {}

func (ActionCompleted) event() {}

func (ActionFailed) event() {}

func (RetryRequested) event() {}

func (DeleteRequested) event() {}

func (DeadlineExpired) event() {}

func describe(ev Event) (string, time.Time) {
	switch e := ev.(type) {
	case nil:
		return "none", time.Time{}
	case SubmitStarted:
		return "submit_started", e.At
	case SubmitObserved:
		return "submit_observed", e.At
	case PlacementAttached:
		return "placement_attached", e.At
	case ProviderObserved:
		return "provider_observed", e.At
	case UsenetReady:
		return "usenet_ready", e.At
	case UsenetFailed:
		return "usenet_failed", e.At
	case ActionCompleted:
		return "action_completed", e.At
	case ActionFailed:
		return "action_failed", e.At
	case RetryRequested:
		return "retry_requested", e.At
	case DeleteRequested:
		return "delete_requested", e.At
	case DeadlineExpired:
		return "deadline_expired", e.At
	}
	return fmt.Sprintf("%T", ev), time.Time{}
}

type RefusedEventError struct {
	Phase  Phase
	Event  string
	Reason string
}

func (e *RefusedEventError) Error() string {
	return "event " + e.Event + " refused in phase " + e.Phase.String() + ": " + e.Reason
}
