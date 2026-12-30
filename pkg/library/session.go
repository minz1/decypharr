package library

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/pkg/library/link"
)

const (
	// sessionIdleTimeout closes the underlying transport (not the session)
	// after this long without a Read; the next Read reopens at the current
	// offset via the resume path. Keeps long-lived sessions from pinning
	// debrid concurrent-connection slots.
	sessionIdleTimeout = 30 * time.Second
	// sessionSeekDiscardMax is the largest forward seek served by discarding
	// bytes from the open body instead of reconnecting.
	sessionSeekDiscardMax = 256 << 10
	// sessionSeekDiscardTimeout bounds a forward-seek discard so a stalled edge
	// cannot hold Seek past a brief wait before dropping the body to reconnect.
	sessionSeekDiscardTimeout = 2 * time.Second

	// The debrid (HTTP/CDN) recovery budget of one Read/Prime call. It has to
	// fit inside the FUSE read deadline (hanwen.ReadTimeout, 120s) with room
	// left for the vfs layer to hand the real failure back to the reader:
	//
	//   - each attempt is bounded by debridAttemptTimeout, both the open (link
	//     resolve, connect, TLS, response headers) and a read with no bytes
	//     flowing;
	//   - a call makes at most debridMaxResumes+1 attempts: the original, one
	//     retry of the same URL, then one on a rotated link;
	//   - each recovery step between attempts is bounded by
	//     sessionResumeBaseDelay+sessionRefreshTimeout (backoff, then link
	//     rotation) or sessionMaxThrottleWait, whichever is longer.
	//
	// Worst case: 3*20s + 2*15.5s = 91s, see debridRecoveryWorstCase. Any
	// successful byte resets the budget.
	debridAttemptTimeout = 20 * time.Second
	debridMaxResumes     = 2
	// sessionRefreshTimeout bounds one link rotation: reject the bad link and
	// ask the provider for a fresh one.
	sessionRefreshTimeout = 15 * time.Second
	// sessionMaxThrottleWait caps how long a Retry-After is honored; a longer
	// one fails the call instead of sleeping past the FUSE read deadline.
	sessionMaxThrottleWait = 15 * time.Second
	// debridRecoveryWorstCase is the longest one debrid Read/Prime call can
	// spend failing before it returns a [RecoveryError].
	debridRecoveryWorstCase = (debridMaxResumes+1)*debridAttemptTimeout +
		debridMaxResumes*max(sessionResumeBaseDelay+sessionRefreshTimeout, sessionMaxThrottleWait)

	// Usenet keeps its own budget: per-segment backbone failover lives inside
	// the usenet client, and an open demand-reads a segment that may queue
	// behind other reads for a connection, so neither the open nor a slow read
	// is cut short as aggressively as a CDN edge.
	usenetStallTimeout = 90 * time.Second
	usenetMaxResumes   = 4

	sessionWindowMin       = 8 << 20
	sessionWindowMax       = 64 << 20
	sessionWindowGrowth    = 2
	sessionResumeBaseDelay = 500 * time.Millisecond
	// sessionBackoffMaxShift caps the doubling of sessionResumeBaseDelay.
	sessionBackoffMaxShift = 3
)

// StreamReader is a resilient, seekable byte stream over one remote file.
// All recovery (link refresh, backoff, reconnect-at-offset) happens inside
// Read; consumers see either bytes or a typed error once recovery is
// exhausted. Transient failures do not poison the session; confirmed
// permanent content failures remain terminal.
type StreamReader interface {
	io.ReadCloser
	io.Seeker
	// Size returns the total file size in bytes.
	Size() int64
	// Prime opens the transport eagerly so open failures surface before any
	// bytes are consumed (e.g. before writing HTTP response headers).
	Prime() error
}

// CacheRangeAcknowledger is an optional capability implemented by protocol
// sessions whose source maintains a disposable delivery cache. DFS calls it
// only after its own cache has accepted an independent copy of the range.
type CacheRangeAcknowledger interface {
	AcknowledgeCachedRange(off, length int64)
}

