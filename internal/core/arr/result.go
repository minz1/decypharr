package arr

import (
	"net/http"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type DeliveryKind uint8

const (
	DeliveryInvalid DeliveryKind = iota
	Delivered
	AlreadyHandled
	Retryable
	Permanent
	AuthError
	Withdrawn
)

func (k DeliveryKind) String() string {
	switch k {
	case DeliveryInvalid:
		return "invalid"
	case Delivered:
		return "delivered"
	case AlreadyHandled:
		return "already_handled"
	case Retryable:
		return "retryable"
	case Permanent:
		return "permanent"
	case AuthError:
		return "auth_error"
	case Withdrawn:
		return "withdrawn"
	}
	return "unknown"
}

type DeliveryResult struct {
	Kind   DeliveryKind
	Status int
	Reason string
}

func (r DeliveryResult) Done() bool { return r.Kind == Delivered || r.Kind == AlreadyHandled }

func (r DeliveryResult) goneIsHandled() DeliveryResult {
	if r.Status == http.StatusNotFound {
		r.Kind = AlreadyHandled
	}
	return r
}

func retryable(reason string) DeliveryResult { return DeliveryResult{Kind: Retryable, Reason: reason} }

func permanent(reason string) DeliveryResult { return DeliveryResult{Kind: Permanent, Reason: reason} }

func classify(status int) DeliveryKind {
	switch {
	case status >= http.StatusOK && status < http.StatusMultipleChoices:
		return Delivered
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return AuthError
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return Permanent
	}
	return Retryable
}

func AuthorizesBlocklist(verdict outcome.ReleaseVerdict) bool {
	switch verdict.Kind() {
	case outcome.VerdictArticlesMissing, outcome.VerdictProviderRejected, outcome.VerdictContentRejected:
		return true
	case outcome.VerdictNone:
	}
	return false
}
