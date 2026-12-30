package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/pkg/library/link"
)

const (
	// fuseReadTimeout mirrors hanwen.ReadTimeout, the deadline of one FUSE
	// read, which this package cannot import.
	fuseReadTimeout = 120 * time.Second
	// fuseHeadroom is what a spent debrid recovery must leave of the FUSE
	// deadline for the vfs layer to fail the read with the real cause.
	fuseHeadroom = 20 * time.Second

	firstEdgeURL = "http://edge/locator-1?v=1"
	rigItem      = "hash1"
)

// edgeFault is how an edge misbehaves on one request.
type edgeFault int

const (
	edgeHealthy     edgeFault = iota
	edgeBlackhole             // accepts the request and never answers
	edgeStall                 // answers 206, then sends no bytes
	edgeUnavailable           // answers 503
)

// edge is a CDN serving data by Range; fault picks how the hit-th request
// for a URL misbehaves. Blocking faults wait on the request context, which
// keeps them durably blocked inside a synctest bubble.
type edge struct {
	data  []byte
	fault func(url string, hit int) edgeFault

	mu   sync.Mutex
	hits map[string]int
}

func newEdge(data []byte, fault func(url string, hit int) edgeFault) *edge {
	return &edge{data: data, fault: fault, hits: map[string]int{}}
}

func (e *edge) RoundTrip(req *http.Request) (*http.Response, error) {
	url := req.URL.String()
	e.mu.Lock()
	e.hits[url]++
	hit := e.hits[url]
	e.mu.Unlock()
	switch e.fault(url, hit) {
	case edgeBlackhole:
		<-req.Context().Done()
		return nil, req.Context().Err()
	case edgeStall:
		return e.respond(req, http.StatusPartialContent, &stalledBody{done: req.Context().Done()}), nil
	case edgeUnavailable:
		return e.respond(req, http.StatusServiceUnavailable, io.NopCloser(strings.NewReader("busy"))), nil
	case edgeHealthy:
	}
	start := int64(0)
	if value, found := strings.CutPrefix(req.Header.Get("Range"), "bytes="); found {
		start, _ = strconv.ParseInt(strings.TrimSuffix(value, "-"), 10, 64)
	}
	return e.respond(req, http.StatusPartialContent, io.NopCloser(bytes.NewReader(e.data[start:]))), nil
}

func (e *edge) respond(req *http.Request, status int, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: body, Request: req}
}

func (e *edge) hitsOn(url string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hits[url]
}

func (e *edge) total() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	total := 0
	for _, hits := range e.hits {
		total += hits
	}
	return total
}

// stalledBody is a response body that never delivers a byte.
type stalledBody struct{ done <-chan struct{} }

func (b *stalledBody) Read([]byte) (int, error) {
	<-b.done
	return 0, context.Canceled
}

func (b *stalledBody) Close() error { return nil }

func everyEdge(fault edgeFault) func(string, int) edgeFault {
	return func(string, int) edgeFault { return fault }
}

// rotating hands out a fresh edge URL on every ask, then confirms the torrent
// gone once absentAfter links were handed out (never when zero).
func rotating(absentAfter int32) func(outcome.PlacementContext, string) (string, outcome.Observation) {
	var served atomic.Int32
	return func(placement outcome.PlacementContext, locator string) (string, outcome.Observation) {
		n := served.Add(1)
		if absentAfter > 0 && n > absentAfter {
			return "", outcome.ConfirmedAbsent(placement, "gone")
		}
		return fmt.Sprintf("http://edge/%s?v=%d", locator, n), outcome.Ready(placement)
	}
}

// fakeClock is a settable clock for the broken-report limiter.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// streamRig is a library streaming one torrent item from a scripted edge.
type streamRig struct {
	lib      *Library
	edge     *edge
	resolver *fakeResolver

	mu     sync.Mutex
	broken []string
}