type cachedRangeReleaser interface {
	ReleaseCachedRange(off, length int64)
}

// FailureReporter is an optional capability of a [StreamReader]: it names the
// transport failure the stream is currently recovering from, or nil once
// bytes flow again. A caller that stops waiting on the stream (its own
// deadline fired) reports it instead of a bare deadline error.
type FailureReporter interface {
	LastFailure() error
}

// RecoveryError is returned by a stream Read or Prime that spent its whole
// recovery budget: the session already retried, rotated the link where it
// could, and gave up. Err is the failure that ended it. Callers must not
// retry it in a loop of their own; that multiplies the attempts past the FUSE
// read deadline. The next Read on the same stream starts a fresh budget.
type RecoveryError struct {
	Err       error
	Attempts  int
	Refreshed bool
}

func (e *RecoveryError) Error() string {
	rotated := ""
	if e.Refreshed {
		rotated = ", link rotated"
	}
	return fmt.Sprintf("stream recovery gave up after %d attempt(s)%s: %v", e.Attempts, rotated, e.Err)
}

func (e *RecoveryError) Unwrap() error { return e.Err }

// RecoverySpent reports whether err comes from a stream that already spent
// its recovery budget, see [RecoveryError].
func RecoverySpent(err error) bool {
	_, spent := errors.AsType[*RecoveryError](err)
	return spent
}

var (
	errStreamStalled = errors.New("stream stalled")
	errOpenTimedOut  = errors.New("stream open timed out")
)

// sessionBudget bounds the recovery of one Read/Prime call.
type sessionBudget struct {
	// openTimeout bounds one open; zero leaves it to the session context.
	openTimeout  time.Duration
	stallTimeout time.Duration
	maxResumes   int
}

func debridBudget() sessionBudget {
	return sessionBudget{
		openTimeout: debridAttemptTimeout, stallTimeout: debridAttemptTimeout, maxResumes: debridMaxResumes,
	}
}

// recovery is the recovery progress of one Read/Prime call.
type recovery struct {
	// attempt counts the recoveries made so far in this call.
	attempt int
	// refreshed records that the transport rotated the link in this call.
	refreshed bool
}

// transport supplies protocol-specific connect and recovery for a session.
type transport interface {
	// open returns a body positioned at pos reading toward EOF.
	open(ctx context.Context, pos int64) (io.ReadCloser, error)
	// recover reacts to a failed open/read: refresh the link, back off, etc.
	// A nil return means the session may retry; an error is terminal for the
	// current Read/Prime call. A transport that rotates the link sets
	// rec.refreshed.
	recover(ctx context.Context, err error, rec *recovery) error
}

// budgeted is implemented by transports whose recovery budget differs from
// the debrid one.
type budgeted interface {
	budget() sessionBudget
}

// exhaustionReporter is implemented by transports that escalate when a
// Read/Prime call gives up after recovery.
type exhaustionReporter interface {
	exhausted(err error, rec recovery)
}

type session struct {
	ctx    context.Context
	cancel context.CancelFunc
	t      transport
	size   int64

	idleTimeout  time.Duration
	openTimeout  time.Duration
	stallTimeout time.Duration
	maxResumes   int

	mu         sync.Mutex
	pos        int64
	body       io.ReadCloser
	bodyCtx    context.Context
	bodyCancel context.CancelCauseFunc
	closed     bool
	// cacheReleaser follows the most recently opened body. It deliberately
	// survives a body EOF until the caller has published bytes returned by
	// that final Read into its downstream cache.
	cacheReleaser cachedRangeReleaser

	// idle is a persistent timer, created on first arm and Reset thereafter.
	// idleGen/idleArmGen invalidate stale firings: Read bumps idleGen on
	// entry, arming records it, and a firing whose armed gen is stale is a
	// no-op.
	idle       *time.Timer
	idleGen    uint64
	idleArmGen uint64

	// stall is the per-read watchdog, also persistent. Its callback must not
	// take s.mu (it fires while Read holds the lock across body.Read); it
	// invokes stallCancel, which holds the current body's cancel or a no-op,
	// with errStreamStalled as the cause. A firing that slips past Stop
	// cancels a body whose read already returned; the next Read takes the
	// resume path.
	stall       *time.Timer
	stallCancel atomic.Value // context.CancelCauseFunc, never nil once stored

	// failure is the last failed attempt, cleared when bytes flow again. It
	// is read without s.mu, which Read holds across blocking body reads.
	failure atomic.Pointer[error]

	resumes atomic.Int64
	onRead  func(resumes int64)
	onClose func()
	// releaseOnce runs onClose once, whichever of Close and the end of the session's context comes first.
	releaseOnce sync.Once
}

