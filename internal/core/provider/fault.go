package provider

import (
	"net/http"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type FaultKind uint8

const (
	FaultNone FaultKind = iota
	FaultTransient
	FaultAccount
	FaultThrottled
	FaultRejected
	FaultMissing
)

type Fault struct {
	Kind   FaultKind
	Reason string
}

func (f Fault) Failed() bool { return f.Kind != FaultNone }

func (f Fault) Observation(placement outcome.PlacementContext) outcome.Observation {
	switch f.Kind {
	case FaultTransient, FaultMissing:
		return outcome.TransientError(placement, f.Reason)
	case FaultAccount:
		return outcome.AccountError(placement, f.Reason)
	case FaultThrottled:
		return outcome.Throttled(placement, f.Reason)
	case FaultRejected:
		return outcome.ProviderRejected(placement, f.Reason)
	case FaultNone:
	}
	return outcome.Observation{}
}

func TransientFault(reason string) Fault { return Fault{Kind: FaultTransient, Reason: reason} }

func ClassifyStatus(status int) FaultKind {
	switch {
	case status >= http.StatusOK && status < http.StatusMultipleChoices:
		return FaultNone
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return FaultAccount
	case status == http.StatusNotFound:
		return FaultMissing
	case status == http.StatusUnavailableForLegalReasons:
		return FaultRejected
	}
	return FaultTransient
}
