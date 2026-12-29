package outbox_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

func TestArrFailIsDeliveredOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.rejected("g1")
	e := h.executor()
	h.drain(e)
	h.drain(e)
	got := h.arr.failures()
	if len(got) != 1 || got[0].DownloadID != "hash-g1" || got[0].Verdict.Kind() != outcome.VerdictProviderRejected {
		t.Fatalf("failed = %+v", got)
	}
	h.expectState(grab.IntentArrFail, store.IntentDone)
}

type historyServer struct {
	posts  atomic.Int32
	failed atomic.Bool
}

func (s *historyServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.posts.Add(1)
		s.failed.Store(true)
		return
	}
	records := `{"id":4,"downloadId":"hash-g1","eventType":"grabbed"}`
	if s.failed.Load() {
		records += `,{"id":5,"downloadId":"hash-g1","eventType":"downloadFailed"}`
	}
	_, _ = io.WriteString(w, `{"totalRecords":1,"records":[`+records+`]}`)
}

func TestCrashMidDeliveryReplaysExactlyOnce(t *testing.T) {
	t.Parallel()
	for name, arrAlreadyTold := range map[string]bool{"before the arr was told": false, "after it": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.rejected("g1")
			remote := &historyServer{}
			remote.failed.Store(arrAlreadyTold)
			server := httptest.NewServer(remote)
			t.Cleanup(server.Close)
			if _, err := h.store.LeaseDueIntents(t.Context(), h.clock.Now(), 10); err != nil {
				t.Fatal(err)
			}
			h.reopen()
			e := h.executor(func(c *outbox.Config) {
				c.Arrs = map[string]outbox.ArrClient{sonarr: arrClient(t, server.URL, &http.Client{})}
			})
			h.drain(e)
			if got := h.only(grab.IntentArrFail); got.State != store.IntentRunning {
				t.Fatalf("a running intent was drained without recovery: %+v", got)
			}
			if err := e.Recover(t.Context()); err != nil {
				t.Fatal(err)
			}
			h.drain(e)
			h.drain(e)
			want := int32(1)
			if arrAlreadyTold {
				want = 0
			}
			if got := remote.posts.Load(); got != want {
				t.Errorf("posts = %d, want %d", got, want)
			}
			h.expectState(grab.IntentArrFail, store.IntentDone)
		})
	}
}

func TestAFailureTheGrabMovedOnFromIsCancelled(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.rejected("g1")
	h.clock.Advance(time.Second)
	second := h.rejected("g2")
	h.arr.onFail = func(context.Context, arr.FailGrabRequest) {
		h.clock.Advance(time.Second)
		h.step(second, grab.RetryRequested{At: h.clock.Now()})
	}
	h.drain(h.executor())
	if got := h.arr.failures(); len(got) != 1 || got[0].DownloadID != "hash-g1" {
		t.Fatalf("failed = %+v, want only g1", got)
	}
	states := map[string]store.IntentState{}
	for _, intent := range h.intents(grab.IntentArrFail) {
		states[intent.Intent.GrabID] = intent.State
	}
	if states["g1"] != store.IntentDone || states["g2"] != store.IntentCancelled {
		t.Errorf("states = %v", states)
	}
}

func TestArrFailNeverBlocklistsWhatItMayNot(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		verdict bool
		edit    func(*testing.T, *outbox.Config)
	}{
		"no verdict": {false, func(*testing.T, *outbox.Config) {}},
		"auto fail off": {true, func(t *testing.T, c *outbox.Config) {
			t.Helper()
			c.Profiles = registry(t, false)
		}},
		"no profile": {true, func(_ *testing.T, c *outbox.Config) { c.Profiles = profile.Registry{} }},
		"no client":  {true, func(_ *testing.T, c *outbox.Config) { c.Arrs = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			var verdict outcome.ReleaseVerdict
			if test.verdict {
				verdict = outcome.ArticlesMissing(answertest.Missing(t))
			}
			h.step(h.admit("n1", grab.ProtocolNZB),
				grab.UsenetFailed{Verdict: verdict, Reason: "broken", At: h.clock.Now()})
			h.drain(h.executor(func(c *outbox.Config) { test.edit(t, c) }))
			if got := h.arr.failures(); len(got) != 0 {
				t.Errorf("failed = %+v", got)
			}
			h.expectState(grab.IntentArrFail, store.IntentCancelled)
		})
	}
}

func TestArrResultsDecideTheIntent(t *testing.T) {
	t.Parallel()
	for kind, want := range map[arr.DeliveryKind]store.IntentState{
		arr.Delivered:       store.IntentDone,
		arr.AlreadyHandled:  store.IntentDone,
		arr.Retryable:       store.IntentPending,
		arr.AuthError:       store.IntentPending,
		arr.DeliveryInvalid: store.IntentPending,
		arr.Permanent:       store.IntentDead,
		arr.Withdrawn:       store.IntentCancelled,
	} {
		t.Run(kind.String(), func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.rejected("g1")
			h.arr.result = kind
			h.drain(h.executor())
			got := h.expectState(grab.IntentArrFail, want)
			if want == store.IntentPending && got.NextAttemptAt != h.clock.Now().Add(5*time.Second) {
				t.Errorf("next attempt %v", got.NextAttemptAt)
			}
		})
	}
}

func TestAnArrThatStaysDownIsDeadLetteredAfterMaxAttempts(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.rejected("g1")
	h.arr.result = arr.Retryable
	e := h.executor(func(c *outbox.Config) { c.MaxAttempts.ArrFail = 3 })
	for range 5 {
		h.drain(e)
		h.clock.Advance(time.Hour)
	}
	if got := len(h.arr.failures()); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
	h.expectState(grab.IntentArrFail, store.IntentDead)
}

func TestBackoffDoublesUpToTheCap(t *testing.T) {
	t.Parallel()
	backoff := outbox.Backoff{Base: 5 * time.Second, Cap: 15 * time.Minute, Factor: 2}
	for attempts, want := range map[int]time.Duration{
		0: 5 * time.Second, 1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second, 8: 640 * time.Second,
		9: 15 * time.Minute, 1 << 30: 15 * time.Minute,
	} {
		if got := backoff.Delay(attempts); got != want {
			t.Errorf("Delay(%d) = %v, want %v", attempts, got, want)
		}
	}
}
