package outbox_test

import (
	"context"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const lockBackoffSlack = 500 * time.Millisecond

func (h *harness) live(c *outbox.Config) { c.Now = time.Now }

func (h *harness) run(e *outbox.Executor) func() {
	h.tb.Helper()
	ctx, cancel := context.WithCancel(h.tb.Context())
	var running sync.WaitGroup
	running.Go(func() {
		if err := e.Run(ctx); err != nil {
			h.tb.Errorf("Run = %v", err)
		}
	})
	return func() {
		cancel()
		running.Wait()
	}
}

func after(d time.Duration) {
	<-time.After(d)
	settle()
}

func settle() {
	synctest.Wait()
	<-time.After(lockBackoffSlack)
	synctest.Wait()
}

type flaky struct {
	mu       sync.Mutex
	replies  []int
	attempts []time.Time
}

func (f *flaky) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, `{"totalRecords":1,"records":[{"id":4,"downloadId":"hash-g1","eventType":"grabbed"}]}`)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts = append(f.attempts, time.Now())
	if len(f.replies) > 0 {
		w.WriteHeader(f.replies[0])
		f.replies = f.replies[1:]
	}
}

func (f *flaky) offsets(since time.Time) []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []time.Duration
	for _, at := range f.attempts {
		out = append(out, at.Sub(since))
	}
	return out
}

func TestAnArrOutageBacksOffAndRecovers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.clock = &clock{now: time.Now().Add(-time.Second)}
		h.rejected("g1")
		remote := &flaky{replies: []int{
			http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusServiceUnavailable,
		}}
		e := h.executor(h.live, func(c *outbox.Config) {
			c.Arrs = map[string]outbox.ArrClient{sonarr: arrClient(t, "http://sonarr", inProcess{remote})}
		})
		start := time.Now()
		stop := h.run(e)
		defer stop()
		after(34 * time.Second)
		h.expectState(grab.IntentArrFail, store.IntentPending)
		after(2 * time.Second)
		h.expectState(grab.IntentArrFail, store.IntentDone)
		want := []time.Duration{0, 5 * time.Second, 15 * time.Second, 35 * time.Second}
		if got := remote.offsets(start); !slices.Equal(got, want) {
			t.Errorf("attempts at %v, want %v", got, want)
		}
	})
}

func TestWakeDeliversWithoutWaitingForThePoll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.clock = &clock{now: time.Now().Add(-time.Second)}
		e := h.executor(h.live, func(c *outbox.Config) { c.PollInterval = time.Hour })
		stop := h.run(e)
		defer stop()
		settle()
		h.rejected("g1")
		after(time.Minute)
		h.expectState(grab.IntentArrFail, store.IntentPending)
		e.Wake()
		e.Wake()
		settle()
		h.expectState(grab.IntentArrFail, store.IntentDone)
	})
}

func TestThePollFindsWhatNothingAnnounced(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.clock = &clock{now: time.Now().Add(-time.Second)}
		e := h.executor(h.live, func(c *outbox.Config) { c.PollInterval = time.Minute })
		stop := h.run(e)
		defer stop()
		settle()
		h.rejected("g1")
		after(61 * time.Second)
		h.expectState(grab.IntentArrFail, store.IntentDone)
	})
}

func TestRunRecoversInterruptedIntents(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.clock = &clock{now: time.Now().Add(-time.Second)}
		h.rejected("g1")
		if _, err := h.store.LeaseDueIntents(t.Context(), time.Now(), 10); err != nil {
			t.Fatal(err)
		}
		h.reopen()
		stop := h.run(h.executor(h.live))
		defer stop()
		settle()
		h.expectState(grab.IntentArrFail, store.IntentDone)
		if got := h.arr.failures(); len(got) != 1 {
			t.Errorf("failed %d times", len(got))
		}
	})
}