func noopCancel(error) {}

func newSession(ctx context.Context, t transport, size, offset int64) *session {
	sctx, cancel := context.WithCancel(ctx)
	budget := debridBudget()
	if custom, ok := t.(budgeted); ok {
		budget = custom.budget()
	}
	return &session{
		ctx:          sctx,
		cancel:       cancel,
		t:            t,
		size:         size,
		pos:          offset,
		idleTimeout:  sessionIdleTimeout,
		openTimeout:  budget.openTimeout,
		stallTimeout: budget.stallTimeout,
		maxResumes:   budget.maxResumes,
	}
}

// LastFailure implements [FailureReporter].
func (s *session) LastFailure() error {
	if failed := s.failure.Load(); failed != nil {
		return *failed
	}
	return nil
}

func (s *session) Size() int64 { return s.size }

// AcknowledgeCachedRange forwards downstream ownership only for transports
// that expose the capability. HTTP/debrid sessions are a no-op.
func (s *session) AcknowledgeCachedRange(off, length int64) {
	if length <= 0 || off < 0 {
		return
	}
	s.mu.Lock()
	releaser := s.cacheReleaser
	s.mu.Unlock()
	if releaser != nil {
		releaser.ReleaseCachedRange(off, length)
	}
}

func (s *session) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if s.pos >= s.size {
		return 0, io.EOF
	}
	s.idleGen++ // invalidate any pending idle firing
	if s.idle != nil {
		s.idle.Stop()
	}

	var rec recovery
	for {
		if err := s.ctx.Err(); err != nil {
			return 0, err
		}
		readLimit, err := s.prepareReadLocked()
		if err == nil {
			n, done, readErr := s.readAttemptLocked(p, readLimit)
			if done {
				return n, readErr
			}
			err = readErr
		}
		if rerr := s.recoverStep(err, &rec); rerr != nil {
			return 0, rerr
		}
	}
}

// prepareReadLocked ensures s.body is open and returns the stall limit for the
// upcoming read. A body that is already open gets the full stallTimeout; an
// attempt that opens a fresh body shares openTimeout across connectLocked and
// its first read so one attempt never exceeds its budget.
func (s *session) prepareReadLocked() (time.Duration, error) {
	if s.body != nil {
		return s.stallTimeout, nil
	}
	var openStarted time.Time
	if s.openTimeout > 0 {
		openStarted = time.Now()
	}
	if err := s.connectLocked(); err != nil {
		return 0, err
	}
	if s.openTimeout <= 0 {
		return s.stallTimeout, nil
	}
	remaining := s.openTimeout - time.Since(openStarted)
	if remaining <= 0 {
		s.closeBodyLocked()
		return 0, link.NewRetryableError(
			fmt.Errorf("%w: attempt budget %s exhausted", errStreamStalled, s.openTimeout), "stalled",
		)
	}
	if s.stallTimeout > 0 && s.stallTimeout < remaining {
		return s.stallTimeout, nil
	}
	return remaining, nil
}

// readAttemptLocked reads once from the open body under limit. done reports
// that Read returns (n, err) as is; otherwise err goes to recovery.
func (s *session) readAttemptLocked(p []byte, limit time.Duration) (int, bool, error) {
	n, err := s.stallGuardedReadLocked(p, limit)
	if n > len(p) {
		// Every consumer copies through a buffer sized to len(p); a body
		// that over-reports makes them slice past it. Drop the body and
		// report the violation rather than hand back a bogus count.
		s.closeBodyLocked()
		return 0, true, fmt.Errorf("stream body returned %d bytes for a %d-byte read", n, len(p))
	}
	s.pos += int64(n)
	if n > 0 {
		s.deliveredLocked(err)
		return n, true, nil
	}
	err = s.emptyReadErrLocked(err)
	return 0, errors.Is(err, io.EOF), err
}