func newStreamRig(
	t *testing.T, fault func(string, int) edgeFault, absentAfter int32, now func() time.Time,
) *streamRig {
	t.Helper()
	item := torrentItem(rigItem, "Movie", "rd", "1")
	rig := &streamRig{
		edge:     newEdge(testPattern(int(item.Files[0].SizeBytes)), fault),
		resolver: &fakeResolver{name: "rd", answer: rotating(absentAfter), poll: listed(item.Placements[0].FilesJSON)},
	}
	rig.lib = openLibrary(t, Config{
		Source: newShelf(item), Links: linksOf(nil, rig.resolver), StreamClient: &http.Client{Transport: rig.edge},
		OnBroken: rig.report, Now: now,
	})
	return rig
}

func (r *streamRig) report(itemID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.broken = append(r.broken, itemID)
}

func (r *streamRig) reports() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.broken)
}

func (r *streamRig) open(t *testing.T) StreamReader {
	t.Helper()
	entry, found := r.lib.Entry(rigItem)
	if !found {
		t.Fatal("the rig item is not in the library")
	}
	stream, err := r.lib.OpenStreamUntracked(t.Context(), entry, testFile, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	return stream
}

// readFailing reads from n fresh streams at once and returns their errors.
func (r *streamRig) readFailing(t *testing.T, n int) []error {
	t.Helper()
	streams := make([]StreamReader, n)
	for i := range streams {
		streams[i] = r.open(t)
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, stream := range streams {
		wg.Go(func() { _, errs[i] = stream.Read(make([]byte, len(r.edge.data))) })
	}
	wg.Wait()
	for i, err := range errs {
		if !RecoverySpent(err) {
			t.Fatalf("read %d = %v, want a spent recovery", i, err)
		}
	}
	return errs
}

func TestTheDebridRecoveryBudgetFitsTheFUSEReadDeadline(t *testing.T) {
	t.Parallel()
	budget := debridBudget()
	if budget.openTimeout != debridAttemptTimeout || budget.stallTimeout != debridAttemptTimeout ||
		budget.maxResumes != debridMaxResumes {
		t.Fatalf("debridBudget() = %+v, want open/stall=%s maxResumes=%d",
			budget, debridAttemptTimeout, debridMaxResumes)
	}
	attempts := (debridMaxResumes + 1) * debridAttemptTimeout
	steps := debridMaxResumes * max(sessionBackoff(debridMaxResumes-1)+sessionRefreshTimeout, sessionMaxThrottleWait)
	if debridRecoveryWorstCase != attempts+steps {
		t.Fatalf("worst case %s does not add up: %s of attempts, %s of recovery",
			debridRecoveryWorstCase, attempts, steps)
	}
	if debridRecoveryWorstCase+fuseHeadroom > fuseReadTimeout {
		t.Fatalf("a spent recovery takes %s, leaving less than %s of the %s FUSE deadline",
			debridRecoveryWorstCase, fuseHeadroom, fuseReadTimeout)
	}
}

// (a) A blackholed or stalled edge is retried once, then the link is rotated,
// and the read completes well inside the FUSE deadline.
func TestADeadEdgeIsRotatedAfterOneRetry(t *testing.T) {
	t.Parallel()
	for name, fault := range map[string]edgeFault{"blackholed": edgeBlackhole, "stalled": edgeStall} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) { readPastADeadEdge(t, fault) })
		})
	}
}

