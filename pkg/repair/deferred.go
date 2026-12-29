package repair

import (
	"errors"
	"fmt"
	"time"
)

var ErrRepairDeferred = errors.New("repair deferred: a provider is still in its re-insert cooldown")

type DeferredError struct {
	Until   time.Time
	Refusal error
}

func (e *DeferredError) Error() string {
	msg := fmt.Sprintf("%v until %s", ErrRepairDeferred, e.Until.UTC().Format(time.RFC3339))
	if e.Refusal != nil {
		msg += ": " + e.Refusal.Error()
	}
	return msg
}

func (e *DeferredError) Unwrap() error { return ErrRepairDeferred }
