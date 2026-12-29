package grab

import (
	"fmt"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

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

type AttemptID int64

type PlacementRef struct {
	provider          string
	accountID         string
	providerTorrentID string
	attemptID         AttemptID
}

func NewPlacementRef(provider, accountID, providerTorrentID string, attemptID AttemptID) (PlacementRef, error) {
	placement := outcome.PlacementContext{
		Provider: provider, AccountID: accountID, ProviderTorrentID: providerTorrentID,
	}
	if !placement.Named() || attemptID <= 0 {
		return PlacementRef{}, fmt.Errorf("placement %q/%q/%q attempt %d is unnamed",
			provider, accountID, providerTorrentID, attemptID)
	}
	return PlacementRef{
		provider: provider, accountID: accountID, providerTorrentID: providerTorrentID, attemptID: attemptID,
	}, nil
}

func (r PlacementRef) Provider() string { return r.provider }

func (r PlacementRef) AccountID() string { return r.accountID }

func (r PlacementRef) ProviderTorrentID() string { return r.providerTorrentID }

func (r PlacementRef) AttemptID() AttemptID { return r.attemptID }

type Admission struct {
	ProfileName      string
	Category         string
	DownloadAction   profile.DownloadAction
	DownloadUncached bool
	OwningArr        string
	Manual           bool
	DownloadDir      string
}

type State struct {
	ID         string
	Phase      Phase
	PhaseSince time.Time
	Admission  Admission
	Active     PlacementRef
}

type Event interface {
	event() string
}

type ProviderObserved struct {
	Placement   PlacementRef
	Observation outcome.Observation
	At          time.Time
}

func (ProviderObserved) event() string { return "provider_observed" }

type IntentKind string

const (
	IntentArrFail        IntentKind = "arr_fail"
	IntentProviderDelete IntentKind = "provider_delete"
	IntentDirCleanup     IntentKind = "dir_cleanup"
	IntentArrReacquire   IntentKind = "arr_reacquire"
)

type Intent struct {
	Kind      IntentKind
	GrabID    string
	Placement PlacementRef
	Verdict   outcome.ReleaseVerdict
	Reason    string
}

type RefusedEventError struct {
	Phase Phase
	Event string
}

func (e *RefusedEventError) Error() string {
	return "event " + e.Event + " refused in phase " + e.Phase.String()
}

func Transition(st State, ev Event) (State, []Intent, error) {
	name := "none"
	if ev != nil {
		name = ev.event()
	}
	return st, nil, &RefusedEventError{Phase: st.Phase, Event: name}
}
