package request

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

const maxThrottle = 2 * time.Hour

type Throttle struct {
	until atomic.Int64
}

func (t *Throttle) Trip(d time.Duration) bool {
	if t == nil || d <= 0 {
		return false
	}
	deadline := time.Now().Add(min(d, maxThrottle)).UnixNano()
	for {
		current := t.until.Load()
		if deadline <= current {
			return false
		}
		if t.until.CompareAndSwap(current, deadline) {
			return true
		}
	}
}

func (t *Throttle) Remaining() time.Duration {
	if t == nil {
		return 0
	}
	return max(time.Until(time.Unix(0, t.until.Load())), 0)
}

type ThrottledError struct {
	RetryAfter time.Duration
}

func (e *ThrottledError) Error() string {
	if e.RetryAfter <= 0 {
		return "provider rate limit reached"
	}
	return fmt.Sprintf("provider rate limit reached, retry in %s", e.RetryAfter.Round(time.Second))
}

func (e *ThrottledError) IsRetryable() bool {
	return true
}

// RetryAfter returns the positive wait a response asks for, either as
// delay-seconds or as an HTTP date. Huge second counts saturate instead of
// overflowing into a negative duration.
func RetryAfter(resp *http.Response) time.Duration {
	if resp == nil {
		return 0
	}
	return ParseRetryAfter(resp.Header.Get("Retry-After"))
}

func ParseRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		switch {
		case secs <= 0:
			return 0
		case secs > int64(math.MaxInt64/time.Second):
			return math.MaxInt64
		}
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(time.Until(at), 0)
	}
	return 0
}
