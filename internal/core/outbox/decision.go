package outbox

import (
	"errors"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
)

type action uint8

const (
	actRetry action = iota
	actAck
	actCancel
	actDead
	actDefer
)

func (a action) String() string {
	switch a {
	case actRetry:
		return "retry"
	case actAck:
		return "ack"
	case actCancel:
		return "cancel"
	case actDead:
		return "dead_letter"
	case actDefer:
		return "defer"
	}
	return "unknown"
}

type decision struct {
	action action
	reason string
	until  time.Time
}

func ack(reason string) decision { return decision{action: actAck, reason: reason} }

func retry(reason string) decision { return decision{action: actRetry, reason: reason} }

func cancel(reason string) decision { return decision{action: actCancel, reason: reason} }

func dead(reason string) decision { return decision{action: actDead, reason: reason} }

func deferUntil(until time.Time, reason string) decision {
	return decision{action: actDefer, reason: reason, until: until}
}

func fromDelivery(result arr.DeliveryResult) decision {
	reason := result.Kind.String() + ": " + result.Reason
	switch result.Kind {
	case arr.Delivered, arr.AlreadyHandled:
		return ack(reason)
	case arr.Withdrawn:
		return cancel(reason)
	case arr.Permanent:
		return dead(reason)
	case arr.DeliveryInvalid, arr.Retryable, arr.AuthError:
	}
	return retry(reason)
}

const (
	defaultBackoffBase   = 5 * time.Second
	defaultBackoffCap    = 15 * time.Minute
	defaultBackoffFactor = 2
)

type Backoff struct {
	Base   time.Duration
	Cap    time.Duration
	Factor float64
}

func (b Backoff) withDefaults() (Backoff, error) {
	if b.Base == 0 {
		b.Base = defaultBackoffBase
	}
	if b.Cap == 0 {
		b.Cap = defaultBackoffCap
	}
	if b.Factor == 0 {
		b.Factor = defaultBackoffFactor
	}
	if b.Base < 0 || b.Cap < b.Base || b.Factor < 1 {
		return Backoff{}, errors.New("the backoff needs a positive base, a cap no smaller and a factor of at least 1")
	}
	return b, nil
}

func (b Backoff) Delay(attempts int) time.Duration {
	delay := b.Base
	for i := 1; i < attempts && delay < b.Cap; i++ {
		delay = time.Duration(min(float64(delay)*b.Factor, float64(b.Cap)))
	}
	return min(delay, b.Cap)
}

const (
	defaultDeliveryAttempts  = 300
	defaultCleanupAttempts   = 20
	defaultReacquireAttempts = 50
)

type MaxAttempts struct {
	ArrFail        int
	ProviderDelete int
	DirCleanup     int
	ArrReacquire   int
}

func (m MaxAttempts) withDefaults() (MaxAttempts, error) {
	for _, limit := range []struct {
		value    *int
		fallback int
	}{
		{&m.ArrFail, defaultDeliveryAttempts},
		{&m.ProviderDelete, defaultDeliveryAttempts},
		{&m.DirCleanup, defaultCleanupAttempts},
		{&m.ArrReacquire, defaultReacquireAttempts},
	} {
		if *limit.value < 0 {
			return MaxAttempts{}, errors.New("max attempts are not negative")
		}
		if *limit.value == 0 {
			*limit.value = limit.fallback
		}
	}
	return m, nil
}

func (m MaxAttempts) of(kind grab.IntentKind) int {
	switch kind {
	case grab.IntentArrFail:
		return m.ArrFail
	case grab.IntentProviderDelete:
		return m.ProviderDelete
	case grab.IntentDirCleanup:
		return m.DirCleanup
	case grab.IntentArrReacquire:
		return m.ArrReacquire
	}
	return 0
}