// stallGuardedReadLocked reads once from the body: if no bytes flow for limit
// the body context is cancelled and the read fails with a stall error instead
// of the bare cancellation.
func (s *session) stallGuardedReadLocked(p []byte, limit time.Duration) (int, error) {
	s.armStallLocked(limit)
	n, err := s.body.Read(p)
	return n, s.disarmStallLocked(err, limit)
}

func (s *session) armStallLocked(limit time.Duration) {
	if limit <= 0 {
		return
	}
	cancel := s.bodyCancel
	if cancel == nil {
		cancel = noopCancel
	}
	s.stallCancel.Store(cancel)
	if s.stall == nil {
		s.stall = time.AfterFunc(limit, s.stallFired)
	} else {
		s.stall.Reset(limit)
	}
}

func (s *session) disarmStallLocked(err error, limit time.Duration) error {
	if limit <= 0 {
		return err
	}
	if s.stall != nil {
		s.stall.Stop()
	}
	s.stallCancel.Store(context.CancelCauseFunc(noopCancel))
	if err != nil && s.bodyCtx != nil && errors.Is(context.Cause(s.bodyCtx), errStreamStalled) {
		// The cancellation is the watchdog's, not the caller's: report what
		// happened. The cancel error is left out of the chain so that nobody
		// above mistakes the stall for a cancelled read.
		return link.NewRetryableError(fmt.Errorf("%w: no data for %s", errStreamStalled, limit), "stalled")
	}
	return err
}

// deliveredLocked settles the body after a read that returned bytes: the
// bytes go to the caller and the next Read deals with any error.
func (s *session) deliveredLocked(err error) {
	s.failure.Store(nil)
	if err != nil {
		s.closeBodyLocked()
	} else {
		s.armIdleLocked()
	}
	if s.onRead != nil {
		s.onRead(s.resumes.Load())
	}
}

// emptyReadErrLocked drops the body after a read that returned no bytes and
// maps the outcome to the error recovery should see; [io.EOF] means the file
// is complete.
func (s *session) emptyReadErrLocked(err error) error {
	s.closeBodyLocked()
	switch {
	case err == nil:
		return io.ErrNoProgress
	case errors.Is(err, io.EOF):
		if s.pos >= s.size {
			return io.EOF
		}
		return io.ErrUnexpectedEOF // short body: resume at current offset
	default:
		return err
	}
}

// recoverStep consults the transport about err. It returns nil when the
// session should retry (counting a resume), or the terminal error: the
// caller's cancellation as is, anything else as a [RecoveryError].
//
// Caller holds s.mu; the lock is released across the transport recovery
// (link refresh and backoff sleeps can take seconds). The body is always nil
// at this point, so a Seek landing meanwhile just moves s.pos, which the
// post-recovery reconnect targets.
func (s *session) recoverStep(err error, rec *recovery) error {
	if cerr := s.ctx.Err(); cerr != nil {
		return cerr
	}
	s.failure.Store(&err)
	if rec.attempt >= s.maxResumes {
		return s.giveUpLocked(err, rec)
	}
	s.mu.Unlock()
	rerr := s.t.recover(s.ctx, err, rec)
	s.mu.Lock()
	if s.closed {
		return os.ErrClosed
	}
	if rerr != nil {
		if cerr := s.ctx.Err(); cerr != nil {
			return cerr
		}
		return s.giveUpLocked(rerr, rec)
	}
	rec.attempt++
	s.resumes.Add(1)
	return nil
}

// giveUpLocked ends a Read/Prime call whose recovery is spent: the transport
// may escalate (report the item broken), and the caller learns that retrying
// on top would only repeat what the session already did.
func (s *session) giveUpLocked(err error, rec *recovery) error {
	if reporter, ok := s.t.(exhaustionReporter); ok {
		reporter.exhausted(err, *rec)
	}
	return &RecoveryError{Err: err, Attempts: rec.attempt + 1, Refreshed: rec.refreshed}
}