func readPastADeadEdge(t *testing.T, fault edgeFault) {
	t.Helper()
	rig := newStreamRig(t, func(url string, _ int) edgeFault {
		if url == firstEdgeURL {
			return fault
		}
		return edgeHealthy
	}, 0, nil)
	stream := rig.open(t)

	begin := time.Now()
	got, err := io.ReadAll(stream)
	elapsed := time.Since(begin)

	if err != nil || !bytes.Equal(got, rig.edge.data) {
		t.Fatalf("read %q, %v; want the file", got, err)
	}
	if hits := rig.edge.hitsOn(firstEdgeURL); hits != 2 {
		t.Errorf("the dead edge was asked %d times, want 2: the attempt and one retry", hits)
	}
	if asks := rig.resolver.requests(); len(asks) != 2 {
		t.Errorf("the provider was asked %d times for a link, want 2: the first and one rotation", len(asks))
	}
	if want := 2*debridAttemptTimeout + sessionBackoff(1); elapsed != want {
		t.Errorf("recovered after %s, want %s", elapsed, want)
	}
	if elapsed+fuseHeadroom > fuseReadTimeout {
		t.Errorf("recovered after %s, too close to the %s FUSE deadline", elapsed, fuseReadTimeout)
	}
	if broken := rig.reports(); len(broken) != 0 {
		t.Errorf("a stream that recovered reported %v broken", broken)
	}
}

// A single 503 is ridden out on the same link: no rotation, no report.
func TestABriefEdgeHiccupIsRetriedOnTheSameLink(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rig := newStreamRig(t, func(_ string, hit int) edgeFault {
			if hit == 1 {
				return edgeUnavailable
			}
			return edgeHealthy
		}, 0, nil)
		got, err := io.ReadAll(rig.open(t))
		if err != nil || !bytes.Equal(got, rig.edge.data) {
			t.Fatalf("read %q, %v; want the file", got, err)
		}
		if hits, asks := rig.edge.hitsOn(firstEdgeURL), len(rig.resolver.requests()); hits != 2 || asks != 1 {
			t.Errorf("edge asked %d times, provider %d times; want 2 and 1", hits, asks)
		}
		if broken := rig.reports(); len(broken) != 0 {
			t.Errorf("a hiccup reported %v broken", broken)
		}
	})
}

// (b) One Read makes a fixed number of attempts however long the edge stays
// dead, and spends at most debridRecoveryWorstCase doing it.
func TestOneReadMakesABoundedNumberOfAttempts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rig := newStreamRig(t, everyEdge(edgeBlackhole), 0, nil)
		stream := rig.open(t)

		begin := time.Now()
		_, err := stream.Read(make([]byte, len(rig.edge.data)))
		elapsed := time.Since(begin)

		spent, ok := errors.AsType[*RecoveryError](err)
		if !ok {
			t.Fatalf("read = %v, want a spent recovery", err)
		}
		if spent.Attempts != debridMaxResumes+1 || !spent.Refreshed || !errors.Is(err, errOpenTimedOut) {
			t.Errorf("gave up after %d attempts (rotated %v) on %v", spent.Attempts, spent.Refreshed, spent.Err)
		}
		if hits := rig.edge.total(); hits != debridMaxResumes+1 {
			t.Errorf("the edge saw %d requests, want %d", hits, debridMaxResumes+1)
		}
		if asks := rig.resolver.requests(); len(asks) != 2 {
			t.Errorf("the provider was asked %d times, want 2", len(asks))
		}
		if want := (debridMaxResumes+1)*debridAttemptTimeout + sessionBackoff(1); elapsed != want {
			t.Errorf("gave up after %s, want %s", elapsed, want)
		}
		if elapsed > debridRecoveryWorstCase {
			t.Errorf("gave up after %s, past the %s budget", elapsed, debridRecoveryWorstCase)
		}
	})
}

// (d) A dead item is reported once however many reads fail on it at once or
// in a row, and again only after the rest.
func TestRecoveryExhaustedAfterRotationReportsTheItemOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
		rig := newStreamRig(t, everyEdge(edgeBlackhole), 0, clock.Now)

		rig.readFailing(t, 4)
		if broken := rig.reports(); !slices.Equal(broken, []string{rigItem}) {
			t.Fatalf("four failing reads reported %v, want one report", broken)
		}
		rig.readFailing(t, 1)
		if broken := rig.reports(); len(broken) != 1 {
			t.Fatalf("a repeated failure within the rest reported %v", broken)
		}
		clock.advance(brokenReportRest)
		rig.readFailing(t, 1)
		if broken := rig.reports(); !slices.Equal(broken, []string{rigItem, rigItem}) {
			t.Fatalf("a failure after the rest reported %v, want a second report", broken)
		}
	})
}

