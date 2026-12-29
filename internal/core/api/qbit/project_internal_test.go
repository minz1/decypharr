package qbit

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func TestProjectionCoversEveryPhase(t *testing.T) {
	t.Parallel()
	providers := []grab.ProviderPhase{
		grab.ProviderUnknown, grab.ProviderQueued, grab.ProviderDownloading, grab.ProviderFinalizing,
		grab.ProviderReady,
	}
	want := map[grab.Phase]projection{
		grab.PhaseQueued:        {state: "queuedDL", listed: true},
		grab.PhaseThrottled:     {state: "queuedDL", listed: true},
		grab.PhaseSubmitting:    {state: "queuedDL", listed: true},
		grab.PhaseProvider:      {state: "downloading", progress: 0.25, listed: true},
		grab.PhaseAwaitingLinks: {state: "downloading", progress: 1, listed: true},
		grab.PhaseActing:        {state: "moving", progress: 0.25, listed: true},
		grab.PhaseComplete:      {state: "pausedUP", progress: 1, listed: true},
		grab.PhaseFailed:        {state: "error", progress: 0.25, listed: true},
		grab.PhaseDeleting:      {},
		grab.PhaseInvalid:       {},
	}
	for _, phase := range grab.Phases() {
		expected, known := want[phase]
		if !known {
			t.Errorf("phase %s has no expectation", phase)
			continue
		}
		for _, provider := range providers {
			got := project(phase, provider, 0.25)
			if phase == grab.PhaseProvider && provider == grab.ProviderQueued {
				expected.state = "queuedDL"
			} else if phase == grab.PhaseProvider {
				expected.state = "downloading"
			}
			if got != expected {
				t.Errorf("%s/%q: %+v, want %+v", phase, provider, got, expected)
			}
		}
	}
	if got := project(grab.PhaseInvalid, grab.ProviderUnknown, 1); got.listed {
		t.Errorf("an invalid phase is listed: %+v", got)
	}
}