func (s *session) Prime() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	if s.body != nil || s.pos >= s.size {
		return nil
	}
	var rec recovery
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		err := s.connectLocked()
		if err == nil {
			s.armIdleLocked()
			return nil
		}
		if rerr := s.recoverStep(err, &rec); rerr != nil {
			return rerr
		}
	}
}

func (s *session) Seek(offset int64, whence int) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, os.ErrClosed
	}
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = s.pos + offset
	case io.SeekEnd:
		next = s.size + offset
	default:
		return 0, fmt.Errorf("invalid seek whence %d", whence)
	}
	if next < 0 {
		return 0, fmt.Errorf("invalid seek to %d", next)
	}
	if next == s.pos {
		return next, nil
	}
	if s.body != nil && next > s.pos && next-s.pos <= sessionSeekDiscardMax {
		if err := s.discardLocked(next - s.pos); err != nil {
			// A stalled or failed discard drops the body; the next Read
			// reopens at next.
			s.closeBodyLocked()
		}
	} else {
		s.closeBodyLocked()
	}
	s.pos = next
	return next, nil
}

// discardLocked skips n bytes of the open body under the stall watchdog,
// bounded by sessionSeekDiscardTimeout, so a stalled edge cannot hold a Seek
// until the caller's own deadline.
func (s *session) discardLocked(n int64) error {
	limit := s.stallTimeout
	if limit <= 0 || limit > sessionSeekDiscardTimeout {
		limit = sessionSeekDiscardTimeout
	}
	s.armStallLocked(limit)
	_, err := io.CopyN(io.Discard, s.body, n)
	return s.disarmStallLocked(err, limit)
}

func (s *session) Close() error {
	s.cancel() // unblock any in-flight Read before taking the lock
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.closeBodyLocked()
	s.cacheReleaser = nil
	if s.idle != nil {
		s.idle.Stop()
	}
	if s.stall != nil {
		s.stall.Stop()
	}
	s.mu.Unlock()
	s.release()
	return nil
}

// release runs onClose once.
func (s *session) release() {
	s.releaseOnce.Do(func() {
		if s.onClose != nil {
			s.onClose()
		}
	})
}

// bindClose makes onClose run when the session ends, by Close or by its
// context: a parent that is cancelled without a Close still unregisters the
// stream. onClose is short and does not block, which is what lets it run
// from the context's callback instead of a task of its own.
func (s *session) bindClose(onClose func()) {
	s.onClose = onClose
	context.AfterFunc(s.ctx, s.release)
}

// connectLocked opens the body at s.pos. A watchdog bounds the open (link
// resolve, connect, response headers) by openTimeout, so a blackholed edge
// fails the attempt with a typed timeout instead of hanging until the
// caller's own deadline.
func (s *session) connectLocked() error {
	bctx, cancel := context.WithCancelCause(s.ctx)
	var watchdog *time.Timer
	if s.openTimeout > 0 {
		watchdog = time.AfterFunc(s.openTimeout, func() { cancel(errOpenTimedOut) })
	}
	body, err := s.t.open(bctx, s.pos)
	if watchdog != nil && !watchdog.Stop() {
		// The watchdog fired: whatever open returned is a casualty of it.
		if body != nil {
			_ = body.Close()
		}
		cancel(nil)
		if cerr := s.ctx.Err(); cerr != nil {
			return cerr
		}
		return link.NewRetryableError(fmt.Errorf("%w after %s", errOpenTimedOut, s.openTimeout), "open_timeout")
	}
	if err != nil {
		cancel(nil)
		return err
	}
	s.body = body
	if releaser, ok := body.(cachedRangeReleaser); ok {
		s.cacheReleaser = releaser
	}
	s.bodyCtx, s.bodyCancel = bctx, cancel
	return nil
}