// (d) A provider that refuses a fresh link for good ends the read at once
// and reports the item, once across concurrent reads.
func TestAFinalRefusalOfAFreshLinkReportsTheItemOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rig := newStreamRig(t, everyEdge(edgeBlackhole), 1, nil)
		begin := time.Now()
		errs := rig.readFailing(t, 3)
		elapsed := time.Since(begin)
		for _, err := range errs {
			spent, _ := errors.AsType[*RecoveryError](err)
			if refused := link.GetLinkError(err); refused == nil || !refused.IsPermanent() || spent.Attempts != 2 {
				t.Errorf("read = %v, want a permanent refusal after 2 attempts", err)
			}
		}
		if want := 2*debridAttemptTimeout + sessionBackoff(1); elapsed != want {
			t.Errorf("gave up after %s, want %s", elapsed, want)
		}
		if broken := rig.reports(); !slices.Equal(broken, []string{rigItem}) {
			t.Fatalf("reported %v, want one report", broken)
		}
	})
}

// (c) While a stream recovers, it names the failure it is recovering from.
func TestAStreamNamesTheFailureItIsRecoveringFrom(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cause := errors.New("dial tcp 203.0.113.7:443: i/o timeout")
		retrying := make(chan struct{})
		var opens atomic.Int32
		tr := &scriptedTransport{
			openFn: func(ctx context.Context, _ int64) (io.ReadCloser, error) {
				if opens.Add(1) == 1 {
					return nil, cause
				}
				close(retrying)
				<-ctx.Done()
				return nil, ctx.Err()
			},
			recoverFn: func(context.Context, error, int) error { return nil },
		}
		s := newSession(t.Context(), tr, 10, 0)
		if failure := s.LastFailure(); failure != nil {
			t.Fatalf("a fresh stream reports %v", failure)
		}
		done := make(chan error, 1)
		var reader sync.WaitGroup
		defer reader.Wait()
		reader.Go(func() {
			_, err := s.Read(make([]byte, 10))
			done <- err
		})
		<-retrying
		if failure := s.LastFailure(); !errors.Is(failure, cause) {
			t.Errorf("while retrying the stream reports %v, want %v", failure, cause)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("read after Close = %v, want the cancellation", err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// prefixThenStallBody delivers prefix on its first Read and stalls forever on
// every Read after that until done closes.
type prefixThenStallBody struct {
	prefix []byte
	done   <-chan struct{}
	closed atomic.Bool
}

func (b *prefixThenStallBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	<-b.done
	return 0, context.Canceled
}

func (b *prefixThenStallBody) Close() error {
	b.closed.Store(true)
	return nil
}

func parseRangeStart(req *http.Request) int64 {
	if value, found := strings.CutPrefix(req.Header.Get("Range"), "bytes="); found {
		start, _ := strconv.ParseInt(strings.TrimSuffix(value, "-"), 10, 64)
		return start
	}
	return 0
}

func partialResponse(req *http.Request, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: http.StatusPartialContent, Header: http.Header{}, Body: body, Request: req,
	}
}

// Fix #1: open + first-byte read share one 20s attempt deadline so 3 attempts
// with 19s opens + stalled bodies + 14s refresh finish well under the 120s FUSE
// deadline (~74.5s, <= 91s worst case, not 131.5s).
func TestSlowOpenAndStalledBodyShareOneAttemptBudget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			slowOpen    = 19 * time.Second
			slowRefresh = 14 * time.Second
		)
		var hits, version atomic.Int32
		version.Store(1)
		tr := &httpTransport{
			client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hits.Add(1)
				if err := sleepCtx(req.Context(), slowOpen); err != nil {
					return nil, err
				}
				return partialResponse(req, &stalledBody{done: req.Context().Done()}), nil
			})},
			getLink: func(context.Context) (Link, error) {
				return Link{URL: fmt.Sprintf("http://edge/file?v=%d", version.Load())}, nil
			},
			refresh: func(ctx context.Context, _ Link, _ *link.Error) error {
				if err := sleepCtx(ctx, slowRefresh); err != nil {
					return err
				}
				version.Add(1)
				return nil
			},
			size:   1 << 20,
			window: sessionWindowMin,
		}
		s := newSession(t.Context(), tr, 1<<20, 0)
		t.Cleanup(func() { _ = s.Close() })

		begin := time.Now()
		_, err := s.Read(make([]byte, 16))
		elapsed := time.Since(begin)

		spent, ok := errors.AsType[*RecoveryError](err)
		if !ok {
			t.Fatalf("read = %v, want *RecoveryError", err)
		}
		if spent.Attempts != debridMaxResumes+1 || !spent.Refreshed || !errors.Is(err, errStreamStalled) {
			t.Errorf("spent = %+v (err=%v), want 3 attempts, refreshed, stalled", spent, err)
		}
		if got := hits.Load(); got != debridMaxResumes+1 {
			t.Errorf("edge hits = %d, want %d", got, debridMaxResumes+1)
		}
		want := (debridMaxResumes+1)*debridAttemptTimeout + sessionBackoff(1) + slowRefresh
		if elapsed != want {
			t.Errorf("elapsed = %s, want %s (must not spend separate open+stall timers)", elapsed, want)
		}
		if elapsed > debridRecoveryWorstCase || elapsed+fuseHeadroom > fuseReadTimeout {
			t.Errorf("elapsed = %s exceeds budget %s / FUSE deadline %s",
				elapsed, debridRecoveryWorstCase, fuseReadTimeout)
		}
	})
}

