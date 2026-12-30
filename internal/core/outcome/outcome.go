package outcome

import (
	"github.com/sirrobot01/decypharr/internal/core/outcome/internal/sealed"
	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

type PlacementContext = sealed.PlacementContext

type Observation = sealed.Observation

type ObservationKind = sealed.ObservationKind

const (
	ObsInvalid           = sealed.ObsInvalid
	ObsQueued            = sealed.ObsQueued
	ObsDownloading       = sealed.ObsDownloading
	ObsFinalizingNoLinks = sealed.ObsFinalizingNoLinks
	ObsReady             = sealed.ObsReady
	ObsNotYetVisible     = sealed.ObsNotYetVisible
	ObsConfirmedAbsent   = sealed.ObsConfirmedAbsent
	ObsProviderRejected  = sealed.ObsProviderRejected
	ObsThrottled         = sealed.ObsThrottled
	ObsTransientError    = sealed.ObsTransientError
	ObsAccountError      = sealed.ObsAccountError
)

func Queued(placement PlacementContext, progress float64) Observation {
	return sealed.NewProgress(ObsQueued, placement, progress)
}

func Downloading(placement PlacementContext, progress float64) Observation {
	return sealed.NewProgress(ObsDownloading, placement, progress)
}

func FinalizingNoLinks(placement PlacementContext) Observation {
	return sealed.NewProgress(ObsFinalizingNoLinks, placement, 1)
}

func Ready(placement PlacementContext) Observation {
	return sealed.NewProgress(ObsReady, placement, 1)
}

func NotYetVisible(placement PlacementContext, reason string) Observation {
	return sealed.NewPlaced(ObsNotYetVisible, placement, reason)
}

func ConfirmedAbsent(placement PlacementContext, reason string) Observation {
	return sealed.NewPlaced(ObsConfirmedAbsent, placement, reason)
}

func ProviderRejected(placement PlacementContext, reason string) Observation {
	return sealed.NewRefusal(ObsProviderRejected, placement, reason)
}

func Throttled(placement PlacementContext, reason string) Observation {
	return sealed.NewRefusal(ObsThrottled, placement, reason)
}

func TransientError(placement PlacementContext, reason string) Observation {
	return sealed.NewRefusal(ObsTransientError, placement, reason)
}

func AccountError(placement PlacementContext, reason string) Observation {
	return sealed.NewRefusal(ObsAccountError, placement, reason)
}

type ReleaseVerdict = sealed.ReleaseVerdict

type VerdictKind = sealed.VerdictKind

const (
	VerdictNone             = sealed.VerdictNone
	VerdictArticlesMissing  = sealed.VerdictArticlesMissing
	VerdictProviderRejected = sealed.VerdictProviderRejected
	VerdictContentRejected  = sealed.VerdictContentRejected
)

func ArticlesMissing(answer nntp.Answer) ReleaseVerdict {
	if answer.Kind() == nntp.AnswerMissing {
		return sealed.NewVerdict(VerdictArticlesMissing)
	}
	return ReleaseVerdict{}
}

func ContentRejected(result gate.Result) ReleaseVerdict {
	if result.Status() == gate.StatusRejected {
		return sealed.NewVerdict(VerdictContentRejected)
	}
	return ReleaseVerdict{}
}

func VerdictOnRelease(observation Observation) ReleaseVerdict {
	if observation.Kind() == ObsProviderRejected {
		return sealed.NewVerdict(VerdictProviderRejected)
	}
	return ReleaseVerdict{}
}
