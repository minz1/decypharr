package bandwidth_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
)

const (
	mib   = 1 << 20
	burst = 256 << 10
)

func TestWaitHoldsTransfersToTheLimit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := bandwidth.New(mib)
		start := time.Now()
		for range 40 {
			if err := l.Wait(t.Context(), burst); err != nil {
				t.Fatal(err)
			}
		}
		want := time.Duration(40*burst-burst) * time.Second / mib
		if got := time.Since(start); got < want-time.Millisecond || got > want+time.Millisecond {
			t.Fatalf("10MiB at 1MiB/s took %s, want %s", got, want)
		}
	})
}

func TestNoLimitDoesNotWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, l := range []*bandwidth.Limiter{nil, bandwidth.New(0), bandwidth.New(-1)} {
			start := time.Now()
			if err := l.Wait(t.Context(), 100*mib); err != nil {
				t.Fatal(err)
			}
			if got := time.Since(start); got != 0 {
				t.Fatalf("an uncapped wait took %s", got)
			}
			if got := l.Limit(); got != 0 {
				t.Fatalf("Limit = %d, want 0", got)
			}
		}
	})
}

func TestTakeChargesTheNextWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := bandwidth.New(mib)
		start := time.Now()
		l.Take(burst + 2*mib)
		if got := time.Since(start); got != 0 {
			t.Fatalf("Take blocked for %s", got)
		}
		if err := l.Wait(t.Context(), mib); err != nil {
			t.Fatal(err)
		}
		if got := time.Since(start); got != 3*time.Second {
			t.Fatalf("the wait after Take took %s, want 3s", got)
		}
	})
}

func TestWaitEndsWithItsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := bandwidth.New(1)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := l.Wait(ctx, mib); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Wait = %v, want the context's error", err)
		}
	})
}

func TestSetLimitReleasesWaiters(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := bandwidth.New(1)
		start := time.Now()
		done := make(chan error, 1)
		go func() { done <- l.Wait(t.Context(), mib) }()
		synctest.Wait()
		l.SetLimit(0)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := time.Since(start); got != 0 {
			t.Fatalf("the waiter stayed %s after the cap was removed", got)
		}
	})
}

func TestSpeedAveragesTheLastSeconds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := bandwidth.New(0)
		for range 3 {
			l.Take(3 * mib)
			time.Sleep(time.Second)
		}
		if got := l.Speed(); got != 3*mib {
			t.Fatalf("Speed = %d, want %d", got, 3*mib)
		}
		time.Sleep(4 * time.Second)
		if got := l.Speed(); got != 0 {
			t.Fatalf("Speed after an idle period = %d, want 0", got)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestTransportHoldsResponseBodies(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := bandwidth.New(mib)
		client := &http.Client{Transport: l.Transport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(make([]byte, burst+2*mib))),
			}, nil
		}))}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://cdn.example/file", nil)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		n, err := io.Copy(io.Discard, resp.Body)
		if err != nil || n != burst+2*mib {
			t.Fatalf("copied %d bytes, %v", n, err)
		}
		if got := time.Since(start); got < 2*time.Second-time.Millisecond || got > 2*time.Second+time.Millisecond {
			t.Fatalf("the body took %s, want 2s", got)
		}
	})
}

func TestLimiterTravelsInAContext(t *testing.T) {
	t.Parallel()
	if got := bandwidth.FromContext(t.Context()); got != nil {
		t.Fatalf("FromContext without a limiter = %v, want nil", got)
	}
	l := bandwidth.New(mib)
	if got := bandwidth.FromContext(bandwidth.NewContext(t.Context(), l)); got != l {
		t.Fatalf("FromContext = %p, want %p", got, l)
	}
}