// Fix #1 companion invariant: subsequent reads on an already-healthy open body
// still receive the full stallTimeout (20s), not a reduced open remainder.
func TestHealthyOpenBodyKeepsFullStallTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const slowOpen = 19 * time.Second
		data := testPattern(64)
		var hits atomic.Int32
		tr := &httpTransport{
			client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if hits.Add(1) == 1 {
					if err := sleepCtx(req.Context(), slowOpen); err != nil {
						return nil, err
					}
					body := &prefixThenStallBody{prefix: data[:16], done: req.Context().Done()}
					return partialResponse(req, body), nil
				}
				return partialResponse(req, io.NopCloser(bytes.NewReader(data[16:]))), nil
			})},
			getLink: func(context.Context) (Link, error) { return Link{URL: "http://edge/file"}, nil },
			refresh: func(context.Context, Link, *link.Error) error { return nil },
			size:    int64(len(data)),
			window:  sessionWindowMin,
		}
		s := newSession(t.Context(), tr, int64(len(data)), 0)
		t.Cleanup(func() { _ = s.Close() })

		first := make([]byte, 16)
		if n, err := s.Read(first); err != nil || n != 16 || !bytes.Equal(first, data[:16]) {
			t.Fatalf("first read = %d, %v", n, err)
		}

		begin := time.Now()
		second := make([]byte, 16)
		n, err := s.Read(second)
		elapsed := time.Since(begin)
		if err != nil || n != 16 || !bytes.Equal(second, data[16:32]) {
			t.Fatalf("second read = %d, %v", n, err)
		}
		if elapsed != debridAttemptTimeout {
			t.Errorf("second read stalled after %s, want full %s stall timeout", elapsed, debridAttemptTimeout)
		}
	})
}

