package outcome_test

import (
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

func at(provider string, build func(outcome.PlacementContext, string) outcome.Observation) outcome.Observation {
	return build(outcome.PlacementContext{Provider: provider, AccountID: "main", ProviderTorrentID: "ABC"}, why)
}

func TestReduceSubmitObservations(t *testing.T) {
	t.Parallel()
	rejected, throttled := at("a", outcome.ProviderRejected), at("b", outcome.Throttled)
	transient, account := at("c", outcome.TransientError), at("d", outcome.AccountError)
	absent, unseen := at("e", outcome.ConfirmedAbsent), at("f", outcome.NotYetVisible)
	invalid, queued := outcome.Observation{}, outcome.Queued(named(), 0)
	for name, tc := range map[string]struct {
		given []outcome.Observation
		want  outcome.Observation
	}{
		"nothing":                 {nil, invalid},
		"one invalid":             {[]outcome.Observation{invalid}, invalid},
		"one rejection":           {[]outcome.Observation{rejected}, rejected},
		"every provider rejects":  {[]outcome.Observation{rejected, at("z", outcome.ProviderRejected)}, rejected},
		"rejected and transient":  {[]outcome.Observation{rejected, transient}, transient},
		"rejected and throttled":  {[]outcome.Observation{rejected, throttled}, throttled},
		"rejected and account":    {[]outcome.Observation{rejected, account}, account},
		"rejected and absent":     {[]outcome.Observation{rejected, absent}, absent},
		"transient and throttled": {[]outcome.Observation{transient, throttled}, throttled},
		"transient and account":   {[]outcome.Observation{account, transient}, transient},
		"rejected and invalid":    {[]outcome.Observation{rejected, invalid}, invalid},
		"throttled and invalid":   {[]outcome.Observation{throttled, invalid}, invalid},
		"accepted and rejected":   {[]outcome.Observation{rejected, queued}, queued},
		"accepted and invalid":    {[]outcome.Observation{invalid, queued}, queued},
		"accepted but not seen":   {[]outcome.Observation{throttled, unseen, invalid}, unseen},
		"first of equals":         {[]outcome.Observation{throttled, at("z", outcome.Throttled)}, throttled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := outcome.ReduceSubmitObservations(tc.given); got != tc.want {
				t.Errorf("reduced to %+v, want %+v", got, tc.want)
			}
			reversed := slices.Clone(tc.given)
			slices.Reverse(reversed)
			if got := outcome.ReduceSubmitObservations(reversed); got.Kind() != tc.want.Kind() {
				t.Errorf("in reverse order it reduced to %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOnlyUnanimousRejectionCondemnsASubmit(t *testing.T) {
	t.Parallel()
	all := []outcome.Observation{{}}
	for _, tc := range constructors() {
		all = append(all, tc.build(named()))
	}
	for _, first := range all {
		for _, second := range all {
			got := outcome.ReduceSubmitObservations([]outcome.Observation{first, second})
			both := first.Kind() == outcome.ObsProviderRejected && second.Kind() == outcome.ObsProviderRejected
			if condemned := outcome.VerdictOnRelease(got).Kind() != outcome.VerdictNone; condemned != both {
				t.Errorf("%v with %v reduced to %v, condemned = %v", first, second, got, condemned)
			}
			if got != first && got != second {
				t.Errorf("%v with %v reduced to %v, which neither provider answered", first, second, got)
			}
		}
	}
}
