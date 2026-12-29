package outcome

import "slices"

func ReduceSubmitObservations(observations []Observation) Observation {
	strength := func(observation Observation) int {
		return slices.Index(weakestSubmitKindFirst(), observation.Kind())
	}
	var strongest Observation
	for i, observation := range observations {
		if i == 0 || strength(observation) > strength(strongest) {
			strongest = observation
		}
	}
	return strongest
}

func weakestSubmitKindFirst() []ObservationKind {
	return []ObservationKind{
		ObsProviderRejected, ObsAccountError, ObsConfirmedAbsent, ObsTransientError, ObsThrottled,
		ObsInvalid,
		ObsNotYetVisible, ObsQueued, ObsDownloading, ObsFinalizingNoLinks, ObsReady,
	}
}
