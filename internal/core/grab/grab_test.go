package grab_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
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
		"none":                   nil,
		"provider_observed":      grab.ProviderObserved{Placement: ref, Observation: ready},
		"*grab.ProviderObserved": (*grab.ProviderObserved)(nil),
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

func TestPlacementRefRoundTripsThroughJSON(t *testing.T) {
	t.Parallel()
	ref, err := grab.NewPlacementRef("realdebrid", "main", "ABC", 7)
	if err != nil {
		t.Fatal(err)
	}
	const named = `{"provider":"realdebrid","account_id":"main","provider_torrent_id":"ABC","attempt_id":7}`
	for want, given := range map[string]grab.PlacementRef{named: ref, `{}`: {}} {
		text, marshalErr := json.Marshal(given)
		if marshalErr != nil || string(text) != want {
			t.Errorf("Marshal = %s, %v; want %s", text, marshalErr, want)
		}
		got := ref
		if err = json.Unmarshal([]byte(want), &got); err != nil || got != given {
			t.Errorf("Unmarshal(%s) = %+v, %v; want %+v", want, got, err, given)
		}
	}
	got := ref
	if err = json.Unmarshal([]byte("null"), &got); err != nil || got != (grab.PlacementRef{}) {
		t.Errorf("Unmarshal(null) = %+v, %v; want the zero value", got, err)
	}
	for name, text := range map[string]string{
		"no provider":      strings.Replace(named, `"realdebrid"`, `""`, 1),
		"no account":       strings.Replace(named, `"main"`, `""`, 1),
		"no torrent":       strings.Replace(named, `"ABC"`, `""`, 1),
		"zero torrent":     strings.Replace(named, `"ABC"`, `"0"`, 1),
		"zero attempt":     strings.Replace(named, `7`, `0`, 1),
		"negative attempt": strings.Replace(named, `7`, `-7`, 1),
		"only an attempt":  `{"attempt_id":7}`,
		"unknown field":    `{"placement_id":"ABC"}`,
		"wrong type":       `{"attempt_id":"7"}`,
		"not an object":    `"ABC"`,
	} {
		kept := ref
		if err = json.Unmarshal([]byte(text), &kept); err == nil || kept != ref {
			t.Errorf("%s: Unmarshal(%s) = %+v, %v; want a refusal that changes nothing", name, text, kept, err)
		}
	}
}

func TestIntentRoundTripsThroughJSON(t *testing.T) {
	t.Parallel()
	ref, err := grab.NewPlacementRef("realdebrid", "main", "ABC", 7)
	if err != nil {
		t.Fatal(err)
	}
	for name, given := range map[string]grab.Intent{
		"arr fail": {
			Kind: grab.IntentArrFail, GrabID: "g", Placement: ref,
			Verdict: outcome.ArticlesMissing(answertest.Missing(t)), Reason: "gone",
		},
		"directory cleanup": {Kind: grab.IntentDirCleanup, GrabID: "g"},
	} {
		text, marshalErr := json.Marshal(given)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		var got grab.Intent
		if err = json.Unmarshal(text, &got); err != nil || got != given {
			t.Errorf("%s: %s became %+v, %v; want %+v", name, text, got, err, given)
		}
	}
	for _, text := range []string{
		`{"kind":"arr_fail","verdict":"none"}`,
		`{"kind":"provider_delete","placement":{"provider":"realdebrid","attempt_id":7}}`,
	} {
		var got grab.Intent
		if err = json.Unmarshal([]byte(text), &got); err == nil {
			t.Errorf("Unmarshal(%s) = %+v, want a refusal", text, got)
		}
	}
}