func (s *session) closeBodyLocked() {
	if s.body != nil {
		_ = s.body.Close()
		s.body = nil
	}
	if s.bodyCancel != nil {
		s.bodyCancel(nil)
		s.bodyCancel = nil
	}
}

// stallFired runs on the timer goroutine while a Read may be holding s.mu
// across a blocking body read — so it must not lock; it only cancels the
// current body context (or no-ops), naming the stall as the cause.
func (s *session) stallFired() {
	if c, ok := s.stallCancel.Load().(context.CancelCauseFunc); ok && c != nil {
		c(errStreamStalled)
	}
}

func (s *session) armIdleLocked() {
	if s.idleTimeout <= 0 || s.body == nil {
		return
	}
	s.idleGen++
	s.idleArmGen = s.idleGen
	if s.idle == nil {
		s.idle = time.AfterFunc(s.idleTimeout, s.idleFired)
	} else {
		s.idle.Reset(s.idleTimeout)
	}
}

func (s *session) idleFired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.idleArmGen != s.idleGen {
		return
	}
	s.closeBodyLocked()
}

// httpTransport serves debrid links over HTTP with link refresh on failure.
type httpTransport struct {
	client  *http.Client
	getLink func(ctx context.Context) (Link, error)
	refresh func(ctx context.Context, bad Link, cause *link.Error) error
	// onBroken reports the item for repair once streaming it is hopeless:
	// recovery ran out after a rotated link, or the provider refused a fresh
	// one for good. The library rate-limits it per item.
	onBroken func()
	size     int64
	window   int64

	mu   sync.Mutex
	last Link
}

func (t *httpTransport) open(ctx context.Context, pos int64) (io.ReadCloser, error) {
	dl, err := t.getLink(ctx)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.last = dl
	t.mu.Unlock()

	if !dl.BillsRanges || pos+t.window >= t.size {
		return t.openRangeWithLink(ctx, dl, pos, 0)
	}
	end := pos + t.window
	body, err := t.openRangeWithLink(ctx, dl, pos, end)
	if err != nil {
		return nil, err
	}
	return &windowedBody{ctx: ctx, t: t, body: body, pos: pos, end: end, window: t.window}, nil
}

type windowedBody struct {
	ctx    context.Context
	t      *httpTransport
	body   io.ReadCloser
	pos    int64
	end    int64
	window int64
}

func (b *windowedBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	b.pos += int64(n)
	if !errors.Is(err, io.EOF) || b.pos != b.end || b.end >= b.t.size {
		return n, err
	}
	if n > 0 {
		return n, nil
	}

	b.window = min(b.window*sessionWindowGrowth, sessionWindowMax)
	end, requestEnd := b.pos+b.window, b.pos+b.window
	if end >= b.t.size {
		end, requestEnd = b.t.size, 0
	}
	body, openErr := b.t.openRange(b.ctx, b.pos, requestEnd)
	if openErr != nil {
		return 0, openErr
	}
	_ = b.body.Close()
	b.body, b.end = body, end
	return b.Read(p)
}

func (b *windowedBody) Close() error {
	return b.body.Close()
}

func (t *httpTransport) openRange(ctx context.Context, pos, end int64) (io.ReadCloser, error) {
	dl, err := t.getLink(ctx)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.last = dl
	t.mu.Unlock()
	return t.openRangeWithLink(ctx, dl, pos, end)
}

