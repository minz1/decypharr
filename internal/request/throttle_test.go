package request_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/request"
)

const longLockout = 5 * time.Minute

type countingLimiter struct{ takes atomic.Int64 }

func (l *countingLimiter) Take() time.Time {
	l.takes.Add(1)
	return time.Time{}
}

func throttledServer(t *testing.T, retryAfter time.Duration, calls *atomic.Int64) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())))
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)
	return server
}

func get(t *testing.T, client *request.Client, url string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	return err
}

func TestLongRetryAfterParksEveryClientOfTheKey(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := throttledServer(t, longLockout, &calls)
	throttle := new(request.Throttle)
	options := []request.ClientOption{request.WithMaxRetries(3), request.WithThrottle(throttle)}

	err := get(t, request.New(zerolog.Nop(), nil, options...), server.URL)
	throttled, ok := errors.AsType[*request.ThrottledError](err)
	if !ok || throttled.RetryAfter != longLockout || !customerror.IsRetriableError(err) {
		t.Fatalf("error = %v, want a retriable %s ThrottledError", err, longLockout)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, a lockout must not be retried", calls.Load())
	}

	err = get(t, request.New(zerolog.Nop(), nil, options...), server.URL)
	if _, parked := errors.AsType[*request.ThrottledError](err); !parked || calls.Load() != 1 {
		t.Fatalf("second client: error = %v after %d calls, want the cooldown to stop it", err, calls.Load())
	}
}

func TestRetriesPassTheRateLimiterAndKeepTheStatus(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := throttledServer(t, 0, &calls)
	limiter := new(countingLimiter)
	client := request.New(zerolog.Nop(), nil, request.WithMaxRetries(1), request.WithRateLimiter(limiter))

	err := get(t, client, server.URL)
	if _, ok := errors.AsType[*request.ThrottledError](err); !ok {
		t.Fatalf("error = %v, want ThrottledError", err)
	}
	if calls.Load() != 2 || limiter.takes.Load() != calls.Load() {
		t.Fatalf("limiter charged %d times for %d requests, want 2 of 2", limiter.takes.Load(), calls.Load())
	}
}

func TestTripNeverShortensACooldown(t *testing.T) {
	t.Parallel()
	throttle := new(request.Throttle)
	throttle.Trip(time.Hour)
	if throttle.Trip(time.Minute) {
		t.Fatal("a shorter trip moved the deadline")
	}
	if got := throttle.Remaining(); got < 59*time.Minute {
		t.Fatalf("Remaining() = %s", got)
	}
	throttle.Trip(24 * time.Hour)
	if got := throttle.Remaining(); got > 2*time.Hour {
		t.Fatalf("Remaining() = %s, want the two hour cap", got)
	}
}

func TestDoOnceSendsOneRequestAndKeepsTheStatus(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := throttledServer(t, longLockout, &calls)
	limiter := new(countingLimiter)
	throttle := new(request.Throttle)
	client := request.New(zerolog.Nop(), nil, request.WithMaxRetries(3), request.WithRateLimiter(limiter),
		request.WithThrottle(throttle), request.WithHeaders(map[string]string{"X-Key": "v"}))

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.DoOnce(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || calls.Load() != 1 || limiter.takes.Load() != 1 {
		t.Fatalf("status %d after %d calls and %d limiter takes", resp.StatusCode, calls.Load(), limiter.takes.Load())
	}
	if req.Header.Get("X-Key") != "v" || throttle.Remaining() != 0 {
		t.Fatal("DoOnce must apply headers and leave the reaction to the caller")
	}
}

func TestDoOnceSendsOneRequestAndReturnsTheResponse(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := throttledServer(t, longLockout, &calls)
	throttle := new(request.Throttle)
	client := request.New(zerolog.Nop(), nil, request.WithMaxRetries(3), request.WithThrottle(throttle))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.DoOnce(req)
	if err != nil {
		t.Fatalf("DoOnce() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || calls.Load() != 1 {
		t.Fatalf("status %d after %d calls, want one 429", resp.StatusCode, calls.Load())
	}
	if throttle.Remaining() != 0 {
		t.Fatal("DoOnce leaves the cooldown to its caller")
	}
}
