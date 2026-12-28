package request_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/request"
)

type trippingLimiter struct {
	throttle *request.Throttle
	on       int64
	takes    atomic.Int64
}

func (l *trippingLimiter) Take() time.Time {
	if l.takes.Add(1) == l.on {
		l.throttle.Trip(time.Hour)
	}
	return time.Time{}
}

func TestACooldownTrippedWhileWaitingForTheLimiterStopsTheAttempt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		tripOn, sent int64
	}{
		"first attempt": {tripOn: 1, sent: 0},
		"retry":         {tripOn: 2, sent: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			}))
			t.Cleanup(server.Close)
			throttle := new(request.Throttle)
			client := request.New(zerolog.Nop(), nil, request.WithMaxRetries(1), request.WithThrottle(throttle),
				request.WithRateLimiter(&trippingLimiter{throttle: throttle, on: tc.tripOn}))

			err := get(t, client, server.URL)
			if _, ok := errors.AsType[*request.ThrottledError](err); !ok {
				t.Fatalf("error = %v, want ThrottledError", err)
			}
			if calls.Load() != tc.sent {
				t.Fatalf("requests sent = %d, want %d", calls.Load(), tc.sent)
			}
		})
	}
}