func (t *httpTransport) openRangeWithLink(
	ctx context.Context,
	dl Link,
	pos, end int64,
) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dl.URL, nil)
	if err != nil {
		return nil, link.NewPermanentError(err, "request_creation_failed")
	}
	wanted := "bytes=" + strconv.FormatInt(pos, 10) + "-"
	if end > 0 {
		wanted += strconv.FormatInt(end-1, 10)
	}
	req.Header.Set("Range", wanted)
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := t.client.Do(req)
	if err != nil {
		return nil, link.ClassifyTransportError(err)
	}
	switch {
	case resp.StatusCode == http.StatusPartialContent:
		return resp.Body, nil
	case resp.StatusCode == http.StatusOK && pos == 0:
		return resp.Body, nil
	case resp.StatusCode == http.StatusOK && pos <= sessionSeekDiscardMax:
		// Server ignored the Range header but the offset is small enough to
		// discard our way to it.
		if _, copyNErr := io.CopyN(io.Discard, resp.Body, pos); copyNErr != nil {
			_ = resp.Body.Close()
			return nil, link.ClassifyTransportError(copyNErr)
		}
		return resp.Body, nil
	case resp.StatusCode == http.StatusOK:
		_ = resp.Body.Close()
		return nil, link.NewPermanentError(
			fmt.Errorf("server ignored range request at offset %d", pos), "no_range_support")
	default:
		// Classify from the status line and headers alone. The error body
		// is closed unread: a CDN that stalls it must not hold the open
		// past its watchdog and turn a 429 Retry-After or an X-Error code
		// into a retryable timeout.
		status, header := resp.StatusCode, resp.Header
		_ = resp.Body.Close()
		if code := header.Get("X-Error"); code != "" {
			return nil, link.ErrorCodeToLinkError(code)
		}
		return nil, link.ClassifyStreamStatus(status, header)
	}
}

// recover reacts to a failed attempt. A transient failure (timeout, stall,
// reset, 5xx) earns one retry of the same URL, which rides out a dropped
// connection or a one-off edge hiccup; a second one rotates the link instead
// of hammering an edge that may be dead, so the provider either hands out a
// working edge or says the file is gone.
func (t *httpTransport) recover(ctx context.Context, err error, rec *recovery) error {
	if permanent(err) {
		return err
	}
	lerr := link.GetLinkError(err)
	if lerr == nil {
		lerr = link.ClassifyTransportError(err)
	}
	switch {
	case lerr.ShouldBackoff():
		if lerr.RetryAfter > sessionMaxThrottleWait {
			return err
		}
		wait := lerr.RetryAfter
		if wait <= 0 {
			wait = sessionBackoff(rec.attempt)
		}
		return sleepCtx(ctx, wait)
	case lerr.ShouldRefetch(), lerr.ShouldDisableAccount():
		return t.rotate(ctx, lerr, rec)
	case rec.attempt == 0:
		return sleepCtx(ctx, sessionBackoff(rec.attempt))
	default:
		if serr := sleepCtx(ctx, sessionBackoff(rec.attempt)); serr != nil {
			return serr
		}
		return t.rotate(ctx, lerr, rec)
	}
}

// rotate rejects the link that failed and asks for a fresh one, within
// sessionRefreshTimeout. A refusal that is final reports the item broken and
// ends the call; a transient one does not, since the next open asks again.
func (t *httpTransport) rotate(ctx context.Context, cause *link.Error, rec *recovery) error {
	t.mu.Lock()
	bad := t.last
	t.mu.Unlock()
	if bad.URL == "" {
		return nil // nothing to invalidate; next open re-fetches
	}
	rctx, cancel := context.WithTimeout(ctx, sessionRefreshTimeout)
	defer cancel()
	err := t.refresh(rctx, bad, cause)
	switch {
	case err == nil:
		rec.refreshed = true
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case permanent(err):
		t.broken()
		return err
	default:
		return nil
	}
}

// exhausted implements exhaustionReporter: a call that ran out of recovery
// even on a rotated link means the item no longer streams.
func (t *httpTransport) exhausted(_ error, rec recovery) {
	if rec.refreshed {
		t.broken()
	}
}

func (t *httpTransport) broken() {
	if t.onBroken != nil {
		t.onBroken()
	}
}

// permanent reports whether err is a confirmed, final refusal.
func permanent(err error) bool {
	if customErr, ok := errors.AsType[*customerror.Error](err); ok && customErr.IsPermanent() {
		return true
	}
	lerr := link.GetLinkError(err)
	return lerr != nil && lerr.IsPermanent()
}

// usenetTransport serves a session body by pulling directly from a usenet
// FileHandle. Per-segment backbone failover lives inside the usenet client;
// retries here only reopen recoverable handles at the current offset.
type usenetTransport struct {
	size              int64
	openFile          func(ctx context.Context) (DirectReader, error)
	onArticleNotFound func()
	irrecoverable     atomic.Bool
	notifyOnce        sync.Once
}