func TestShutdownWaitsForTheHandlerAndKeepsTheWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.clock = &clock{now: time.Now().Add(-time.Second)}
		h.rejected("g1")
		h.rejected("g2")
		h.arr.result = arr.Retryable
		h.arr.onFail = func(ctx context.Context, _ arr.FailGrabRequest) { <-ctx.Done() }
		stop := h.run(h.executor(h.live, func(c *outbox.Config) { c.MaxAttempts.ArrFail = 1 }))
		settle()
		stop()
		if got := h.arr.failures(); len(got) != 1 {
			t.Errorf("handlers started = %d, want 1", len(got))
		}
		intents := h.intents(grab.IntentArrFail)
		for _, intent := range intents {
			if intent.State != store.IntentPending || intent.NextAttemptAt.After(time.Now()) {
				t.Errorf("intent = %+v, want pending and due", intent)
			}
		}
		if len(intents) != 2 {
			t.Errorf("intents = %d", len(intents))
		}
	})
}

func TestASlowHandlerIsBoundedAndOtherTargetsGoOn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.clock = &clock{now: time.Now().Add(-time.Second)}
		h.rejected("g1")
		h.enqueue(grab.DeleteOrphanPlacement("gone", key(), "test"))
		h.arr.result = arr.Retryable
		h.arr.onFail = func(ctx context.Context, _ arr.FailGrabRequest) { <-ctx.Done() }
		stop := h.run(h.executor(h.live, func(c *outbox.Config) { c.HandlerTimeout = time.Minute }))
		defer stop()
		settle()
		h.expectState(grab.IntentProviderDelete, store.IntentDone)
		h.expectState(grab.IntentArrFail, store.IntentRunning)
		after(time.Minute)
		h.expectState(grab.IntentArrFail, store.IntentPending)
	})
}

func TestARunningDeleteHoldsItsPlacement(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ghost := h.admit("ghost", grab.ProtocolTorrent)
	h.enqueue(grab.DeleteOrphanPlacement("gone", key(), "test"))
	submitting := h.step(ghost, grab.SubmitStarted{At: h.clock.Now()})
	var refused error
	h.provider.script = []func(outcome.PlacementContext) outcome.Observation{
		func(p outcome.PlacementContext) outcome.Observation {
			_, refused = h.store.AttachPlacement(t.Context(), h.placement(submitting, "T1"))
			return outcome.ConfirmedAbsent(p, "deleted")
		},
	}
	h.drain(h.executor())
	if refused == nil {
		t.Error("a grab took the placement while it was being deleted")
	}
}

func TestNewRefusesWhatItCannotRunWith(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*outbox.Config){
		"no store":       func(c *outbox.Config) { c.Store = nil },
		"no root":        func(c *outbox.Config) { c.DownloadsRoot = "" },
		"relative root":  func(c *outbox.Config) { c.DownloadsRoot = "downloads" },
		"the filesystem": func(c *outbox.Config) { c.DownloadsRoot = "/" },
		"nil provider":   func(c *outbox.Config) { c.Providers = []outbox.ProviderClient{nil} },
		"two providers": func(c *outbox.Config) {
			c.Providers = []outbox.ProviderClient{&fakeProvider{}, &fakeProvider{}}
		},
		"batch":     func(c *outbox.Config) { c.BatchSize = -1 },
		"poll":      func(c *outbox.Config) { c.PollInterval = -1 },
		"timeout":   func(c *outbox.Config) { c.HandlerTimeout = -1 },
		"window":    func(c *outbox.Config) { c.Breaker.Window = -1 },
		"threshold": func(c *outbox.Config) { c.Breaker.Threshold = -1 },
		"base":      func(c *outbox.Config) { c.Backoff.Base = -1 },
		"cap":       func(c *outbox.Config) { c.Backoff.Cap = time.Second },
		"factor":    func(c *outbox.Config) { c.Backoff.Factor = 0.5 },
		"attempts":  func(c *outbox.Config) { c.MaxAttempts.DirCleanup = -1 },
	} {
		config := newHarness(t).config()
		edit(&config)
		if _, err := outbox.New(config); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