// Fix #5: a small forward Seek (<=256 KiB) on a stalled body must unblock at
// sessionSeekDiscardTimeout, close the stalled body, and let the next Read
// reopen cleanly at the target offset.
func TestForwardSeekDiscardUnblocksPromptlyWhenBodyStalls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		data := testPattern(64 << 10)
		var firstBody *prefixThenStallBody
		var hits atomic.Int32
		var rangesSeen []string
		var mu sync.Mutex
		tr := &httpTransport{
			client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				rangesSeen = append(rangesSeen, req.Header.Get("Range"))
				mu.Unlock()
				if hits.Add(1) == 1 {
					firstBody = &prefixThenStallBody{prefix: data[:16], done: req.Context().Done()}
					return partialResponse(req, firstBody), nil
				}
				return partialResponse(req, io.NopCloser(bytes.NewReader(data[parseRangeStart(req):]))), nil
			})},
			getLink: func(context.Context) (Link, error) { return Link{URL: "http://edge/file"}, nil },
			refresh: func(context.Context, Link, *link.Error) error { return nil },
			size:    int64(len(data)),
			window:  sessionWindowMin,
		}
		s := newSession(t.Context(), tr, int64(len(data)), 0)
		t.Cleanup(func() { _ = s.Close() })

		buf := make([]byte, 16)
		if _, err := io.ReadFull(s, buf); err != nil {
			t.Fatal(err)
		}

		const skip = int64(1024)
		const target = int64(16) + skip
		begin := time.Now()
		pos, err := s.Seek(skip, io.SeekCurrent)
		elapsed := time.Since(begin)
		if err != nil || pos != target || elapsed != sessionSeekDiscardTimeout {
			t.Fatalf("Seek = %d, %v in %s; want %d, nil in %s",
				pos, err, elapsed, target, sessionSeekDiscardTimeout)
		}
		if !firstBody.closed.Load() {
			t.Error("stalled body was not closed when forward-seek discard timed out")
		}
		if _, readErr := io.ReadFull(s, buf); readErr != nil {
			t.Fatalf("Read after stalled Seek = %v", readErr)
		}
		if !bytes.Equal(buf, data[target:target+16]) {
			t.Fatal("Read after stalled Seek returned wrong bytes")
		}
		mu.Lock()
		defer mu.Unlock()
		if hits.Load() != 2 || len(rangesSeen) != 2 || rangesSeen[1] != fmt.Sprintf("bytes=%d-", target) {
			t.Errorf("hits=%d ranges=%v, want 2 requests with second at bytes=%d-", hits.Load(), rangesSeen, target)
		}
	})
}

// Fix #6: non-2xx responses are classified strictly from status and headers
// without draining the error body, so a 429 Retry-After: 60 whose body stalls
// fails immediately with the throttle refusal instead of hitting the 20s open
// watchdog.
func TestThrottledErrorResponseIsClassifiedWithoutDrainingStalledBody(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		tr := &httpTransport{
			client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hits.Add(1)
				header := http.Header{}
				header.Set("Retry-After", "60")
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     header,
					Body:       &stalledBody{done: req.Context().Done()},
					Request:    req,
				}, nil
			})},
			getLink: func(context.Context) (Link, error) { return Link{URL: "http://edge/file"}, nil },
			refresh: func(context.Context, Link, *link.Error) error { return nil },
			size:    1024,
			window:  sessionWindowMin,
		}
		s := newSession(t.Context(), tr, 1024, 0)
		t.Cleanup(func() { _ = s.Close() })

		begin := time.Now()
		_, err := s.Read(make([]byte, 16))
		elapsed := time.Since(begin)

		spent, ok := errors.AsType[*RecoveryError](err)
		if !ok {
			t.Fatalf("read = %v, want *RecoveryError", err)
		}
		if spent.Attempts != 1 || spent.Refreshed {
			t.Errorf("spent = %+v, want 1 attempt and no refresh", spent)
		}
		lerr := link.GetLinkError(err)
		if lerr == nil || !lerr.ShouldBackoff() || lerr.RetryAfter != 60*time.Second {
			t.Errorf("link error = %+v, want throttle error with RetryAfter=60s", lerr)
		}
		if elapsed != 0 {
			t.Errorf("elapsed = %s, want 0s (must not block on stalled error body)", elapsed)
		}
		if got := hits.Load(); got != 1 {
			t.Errorf("edge hits = %d, want 1 (must not retry)", got)
		}
	})
}