// DirectReader is a protocol-native random-access reader. The opener selects
// whether it owns rewind persistence or sits beneath a downstream cache.
type DirectReader interface {
	ReadAtContext(ctx context.Context, p []byte, off int64) (int, error)
	Prefetch(ctx context.Context, off, length int64)
	Close() error
}

// RewindOwner identifies the layer that retains already-delivered bytes.
type RewindOwner uint8

const (
	RewindOwnerApplication RewindOwner = iota
	RewindOwnerDownstream
)

type usenetBody struct {
	h       DirectReader
	ctx     context.Context
	pos     int64
	size    int64
	onError func(error)
}

func (b *usenetBody) Read(p []byte) (int, error) {
	if b.pos >= b.size {
		return 0, io.EOF
	}
	if int64(len(p)) > b.size-b.pos {
		p = p[:b.size-b.pos]
	}
	n, err := b.h.ReadAtContext(b.ctx, p, b.pos)
	b.pos += int64(n)
	if err != nil && b.onError != nil {
		b.onError(err)
	}
	if err == nil && n == 0 {
		err = io.ErrNoProgress
	}
	return n, err
}

func (b *usenetBody) Close() error { return b.h.Close() }

func (b *usenetBody) ReleaseCachedRange(off, length int64) {
	if releaser, ok := b.h.(cachedRangeReleaser); ok {
		releaser.ReleaseCachedRange(off, length)
	}
}

func (t *usenetTransport) open(ctx context.Context, pos int64) (io.ReadCloser, error) {
	if t.irrecoverable.Load() {
		return nil, customerror.NewArticleNotFoundError(nil)
	}
	h, err := t.openFile(ctx)
	if err != nil {
		t.markArticleNotFound(err)
		return nil, err
	}
	// Unlike an HTTP transport, opening a Usenet handle performs no upstream
	// I/O. Demand-read one byte so Session.Prime can reject a missing article
	// before an HTTP/WebDAV handler commits successful response headers. The
	// reader caches the containing segment, so the subsequent body read does
	// not download it again and still starts at pos.
	var probe [1]byte
	n, err := h.ReadAtContext(ctx, probe[:], pos)
	if err != nil && (!errors.Is(err, io.EOF) || n != len(probe)) {
		_ = h.Close()
		t.markArticleNotFound(err)
		return nil, err
	}
	if n != len(probe) {
		_ = h.Close()
		return nil, fmt.Errorf(
			"usenet stream prime at offset %d read %d bytes, want %d: %w",
			pos,
			n,
			len(probe),
			io.ErrUnexpectedEOF,
		)
	}
	return &usenetBody{
		h:    h,
		ctx:  ctx,
		pos:  pos,
		size: t.size,
		onError: func(err error) {
			t.markArticleNotFound(err)
		},
	}, nil
}

func (t *usenetTransport) recover(ctx context.Context, err error, rec *recovery) error {
	if t.markArticleNotFound(err) || permanent(err) {
		return err
	}
	return sleepCtx(ctx, sessionBackoff(rec.attempt))
}

// budget implements budgeted: a Usenet open performs a segment read that may
// queue for a connection, so it is not cut short like a CDN open.
func (t *usenetTransport) budget() sessionBudget {
	return sessionBudget{stallTimeout: usenetStallTimeout, maxResumes: usenetMaxResumes}
}

func (t *usenetTransport) markArticleNotFound(err error) bool {
	if !customerror.IsArticleNotFoundError(err) {
		return false
	}
	t.irrecoverable.Store(true)
	t.notifyOnce.Do(func() {
		if t.onArticleNotFound != nil {
			t.onArticleNotFound()
		}
	})
	return true
}

func sessionBackoff(attempt int) time.Duration {
	if attempt <= 0 {
		return 0 // first retry is immediate: most blips are one-shot
	}
	return sessionResumeBaseDelay << min(attempt-1, sessionBackoffMaxShift) // 0.5s, 1s, 2s, 4s
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
