package grab_test

import (
	"errors"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

func TestPlacementRefNeedsAFullIdentity(t *testing.T) {
	t.Parallel()
	ref, err := grab.NewPlacementRef("realdebrid", "main", "ABC", 7)
	if err != nil {
		t.Fatal(err)
	}
	if ref.Provider() != "realdebrid" || ref.AccountID() != "main" ||
		ref.ProviderTorrentID() != "ABC" || ref.AttemptID() != 7 {
		t.Errorf("ref = %+v", ref)
	}
	for name, tc := range map[string]struct {
		provider, account, torrentID string
		attempt                      grab.AttemptID
	}{
		"no provider":      {"", "main", "ABC", 7},
		"no account":       {"realdebrid", "", "ABC", 7},
		"no torrent":       {"realdebrid", "main", "", 7},
		"zero torrent":     {"realdebrid", "main", "0", 7},
		"no attempt":       {"realdebrid", "main", "ABC", 0},
		"negative attempt": {"realdebrid", "main", "ABC", -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, refErr := grab.NewPlacementRef(tc.provider, tc.account, tc.torrentID, tc.attempt)
			if refErr == nil || got != (grab.PlacementRef{}) {
				t.Errorf("NewPlacementRef = %+v, %v; want a refusal", got, refErr)
			}
		})
	}
}

func TestPhaseNames(t *testing.T) {
	t.Parallel()
	for want, phase := range []grab.Phase{
		grab.PhaseInvalid, grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting, grab.PhaseProvider,
		grab.PhaseAwaitingLinks, grab.PhaseActing, grab.PhaseComplete, grab.PhaseFailed, grab.PhaseDeleting,
	} {
		names := []string{
			"invalid", "queued", "throttled", "submitting", "provider",
			"awaiting_links", "acting", "complete", "failed", "deleting", "phase(10)",
		}
		if phase.String() != names[want] || (phase+1).String() != names[want+1] {
			t.Errorf("phase %d = %q, want %q", want, phase, names[want])
		}
	}
	var st grab.State
	if st.Phase != grab.PhaseInvalid {
		t.Errorf("the zero state is in phase %v", st.Phase)
	}
}

func TestTransitionRefusesEveryEventAndMovesNothing(t *testing.T) {
	t.Parallel()
	ref, err := grab.NewPlacementRef("realdebrid", "main", "ABC", 7)
	if err != nil {
		t.Fatal(err)
	}
	st := grab.State{ID: "g", Phase: grab.PhaseProvider, Active: ref}
	ready := outcome.Ready(outcome.PlacementContext{
		Provider: "realdebrid", AccountID: "main", ProviderTorrentID: "ABC",
	})
	for name, ev := range map[string]grab.Event{
		"none":              nil,
		"provider_observed": grab.ProviderObserved{Placement: ref, Observation: ready},
	} {
		next, intents, moveErr := grab.Transition(st, ev)
		refused, ok := errors.AsType[*grab.RefusedEventError](moveErr)
		if !ok || refused.Event != name || refused.Phase != grab.PhaseProvider {
			t.Errorf("Transition(%s) error = %v", name, moveErr)
		}
		if next != st || len(intents) != 0 {
			t.Errorf("Transition(%s) = %+v, %+v; want nothing moved", name, next, intents)
		}
	}
}
