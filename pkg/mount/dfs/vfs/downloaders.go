package vfs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/library"
	fuseconfig "github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs/ranges"
	"github.com/sirrobot01/decypharr/pkg/usenet/fs/reader"
)

const (
	// defaultChunkSize is the per-request chunk when the config sets none.
	defaultChunkSize = 4 << 20
	// defaultReadAheadChunks is the read-ahead, in chunks, when the config
	// sets none.
	defaultReadAheadChunks = 4
	// defaultRetries is the per-chunk attempt count when the config sets none.
	defaultRetries = 3
	// chunkGrowthFactor is how fast adaptive chunks grow on success.
	chunkGrowthFactor = 2
	// matchWindowChunkDivisor: a read within chunkSize/matchWindowChunkDivisor
	// past a downloader's offset reuses that downloader.
	matchWindowChunkDivisor = 2
	// maxDownloaderIdleTime is how long a downloader waits before stopping.
	maxDownloaderIdleTime = 5 * time.Second
	// maxSkipBytes is how far a downloader will skip before restarting.
	maxSkipBytes = 1 << 20 // 1MB
	// maxErrorCount is the number of errors before giving up.
	maxErrorCount = 10
	// downloaderWindow is how close a read must be to reuse a downloader.
	downloaderWindow = 4 * 1024 * 1024 // 4MB
	// probeChunkSize is the (small) initial chunk a priority downloader uses.
	// Latency-sensitive probe reads (ffprobe seeking to the moov atom near EOF)
	// must return a few bytes fast and release the NNTP connection quickly,
	// instead of being bundled behind a multi-MB read-ahead chunk.
	probeChunkSize = 1 * 1024 * 1024 // 1MB
	// kickerInterval is how often the safety-net ticker checks waiters and idle timeout.
	kickerInterval = 5 * time.Second
	// activeWaiterKickerInterval is the faster fallback cadence while readers are blocked.
	activeWaiterKickerInterval = 1 * time.Second
	// idleTimeout is how long before stopping all downloaders due to inactivity.
	idleTimeout = 30 * time.Second
	// circuitCooldownDuration is how long to block requests after max errors
	// reached. Kept short: a probe-heavy workload (Sonarr/Radarr library
	// scans) issues many short-lived reads, so a long lockout turns a brief
	// provider hiccup into minutes of "unable to detect if file is a sample".
	circuitCooldownDuration = 2 * time.Minute
	// maxChunkSizeMultiplier caps adaptive chunk growth at this multiple of baseChunkSize.
	// Without a cap, binary doubling eventually produces chunk sizes in the GB range,
	// causing oversized HTTP range requests that are wasteful on seeks.
	maxChunkSizeMultiplier = 16
	// downloadBatchSize is the largest background-transfer batch. It matches
	// the DFS buffer block size, while reads serving a parked caller are
	// limited to that caller's remaining range instead.
	downloadBatchSize = 1 << 20
	// readAheadPokeInterval is how far a read may advance through cached bytes
	// before keepAhead re-extends the download frontier. Playback crosses it
	// several times a second, so the frontier stays well ahead while most warm
	// reads skip dls.mu entirely.
	readAheadPokeInterval = 1 << 20

	minReadAhead        = 4 << 20
	readAheadRampFactor = 4
	readAheadTime       = 60 * time.Second
	readRatePeriod      = time.Second
	rateHistoryWeight   = 3
	rateSmoothingTotal  = rateHistoryWeight + 1
)

// Downloaders coordinates multiple concurrent downloads to a cache item.
type Downloaders struct {
	// group is the item's task group: the kicker runs on it, and parentCtx is
	// its context.
	group         *task.Group
	parentCtx     context.Context
	ctx           context.Context
	cancel        context.CancelFunc
	item          *CacheItem
	backend       Backend
	chunkSize     int64
	readAheadSize int64
	retries       int
	client        string

	mu         sync.Mutex
	dls        []*downloader
	waiters    []waiter
	errorCount int
	lastErr    error
	closed     bool

	run *readRun

	// stopping is true while StopAll() is tearing down the current session.
	// It blocks the idle-restart path from spinning up a fresh kicker before
	// the previous one has fully exited and the new ctx is installed.
	stopping bool
	// stopCond is broadcast when StopAll finishes tearing down a session
	// (stopping goes false and a fresh ctx is installed). Download waits on
	// it instead of proceeding mid-teardown: a downloader spawned on the old,
	// already-canceled ctx exits instantly and fails every pending waiter
	// with a spurious "context canceled" read error. Lazily initialized under
	// mu via stopCondLocked.
	stopCond *sync.Cond
	// idle is true when all downloaders have stopped. Guarded by mu so that
	// the restart decision in Download() and the teardown in StopAll() are
	// serialized with kicker lifecycle changes.
	idle bool

	// streamID is the active stream registration ID for tracking
	streamID string
	// streamTracked mirrors streamID != "" for the lock-free fast path in
	// ensureStreamTracked. Written only under dls.mu.
	streamTracked atomic.Bool

	// Atomic waiter count for fast-path check (avoids locking dls.mu in Write() when no waiters)
	waiterCount atomic.Int32
	// minWaiterEnd is the smallest End() among parked waiters (MaxInt64 when
	// none); cacheWriter.Write skips kickWaiters until its frontier crosses
	// it. Fills this gate misses are rescued by the active-waiter ticker.
	// Recomputed under dls.mu whenever the waiter set changes.
	minWaiterEnd atomic.Int64

	// Idle timeout tracking
	lastActivity atomic.Int64  // Unix nano timestamp of last download activity
	kickerDone   chan struct{} // Signals kicker goroutine has exited; a fresh channel per session

	// Circuit breaker - blocks all requests when max errors reached
	circuitOpen   atomic.Bool  // True when circuit is "open" (blocking all requests)
	circuitOpenAt atomic.Int64 // Unix nano timestamp when circuit opened
}

// NewDownloaders creates a new download coordinator.
func NewDownloaders(g *task.Group, mgr Backend, item *CacheItem, cfg *fuseconfig.FuseConfig) *Downloaders {
	parentCtx := g.Context()
	ctx, cancel := context.WithCancel(parentCtx)
	chunkSize := cfg.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	readAheadSize := cfg.ReadAheadSize
	if readAheadSize <= 0 {
		readAheadSize = chunkSize * defaultReadAheadChunks
	}
	retries := cfg.Retries
	if retries <= 0 {
		retries = defaultRetries
	}

	dls := &Downloaders{
		group:         g,
		parentCtx:     parentCtx,
		ctx:           ctx,
		cancel:        cancel,
		item:          item,
		backend:       mgr,
		chunkSize:     chunkSize,
		readAheadSize: readAheadSize,
		retries:       retries,
		client:        cfg.Client,
		// streamID is populated lazily when the first read occurs.
		streamID: "",
		run:      newReadRun(),
	}
	dls.minWaiterEnd.Store(math.MaxInt64)
	dls.touchActivity() // Initialize activity timestamp

	// Background kicker to handle stalled waiters and idle detection
	dls.startKicker()

	return dls
}

// ensureStreamTracked makes sure the active stream is registered when reads
// begin. Runs on every read, so it is lock-free after the first registration.
func (dls *Downloaders) ensureStreamTracked() {
	if dls.streamTracked.Load() {
		return
	}
	dls.mu.Lock()
	defer dls.mu.Unlock()
	dls.ensureStreamTrackedLocked()
}

// ensureStreamTrackedLocked is ensureStreamTracked's body for callers that
// already hold dls.mu. DownloadWithPriority uses this instead of
// ensureStreamTracked so registration happens only after the
// stopping/closed checks under the lock have passed — it must not register a
// stream (or create any other side effect) while a StopAll teardown is still
// in flight.
func (dls *Downloaders) ensureStreamTrackedLocked() {
	if dls.closed || dls.streamID != "" {
		return
	}

	dls.streamID = dls.backend.TrackStream(dls.item.entry, dls.item.filename, dls.client)
	dls.streamTracked.Store(true)
}

// untrackStreamLocked removes the stream registration. Caller must hold dls.mu.
func (dls *Downloaders) untrackStreamLocked() {
	if dls.streamID == "" {
		return
	}
	dls.streamTracked.Store(false)
	dls.backend.UntrackStream(dls.streamID)
	dls.streamID = ""
}

// waiter represents a caller waiting for a range to be downloaded.
type waiter struct {
	r       ranges.Range
	run     *readRun
	errChan chan<- error
	// priority marks a latency-sensitive read (e.g. ffprobe's near-EOF moov
	// seek). Priority waiters spawn a dedicated small-chunk downloader with no
	// read-ahead extension so they don't queue behind bulk prefetch.
	priority bool
}

// downloader represents a single download goroutine.
type downloader struct {
	dls    *Downloaders
	quit   chan struct{}
	kick   chan struct{}
	ctx    context.Context    // per-downloader context; canceled by stop()
	cancel context.CancelFunc // cancels ctx

	mu        sync.Mutex
	start     int64 // Starting offset
	offset    int64 // Current offset
	maxOffset int64 // How far to download
	skipped   int64 // Consecutive skipped bytes
	stopped   bool
	closed    bool

	baseChunkSize    int64
	currentChunkSize int64
	// priority downloaders keep a small fixed chunk size (no adaptive growth)
	// so each Stream call is short and yields its connection quickly.
	priority bool

	// session is one long-lived, resilient byte stream for this downloader,
	// opened lazily on the first chunk. It reuses a single HTTP connection
	// across chunks and recovers link expiry/CDN failures in place, so the
	// per-chunk retry loop here rarely fires. Guarded by mu.
	session library.StreamReader
	// failures is the session's failure reporter, readable without mu:
	// ensureSession holds mu across a possibly slow open, and a reader
	// giving up asks for the cause while holding Downloaders.mu.
	failures atomic.Pointer[library.FailureReporter]

	readAhead *reader.ReadAhead
	urgency   *reader.Priority

	wg sync.WaitGroup

	idleTimer *time.Timer

	// lastKickNano rate-limits keepalive kicks (setMaxOffset calls that
	// don't advance maxOffset).
	lastKickNano atomic.Int64

	// copyBuf is the reusable batch buffer streamChunk copies through.
	// Only the downloader goroutine touches it.
	copyBuf []byte
}

// batchBuf returns a reusable copy buffer no larger than the current missing
// range. Small probes therefore do not retain a full 1 MiB allocation.
func (dl *downloader) batchBuf(size int64) []byte {
	want := int(min(size, int64(downloadBatchSize)))
	if want <= 0 {
		return nil
	}
	if cap(dl.copyBuf) < want {
		dl.copyBuf = make([]byte, want)
	}
	return dl.copyBuf[:want]
}

// copyBatched copies size bytes from src to dst through buf, coalescing
// writes to len(buf) in throughput mode. nextReadLimit returns zero for that
// mode. A positive value switches to latency mode: pending bytes are published
// before another source read, that read is capped to the returned size, and
// its bytes are published immediately. A src error is returned only after the
// bytes read alongside it were flushed.
func copyBatched(dst io.Writer, src io.Reader, size int64, buf []byte, nextReadLimit func() int64) error {
	if size < 0 {
		return fmt.Errorf("copy size must be non-negative: %d", size)
	}
	if size == 0 {
		return nil
	}
	if len(buf) == 0 {
		return io.ErrShortBuffer
	}
	c := &batchCopier{dst: dst, src: src, buf: buf, remaining: size, nextReadLimit: nextReadLimit}
	for c.remaining > 0 {
		if err := c.step(); err != nil {
			return err
		}
	}
	return nil
}

// batchCopier is copyBatched's state: buf[:fill] holds read bytes not yet
// written to dst.
type batchCopier struct {
	dst           io.Writer
	src           io.Reader
	buf           []byte
	fill          int
	remaining     int64
	nextReadLimit func() int64
}

func (c *batchCopier) readLimit() int64 {
	if c.nextReadLimit == nil {
		return 0
	}
	return c.nextReadLimit()
}

func (c *batchCopier) flush() error {
	if c.fill == 0 {
		return nil
	}
	n, err := c.dst.Write(c.buf[:c.fill])
	if err != nil {
		return err
	}
	if n != c.fill {
		return io.ErrShortWrite
	}
	c.fill = 0
	return nil
}

// step performs one source read (or one pending flush) of copyBatched.
func (c *batchCopier) step() error {
	limit := c.readLimit()
	// A waiter may arrive while a background batch is partly full. Publish
	// those bytes before initiating any more potentially-blocking I/O; dst
	// progress may then change the waiter's remaining range.
	if limit > 0 && c.fill > 0 {
		return c.flush()
	}

	want := min(int64(len(c.buf)-c.fill), c.remaining)
	if limit > 0 {
		want = min(want, limit)
	}
	n, rerr := c.src.Read(c.buf[c.fill : c.fill+int(want)])
	if n < 0 || n > int(want) {
		// A Reader that reports more bytes than the slice it was handed
		// would make the write below slice past the batch buffer and
		// panic the process (this goroutine has no recover). Fail the
		// chunk instead and let the retry path deal with it.
		return fmt.Errorf("stream read returned %d bytes for a %d-byte buffer", n, want)
	}
	c.fill += n
	c.remaining -= int64(n)
	if n == 0 && rerr == nil {
		if err := c.flush(); err != nil {
			return err
		}
		return io.ErrNoProgress
	}

	// Recheck after Read: a waiter could have arrived while the source was
	// blocked, in which case the bytes just returned must be visible now.
	latencyMode := limit > 0 || c.readLimit() > 0
	if rerr != nil || c.fill == len(c.buf) || c.remaining == 0 || latencyMode {
		if err := c.flush(); err != nil {
			return err
		}
	}
	return rerr
}

// waiterReadLimitLocked returns how many bytes a downloader at off may request
// before it reaches the earliest parked reader it is about to serve. Zero
// means it serves none and may use throughput-sized batches. Caller holds
// dls.mu.
func (dls *Downloaders) waiterReadLimitLocked(off int64) int64 {
	window := dls.downloaderMatchWindowLocked()
	var limit int64
	for _, w := range dls.waiters {
		end := w.r.End()
		if end <= off || w.r.Pos >= off+window {
			continue
		}
		if limit == 0 || end-off < limit {
			limit = end - off
		}
	}
	return limit
}

func (dls *Downloaders) raiseServingLocked() {
	for _, dl := range dls.dls {
		if _, off := dl.getRange(); dls.waiterReadLimitLocked(off) > 0 {
			dl.urgency.SetWaiting(true)
		}
	}
}

// keepAhead extends the download frontier past a read that was served from
// cache. Warm sequential playback calls this on every read, so it is gated on
// read position: only a seek or readAheadPokeInterval of progress takes the
// coordinator lock.
func (dls *Downloaders) keepAhead(run *readRun, off, length int64) {
	last := run.lastPoke.Load()
	if last >= 0 && off >= last && off-last < readAheadPokeInterval {
		return
	}
	if !run.lastPoke.CompareAndSwap(last, off) {
		return
	}

	dls.ensureStreamTracked()
	dls.touchActivity()

	dls.mu.Lock()
	defer dls.mu.Unlock()
	if dls.closed || dls.stopping {
		return
	}
	dls.restartKickerIfIdleLocked()
	r := ranges.Range{Pos: off, Size: length}
	run.trackLocked(r)
	_ = dls.ensureDownloaderLocked(run, r, false)
}

// Download blocks until the range r is on disk, or until ctx is canceled.
func (dls *Downloaders) Download(ctx context.Context, r ranges.Range) error {
	_, err := dls.downloadFor(ctx, dls.run, r, false)
	return err
}

// DownloadWithPriority is Download with an optional priority hint. Priority
// reads (small/random/near-EOF, e.g. ffprobe) get a dedicated small-chunk
// downloader with no read-ahead extension so they are not starved behind bulk
// sequential prefetch under high connection load.
//
// The bool reports whether r was already fully cached when the call was
// made, checked under dls.mu.
func (dls *Downloaders) DownloadWithPriority(ctx context.Context, r ranges.Range, priority bool) (bool, error) {
	return dls.downloadFor(ctx, dls.run, r, priority)
}

func (dls *Downloaders) downloadFor(
	ctx context.Context,
	run *readRun,
	r ranges.Range,
	priority bool,
) (bool, error) {
	// Circuit breaker: reject immediately if circuit is open
	if dls.isCircuitOpen() {
		lastErr := dls.getLastErr()
		if lastErr == nil {
			return false, errors.New("circuit breaker open, cooldown active")
		}
		return false, fmt.Errorf("circuit breaker open, cooldown active: last error: %w", lastErr)
	}

	// Update activity timestamp for idle detection
	dls.touchActivity()

	dls.mu.Lock()
	// Wait out an in-flight StopAll: it has (or is about to have) canceled the
	// current ctx, and anything we start on it dies instantly. StopAll always
	// clears stopping and broadcasts, so this wait is bounded.
	for dls.stopping && !dls.closed {
		dls.stopCondLocked().Wait()
	}
	if dls.closed {
		dls.mu.Unlock()
		return false, errors.New("downloaders closed")
	}
	if dls.ctx.Err() != nil {
		ctxErr := dls.ctx.Err()
		dls.mu.Unlock()
		return false, ctxErr
	}

	dls.restartKickerIfIdleLocked()
	dls.ensureStreamTrackedLocked()
	if !priority {
		run.trackLocked(r)
	}

	// Fast path: already have it
	if dls.item.HasRange(r) {
		if ensureDownloaderLockedErr := dls.ensureDownloaderLocked(run, r, priority); ensureDownloaderLockedErr != nil {
			dls.mu.Unlock()
			return true, ensureDownloaderLockedErr
		}
		dls.mu.Unlock()
		return true, nil
	}
	// Create waiter channel
	errChan := make(chan error, 1)
	dls.waiters = append(dls.waiters, waiter{r: r, run: run, errChan: errChan, priority: priority})
	dls.waiterCount.Add(1)
	if end := r.End(); end < dls.minWaiterEnd.Load() {
		dls.minWaiterEnd.Store(end)
	}

	// Ensure downloader running
	if ensureDownloaderLockedErr := dls.ensureDownloaderLocked(run, r, priority); ensureDownloaderLockedErr != nil {
		// Remove our waiter on error
		dls.removeWaiterLocked(errChan)
		dls.mu.Unlock()
		return false, ensureDownloaderLockedErr
	}
	dls.raiseServingLocked()

	dls.mu.Unlock()

	// Block until range is fulfilled, caller canceled, or error.
	// Selecting on ctx.Done() prevents goroutine leaks when the FUSE read
	// is interrupted (client disconnect, read timeout, unmount).
	select {
	case recvErr := <-errChan:
		return false, recvErr
	case <-ctx.Done():
		dls.mu.Lock()
		dls.removeWaiterLocked(errChan)
		cause := dls.failureCauseLocked(r.Pos)
		dls.mu.Unlock()
		select {
		case recvErr := <-errChan:
			// Answered while we were giving up: that answer stands.
			return false, recvErr
		default:
		}
		return false, interrupted(ctx.Err(), cause)
	}
}

// failureCauseLocked names why the range at pos is not there yet: the last
// download error, or else the failure the serving downloader's stream is
// recovering from. Nil when nothing has failed. Caller holds dls.mu.
func (dls *Downloaders) failureCauseLocked(pos int64) error {
	if dls.lastErr != nil {
		return dls.lastErr
	}
	if dl := dls.findDownloaderForPosLocked(pos); dl != nil {
		return dl.lastFailure()
	}
	return nil
}

// interrupted is the error of a read whose own context ended while its range
// was still downloading. It keeps ctxErr in the chain, which decides the
// errno, and adds cause, the real transport failure, when one was seen. A
// cause that itself carries a context error is quoted rather than wrapped: it
// must not turn a timed-out read into a cancelled one.
func interrupted(ctxErr, cause error) error {
	switch {
	case cause == nil:
		return ctxErr
	case errors.Is(cause, context.Canceled), errors.Is(cause, context.DeadlineExceeded):
		return fmt.Errorf("%w; last download failure: %s", ctxErr, cause.Error())
	default:
		return fmt.Errorf("%w; last download failure: %w", ctxErr, cause)
	}
}

const (
	// downloadRetryAttempts bounds how many times a read re-attempts a
	// transient download failure before surfacing EIO to FUSE. ffprobe treats
	// one EIO as fatal ("unable to detect if file is a sample"), so a single
	// connection-starvation blip under load must not fail it — but we must not
	// block it long either, since ffprobe has its own I/O timeout.
	downloadRetryAttempts = 3
	downloadRetryBackoff  = 150 * time.Millisecond

	// probeTailZone: a read whose end lands in the final zone of the file is
	// treated as a latency-sensitive probe (ffprobe seeking to the MP4 moov
	// atom / MKV cues near EOF). For sequential playback this only matters at
	// the very end, where read-ahead is clipped anyway — negligible cost.
	probeTailZone = 64 * 1024 * 1024
)

// isProbeRead reports whether a read looks like a media-probe access pattern
// (near-EOF), which should be prioritized over bulk sequential prefetch.
func isProbeRead(off, length, fileSize int64) bool {
	if fileSize <= 0 || length <= 0 {
		return false
	}
	return off+length >= fileSize-probeTailZone
}

// DownloadWithRetry blocks until r is available, re-attempting transient
// failures a few times with short backoff so a momentary connection shortage
// under high load does not surface as a hard read error to ffprobe. It fails
// fast (no retry) on cancellation, an open circuit breaker, a non-transient
// error, or a stream that already spent its own recovery budget — retrying
// those would only spin, or stack a second full recovery cycle on the first.
func (dls *Downloaders) DownloadWithRetry(
	ctx context.Context,
	run *readRun,
	r ranges.Range,
	priority bool,
) (bool, error) {
	var hit bool
	var err error
	for attempt := range downloadRetryAttempts {
		if hit, err = dls.downloadFor(ctx, run, r, priority); err == nil {
			return hit, nil
		}
		if ctx.Err() != nil || dls.isCircuitOpen() || library.RecoverySpent(err) ||
			!customerror.IsRetriableError(err) {
			return hit, err
		}
		select {
		case <-ctx.Done():
			return hit, ctx.Err()
		case <-time.After(downloadRetryBackoff * time.Duration(attempt+1)):
		}
	}
	return hit, err
}

// removeWaiterLocked removes a waiter by its channel (call with lock held).
// Order is not significant, so swap-with-last is used for O(1) removal.
func (dls *Downloaders) removeWaiterLocked(errChan chan<- error) {
	for i, w := range dls.waiters {
		if w.errChan == errChan {
			last := len(dls.waiters) - 1
			dls.waiters[i] = dls.waiters[last]
			dls.waiters = dls.waiters[:last]
			dls.waiterCount.Add(-1)
			dls.recomputeMinWaiterEndLocked()
			return
		}
	}
}

// recomputeMinWaiterEndLocked refreshes minWaiterEnd from the current waiter
// set. Caller holds dls.mu.
func (dls *Downloaders) recomputeMinWaiterEndLocked() {
	minEnd := int64(math.MaxInt64)
	for _, w := range dls.waiters {
		if end := w.r.End(); end < minEnd {
			minEnd = end
		}
	}
	dls.minWaiterEnd.Store(minEnd)
}

func (dls *Downloaders) getLastErr() error {
	dls.mu.Lock()
	defer dls.mu.Unlock()
	return dls.lastErr
}

// ensureDownloaderLocked finds or creates a downloader for the range.
// It extends the requested range by readAheadSize before clipping to missing
// data, so the downloader's target always stays ahead of the read position.
// The downloader idle timeout naturally limits waste on probes/seeks.
func (dls *Downloaders) ensureDownloaderLocked(run *readRun, r ranges.Range, priority bool) error {
	// Priority reads fetch only the missing bytes they actually need (no
	// read-ahead extension) so they complete and release the connection fast.
	// Bulk reads extend by read-ahead then clip to actual missing bytes.
	if priority {
		r = dls.item.FindMissing(r)
	} else {
		r = dls.extendAndFindMissingRangeLocked(run, r)
	}

	// If the requested range + read-ahead is already present, we just need
	// to kick an existing downloader to prevent idle timeout. No new download needed.
	if r.IsEmpty() {
		dls.kickExistingDownloaderLocked(run, r.Pos)
		return nil
	}

	// Target end: download the full missing range
	targetEnd := r.Pos + r.Size

	// Check error count
	if dls.errorCount >= maxErrorCount {
		if dls.lastErr == nil {
			return fmt.Errorf("too many errors (%d)", dls.errorCount)
		}
		return fmt.Errorf("too many errors (%d): last error: %w", dls.errorCount, dls.lastErr)
	}

	// Look for existing downloader in range
	dls.removeClosed()
	if dl := dls.findDownloaderForPosLocked(r.Pos); dl != nil {
		// Extend existing downloader
		dl.setMaxOffset(targetEnd)
		dl.followLocked(run)
		return nil
	}

	// Reaching here means the read position is served by no existing
	// downloader — a seek. Retire the ones it left behind before starting the
	// new one, or their read-ahead keeps pulling into a cache nobody will read
	// while competing for the same pipe as the range the reader is waiting on.
	//
	// A priority read is exempt: it is a probe excursion (ffprobe reaching for
	// the moov atom near EOF), not a change of playback position, and playback
	// resumes where it was. Retiring on it would tear down the downloader the
	// player is about to read from and cost a whole extra session.
	if !priority {
		dls.retireAbandonedLocked(r.Pos)
	}

	return dls.newDownloaderLocked(run, r, targetEnd, priority)
}

// retireAbandonedLocked stops downloaders that no longer serve the read
// position and have no reader parked on them. Caller holds dls.mu.
//
// Only with a single open handle: then a downloader that matches no read
// position really has been left behind. With several handles open the same
// downloader may be feeding another reader mid-file, and at the instant of a
// seek the two are indistinguishable — so there we leave them alone and let
// the idle timeout do the work.
func (dls *Downloaders) retireAbandonedLocked(pos int64) {
	if dls.item.opens.Load() > 1 {
		return
	}
	window := dls.downloaderMatchWindowLocked()
	for _, dl := range dls.dls {
		start, off := dl.getRange()
		if pos >= start && pos < off+window {
			continue // still serves the new position
		}
		needed := false
		for _, w := range dls.waiters {
			if w.r.Pos < off+window && w.r.End() > start {
				needed = true
				break
			}
		}
		if needed {
			continue
		}
		dl.stop()
	}
}

// extendAndFindMissingRangeLocked expands a request by read-ahead and returns
// only the missing tail that must be downloaded.
func (dls *Downloaders) extendAndFindMissingRangeLocked(run *readRun, r ranges.Range) ranges.Range {
	bufferWindow := dls.readAheadSize
	if bufferWindow <= 0 {
		bufferWindow = dls.chunkSize * defaultReadAheadChunks
	}
	r.Size += min(bufferWindow, run.windowLocked())
	if r.Pos+r.Size > dls.item.info.Size {
		r.Size = dls.item.info.Size - r.Pos
	}
	return dls.item.FindMissing(r)
}

func (dls *Downloaders) downloaderMatchWindowLocked() int64 {
	window := int64(downloaderWindow)
	if half := dls.chunkSize / matchWindowChunkDivisor; half > window {
		window = half
	}
	return window
}

func (dls *Downloaders) findDownloaderForPosLocked(pos int64) *downloader {
	window := dls.downloaderMatchWindowLocked()
	for _, dl := range dls.dls {
		start, offset := dl.getRange()
		if pos >= start && pos < offset+window {
			return dl
		}
	}
	return nil
}

// kickExistingDownloaderLocked kicks a nearby downloader to prevent idle timeout.
// Caller must hold dls.mu.
func (dls *Downloaders) kickExistingDownloaderLocked(run *readRun, pos int64) {
	dl := dls.findDownloaderForPosLocked(pos)
	if dl == nil {
		return
	}
	_, offset := dl.getRange()
	dl.setMaxOffset(offset) // kick without extending
	dl.followLocked(run)
}

// newDownloaderLocked creates and starts a new downloader.
func (dls *Downloaders) newDownloaderLocked(run *readRun, r ranges.Range, targetEnd int64, priority bool) error {
	baseChunk := dls.chunkSize
	if baseChunk <= 0 {
		baseChunk = defaultChunkSize
	}
	// Priority downloaders use a small fixed chunk so the latency-sensitive
	// bytes return quickly and the NNTP connection is freed for other reads.
	if priority && baseChunk > probeChunkSize {
		baseChunk = probeChunkSize
	}

	// Each downloader gets its own context derived from the Downloaders context.
	// stop() cancels dlCtx, which interrupts any in-flight stream call
	// without having to cancel the shared dls.ctx.
	dlCtx, dlCancel := context.WithCancel(dls.ctx)
	readAhead := &reader.ReadAhead{}
	readAhead.Set(run.end, targetEnd, run.rate)
	urgency := reader.NewReadAheadPriority()
	urgency.SetWaiting(dls.waiterReadLimitLocked(r.Pos) > 0)

	dl := &downloader{
		dls:              dls,
		quit:             make(chan struct{}),
		kick:             make(chan struct{}, 1),
		ctx:              reader.WithPriority(reader.WithReadAhead(dlCtx, readAhead), urgency),
		cancel:           dlCancel,
		readAhead:        readAhead,
		urgency:          urgency,
		start:            r.Pos,
		offset:           r.Pos,
		maxOffset:        targetEnd,
		baseChunkSize:    baseChunk,
		currentChunkSize: baseChunk,
		priority:         priority,
	}

	dls.dls = append(dls.dls, dl)

	// Track active download count
	dls.item.cache.activeDownloads.Add(1)

	dl.wg.Go(func() {
		defer dls.item.cache.activeDownloads.Add(-1)
		defer dlCancel() // always release the per-downloader context
		n, err := dl.run()
		dls.finishDownloader(dl, n, err)
	})

	return nil
}

// finishDownloader atomically publishes dl's exit, records its outcome, fails
// any waiters whose recovery it exhausted, and kicks remaining waiters inside
// one dls.mu critical section so a concurrent kickWaiters cannot observe dl as
// closed and spawn a replacement before affected waiters are settled. The
// underlying stream session is closed after unlocking dls.mu.
func (dls *Downloaders) finishDownloader(dl *downloader, n int64, err error) {
	dls.mu.Lock()
	session := dl.markClosed()
	dls.removeClosed()
	// Only count real errors. If dl.ctx was canceled (intentional stop/close),
	// the error is not a network/server failure and must not trip the circuit breaker.
	if dl.ctx.Err() == nil {
		dls.countErrorsLocked(n, err)
		if library.RecoverySpent(err) {
			dls.failServedWaitersLocked(dl, err)
		}
	}
	dls.kickWaitersLocked()
	dls.mu.Unlock()
	if session != nil {
		_ = session.Close()
	}
}

// failServedWaitersLocked fails the parked reads dl was serving once its stream
// has spent its recovery budget. Spawning a fresh downloader for them would
// start a second full recovery cycle behind the first and multiply the attempts
// past the FUSE read deadline; the reader gets the real cause now, and its next
// read starts afresh. Reads another live downloader serves keep waiting.
// Caller must hold dls.mu and have already removed closed downloaders.
func (dls *Downloaders) failServedWaitersLocked(dl *downloader, err error) {
	start, off := dl.getRange()
	window := dls.downloaderMatchWindowLocked()
	fileSize := dls.item.info.Size
	kept := dls.waiters[:0]
	failed := 0
	for _, w := range dls.waiters {
		missing := dls.item.FindMissing(w.r.Clip(fileSize))
		if missing.IsEmpty() {
			kept = append(kept, w)
			continue
		}
		pos := missing.Pos
		served := pos >= start && pos < off+window
		if !served || dls.findDownloaderForPosLocked(pos) != nil {
			kept = append(kept, w)
			continue
		}
		w.errChan <- err
		failed++
	}
	clear(dls.waiters[len(kept):])
	dls.waiters = kept
	if failed > 0 {
		dls.waiterCount.Add(-int32(failed))
	}
	dls.recomputeMinWaiterEndLocked()
}

// removeClosed removes closed downloaders from the list.
func (dls *Downloaders) removeClosed() {
	newDls := dls.dls[:0]
	for _, dl := range dls.dls {
		if !dl.isClosed() {
			newDls = append(newDls, dl)
		}
	}
	dls.dls = newDls
}

// countErrors tracks errors and resets on success.
// Context cancellation (intentional stop/close) is never counted — it must not
// trip the circuit breaker, because the downloader was halted on purpose.
func (dls *Downloaders) countErrors(n int64, err error) {
	dls.mu.Lock()
	defer dls.mu.Unlock()
	dls.countErrorsLocked(n, err)
}

func (dls *Downloaders) countErrorsLocked(n int64, err error) {
	if err == nil && n > 0 {
		dls.errorCount = 0
		dls.lastErr = nil
		// Success resets circuit breaker
		dls.resetCircuitLocked()
		return
	}
	if err != nil {
		// Intentional stop/shutdown — not a real failure.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		dls.errorCount++
		dls.lastErr = err
		if !customerror.IsSilentError(err) {
			dls.item.logger.Debug().Err(err).Int("count", dls.errorCount).Msg("download error")
		}
		// Only a genuinely permanent provider failure (article missing, auth,
		// payment/permission) fast-trips the breaker — retrying those 10× is
		// pointless. Transient/ambiguous errors (timeout, stall, "stream
		// produced no data", "exhausted retries") only increment, so the
		// breaker requires SUSTAINED failure. This is what stops one bad
		// moment under load from locking a file out of every ffprobe.
		if nntp.IsArticleNotFoundError(err) || customerror.IsPermanentError(err) || errors.Is(err, syscall.ENOSPC) {
			dls.errorCount = maxErrorCount
		}
		// Trip circuit breaker when max errors reached
		if dls.errorCount >= maxErrorCount {
			dls.openCircuitLocked()
		}
	}
}

// kickWaiters checks all waiters and fulfills completed ones.
// errDownloadsFailing fails waiters once downloading has given up and no
// specific error was recorded.
var errDownloadsFailing = errors.New("downloads failing: circuit breaker open")

// failureLocked is the error that fails waiters once downloading has given
// up. It is never nil: a waiter takes nil to mean its range is ready. Caller
// must hold dls.mu.
func (dls *Downloaders) failureLocked() error {
	if dls.lastErr != nil {
		return dls.lastErr
	}
	return errDownloadsFailing
}

func (dls *Downloaders) kickWaiters() {
	dls.mu.Lock()
	defer dls.mu.Unlock()
	dls.kickWaitersLocked()
}

func (dls *Downloaders) kickWaitersLocked() {
	if len(dls.waiters) == 0 {
		return
	}

	dls.removeClosed()
	breakerTripped := dls.circuitOpen.Load() || dls.errorCount >= maxErrorCount
	remaining := dls.settleWaitersLocked(breakerTripped)

	// Spawn at most one missing downloader per kick. Re-ensuring for every
	// waiter can create duplicate stream calls for the same range under load.
	if len(remaining) == 0 || breakerTripped {
		return
	}

	// If the shared context is already canceled, fail all remaining waiters
	// immediately instead of spawning downloaders that exit instantly and
	// call kickWaiters() again — that creates a CPU-spinning goroutine loop.
	if dls.ctx.Err() != nil {
		ctxErr := dls.ctx.Err()
		for _, w := range remaining {
			w.errChan <- ctxErr
		}
		clear(remaining)
		dls.waiters = remaining[:0]
		dls.waiterCount.Store(0)
		dls.recomputeMinWaiterEndLocked()
		return
	}

	dls.spawnMissingDownloaderLocked(remaining)
}

func (dls *Downloaders) settleWaitersLocked(breakerTripped bool) []waiter {
	fulfilled := 0
	remaining := dls.waiters[:0]
	fileSize := dls.item.info.Size
	for _, w := range dls.waiters {
		r := w.r.Clip(fileSize)
		switch {
		case dls.item.HasRange(r):
			w.errChan <- nil // Fulfilled!
			fulfilled++
		case breakerTripped:
			// Circuit is open or max errors reached - fail unserved waiters
			// without creating new downloaders, while keeping waiters whose
			// first missing byte is actively served by another live downloader.
			missing := dls.item.FindMissing(r)
			if !missing.IsEmpty() && dls.findDownloaderForPosLocked(missing.Pos) != nil {
				remaining = append(remaining, w)
			} else {
				w.errChan <- dls.failureLocked()
				fulfilled++
			}
		default:
			remaining = append(remaining, w)
		}
	}
	clear(dls.waiters[len(remaining):])
	dls.waiters = remaining
	if fulfilled > 0 {
		dls.waiterCount.Add(-int32(fulfilled))
	}
	dls.recomputeMinWaiterEndLocked()
	return remaining
}

func (dls *Downloaders) spawnMissingDownloaderLocked(remaining []waiter) {
	for _, w := range remaining {
		run := cmp.Or(w.run, dls.run)
		var missing ranges.Range
		if w.priority {
			missing = dls.item.FindMissing(w.r)
		} else {
			missing = dls.extendAndFindMissingRangeLocked(run, w.r)
		}
		if missing.IsEmpty() || dls.findDownloaderForPosLocked(missing.Pos) != nil {
			continue
		}
		_ = dls.ensureDownloaderLocked(run, w.r, w.priority)
		break
	}
}

// Close stops all downloaders and returns unfulfilled waiters with error.
func (dls *Downloaders) Close(inErr error) error {
	dls.mu.Lock()
	if dls.closed {
		dls.mu.Unlock()
		return nil
	}
	dls.closed = true
	dls.untrackStreamLocked()
	// An item can die with its breaker open (e.g. idle eviction after a bad
	// spell); release its slot in the cache-wide gauge or it leaks forever.
	dls.resetCircuitLocked()

	// Copy slice before unlocking to avoid races while waiting.
	dlsCopy := make([]*downloader, len(dls.dls))
	copy(dlsCopy, dls.dls)

	// Stop all downloaders
	for _, dl := range dlsCopy {
		dl.stop()
	}
	oldKickerDone := dls.kickerDone
	dls.mu.Unlock()

	// Cancel first so any blocked stream operation can exit promptly.
	dls.cancel()

	// Wait for downloaders to finish
	for _, dl := range dlsCopy {
		dl.wg.Wait()
	}

	// Wait for the kicker goroutine via its per-session sentinel.
	if oldKickerDone != nil {
		<-oldKickerDone
	}

	// Close remaining waiters
	dls.mu.Lock()
	for _, w := range dls.waiters {
		if inErr != nil {
			w.errChan <- inErr
		} else {
			w.errChan <- errors.New("downloaders closed")
		}
	}
	dls.waiterCount.Store(0)
	dls.waiters = nil
	dls.recomputeMinWaiterEndLocked()
	dls.dls = nil
	dls.mu.Unlock()

	return nil
}

// touchActivity updates the last activity timestamp.
func (dls *Downloaders) touchActivity() {
	dls.lastActivity.Store(time.Now().UnixNano())
}

// isCircuitOpen returns true if the circuit breaker is open and cooldown hasn't expired.
func (dls *Downloaders) isCircuitOpen() bool {
	if !dls.circuitOpen.Load() {
		return false
	}
	// Check if cooldown has expired using raw nanoseconds (no allocation)
	openedAt := dls.circuitOpenAt.Load()
	if openedAt == 0 {
		return false
	}
	if time.Now().UnixNano()-openedAt >= int64(circuitCooldownDuration) {
		// Cooldown expired - reset circuit and clear error budget. Go through
		// resetCircuitLocked so the cache-wide circuit_breakers gauge is
		// decremented — the previous inline reset skipped that, leaking +1
		// into the gauge on every cooldown expiry.
		dls.mu.Lock()
		openedAt = dls.circuitOpenAt.Load()
		if openedAt != 0 && time.Now().UnixNano()-openedAt >= int64(circuitCooldownDuration) {
			dls.resetCircuitLocked()
			dls.errorCount = 0
			dls.lastErr = nil
		}
		dls.mu.Unlock()
		return false
	}
	return true
}

// openCircuitLocked trips the circuit breaker. Caller must hold dls.mu.
func (dls *Downloaders) openCircuitLocked() {
	if dls.circuitOpen.Load() {
		return // Already open
	}
	// The one line a failing file logs at info: reads it serves fail until
	// the cooldown ends, and the per-error lines above are debug.
	dls.item.logger.Warn().Err(dls.lastErr).Msg("DFS reads failing; pausing downloads for this file")
	dls.circuitOpen.Store(true)
	dls.circuitOpenAt.Store(time.Now().UnixNano())
	dls.item.cache.circuitBreakers.Add(1)
}

// resetCircuitLocked resets the circuit breaker after successful download. Caller must hold dls.mu.
func (dls *Downloaders) resetCircuitLocked() {
	if !dls.circuitOpen.Load() {
		return // Already closed
	}
	dls.circuitOpen.Store(false)
	dls.circuitOpenAt.Store(0)
	dls.item.cache.circuitBreakers.Add(-1)
}

// checkIdleTimeout returns true if idle timeout has been reached and stops all downloaders.
func (dls *Downloaders) checkIdleTimeout() bool {
	dls.mu.Lock()

	// Don't timeout if already closed; a StopAll in progress waits for this
	// kicker to exit.
	if dls.closed || dls.stopping {
		dls.mu.Unlock()
		return true
	}

	// Don't timeout if there are active waiters
	if len(dls.waiters) > 0 {
		dls.mu.Unlock()
		return false
	}

	// Check idle timeout
	lastActivity := dls.lastActivity.Load()
	if lastActivity == 0 || time.Since(time.Unix(0, lastActivity)) < idleTimeout {
		dls.mu.Unlock()
		return false
	}

	// Idle timeout reached - stop all downloaders. Like StopAll, mark the
	// session stopping until they have exited: one may still be finishing a
	// read, and must neither overlap a new session nor record its error
	// into the budget reset below.
	dls.stopping = true
	stopped := dls.dls
	for _, dl := range stopped {
		dl.stop()
	}
	dls.dls = nil
	dls.untrackStreamLocked()
	dls.mu.Unlock()

	for _, dl := range stopped {
		dl.wg.Wait()
	}

	dls.mu.Lock()
	defer dls.mu.Unlock()
	dls.idle = true
	// Reset error budget so the next session starts fresh.
	// Errors from the previous session must not carry into a resumed session —
	// that would shrink the error budget and could immediately trip the circuit
	// breaker the next time the user starts playback.
	dls.errorCount = 0
	dls.lastErr = nil
	dls.resetCircuitLocked()
	dls.stopping = false
	dls.stopCondLocked().Broadcast() // wake Downloads parked on the teardown
	return true
}

// StopAll stops all active downloaders but keeps the Downloaders struct alive
// for potential reuse. This is called when all file handles are closed.
func (dls *Downloaders) StopAll() {
	dls.mu.Lock()
	if dls.closed || dls.stopping {
		// Another StopAll() is already tearing this session down, or we are
		// already closed. Either way there is nothing left for us to do.
		dls.mu.Unlock()
		return
	}
	dls.stopping = true
	dls.untrackStreamLocked()

	// Copy slice before unlocking to avoid race during Wait
	dlsCopy := make([]*downloader, len(dls.dls))
	copy(dlsCopy, dls.dls)
	waitersCopy := make([]waiter, len(dls.waiters))
	copy(waitersCopy, dls.waiters)
	dls.waiters = nil
	dls.waiterCount.Store(0)
	dls.recomputeMinWaiterEndLocked()

	// Stop all downloaders
	for _, dl := range dlsCopy {
		dl.stop()
	}
	dls.dls = nil
	dls.idle = true
	oldCancel := dls.cancel
	oldKickerDone := dls.kickerDone
	dls.mu.Unlock()

	// Cancel active context so in-flight Stream calls can be interrupted.
	oldCancel()

	// Unblock any pending readers waiting on ranges from old downloaders.
	for _, w := range waitersCopy {
		w.errChan <- errors.New("downloaders stopped")
	}

	// Wait for them to finish (using copy, safe to iterate without lock)
	for _, dl := range dlsCopy {
		dl.wg.Wait()
	}
	// Wait for the kicker goroutine to exit using its per-session sentinel.
	// Each startKicker() allocates a fresh channel, so this never observes a
	// channel that a future kicker has reused.
	if oldKickerDone != nil {
		<-oldKickerDone
	}

	dls.mu.Lock()
	if !dls.closed {
		dls.ctx, dls.cancel = context.WithCancel(dls.parentCtx)
		// Reset error budget for the next session. Accumulated errors from
		// the current session must not poison resumed playback.
		dls.errorCount = 0
		dls.lastErr = nil
		dls.resetCircuitLocked()
	}
	dls.stopping = false
	dls.stopCondLocked().Broadcast() // wake Downloads parked on the teardown
	dls.mu.Unlock()
}

// stopCondLocked lazily initializes the teardown condition variable. Caller
// must hold dls.mu.
func (dls *Downloaders) stopCondLocked() *sync.Cond {
	if dls.stopCond == nil {
		dls.stopCond = sync.NewCond(&dls.mu)
	}
	return dls.stopCond
}

// restartKickerIfIdleLocked starts a fresh kicker when the session went idle.
// Caller must hold dls.mu. idle is only set by the kicker's own idle exit or
// by StopAll (which waits the kicker out), so an idle session's kicker is gone
// or returning without touching shared state — start a new one unconditionally.
// Probing the old kickerDone instead raced the exiting kicker's deferred
// close: seen still open, no kicker was started and waiters lost their
// safety-net ticker. Refuses while closed or mid-teardown, which would race
// StopAll()/Close() waiting on the previous kicker's exit sentinel.
func (dls *Downloaders) restartKickerIfIdleLocked() {
	if !dls.idle || dls.closed || dls.stopping {
		return
	}
	dls.idle = false
	dls.startKicker()
}

func (dls *Downloaders) currentKickerInterval() time.Duration {
	if dls.waiterCount.Load() > 0 {
		return activeWaiterKickerInterval
	}
	return kickerInterval
}

// startKicker starts a background safety-net goroutine that periodically checks
// waiters and handles idle timeout. The primary notification path is direct
// kickWaiters() calls from cacheWriter.Write(); this ticker is only a fallback.
//
// A group that no longer runs refuses the kicker. The session then has no
// kicker to wait for, so its sentinel is already closed and it stays idle.
// The caller holds dls.mu, or has not shared dls yet.
func (dls *Downloaders) startKicker() {
	ctx := dls.ctx
	done := make(chan struct{})
	dls.kickerDone = done
	err := dls.group.Go("kicker", func(_ context.Context) error {
		defer close(done)

		interval := dls.currentKickerInterval()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				// Adjust cadence if waiter presence changed since last tick.
				if next := dls.currentKickerInterval(); next != interval {
					interval = next
					ticker.Reset(next)
				}
				dls.kickWaiters()
				if dls.checkIdleTimeout() {
					return nil
				}
			case <-ctx.Done():
				return nil
			}
		}
	})
	if err != nil {
		close(done)
		dls.idle = true
	}
}

// downloader methods

// run is the main download loop. It returns the bytes written and the error
// that ended it.
func (dl *downloader) run() (int64, error) {
	var totalBytes int64
	for {
		// Single lock to get all state
		st := dl.getState()
		start, targetEnd, chunkSize, fileSize := st.start, st.targetEnd, st.chunkSize, st.fileSize
		if st.stopped || start >= fileSize {
			return totalBytes, nil
		}

		// Nothing to do - wait for more work or timeout
		if start >= targetEnd {
			if !dl.waitForWork() {
				return totalBytes, nil
			}
			continue
		}

		// Clamp to targetEnd so adaptive chunk growth cannot overshoot the
		// readahead window; sequential readers keep extending maxOffset, so
		// the clamp never parks the downloader early.
		chunkEnd := min(start+chunkSize, targetEnd, fileSize)

		// Ensure we're downloading something meaningful
		if chunkEnd <= start {
			continue
		}

		// Download with retry
		written, chunkErr := dl.downloadChunkWithRetry(start, chunkEnd)
		totalBytes += written

		if chunkErr != nil {
			if errors.Is(chunkErr, io.EOF) {
				return totalBytes, nil
			}
			if dl.ctx.Err() != nil {
				return totalBytes, dl.ctx.Err()
			}
			return totalBytes, chunkErr
		}
	}
}

// downloaderState is a consistent snapshot of a downloader's progress.
type downloaderState struct {
	start, targetEnd, chunkSize, fileSize int64
	stopped                               bool
}

// getState returns current download state with single lock acquisition.
func (dl *downloader) getState() downloaderState {
	dl.mu.Lock()
	defer dl.mu.Unlock()

	chunkSize := dl.currentChunkSize
	if chunkSize <= 0 {
		chunkSize = dl.baseChunkSize
		if chunkSize <= 0 {
			chunkSize = defaultChunkSize
		}
	}

	fileSize := dl.dls.item.info.Size
	return downloaderState{
		start:     dl.offset,
		targetEnd: min(dl.maxOffset, fileSize),
		chunkSize: chunkSize,
		fileSize:  fileSize,
		stopped:   dl.stopped,
	}
}

// waitForWork blocks until new work arrives or timeout.
func (dl *downloader) waitForWork() bool {
	if dl.idleTimer == nil {
		dl.idleTimer = time.NewTimer(maxDownloaderIdleTime)
	} else {
		if !dl.idleTimer.Stop() {
			select {
			case <-dl.idleTimer.C:
			default:
			}
		}
		dl.idleTimer.Reset(maxDownloaderIdleTime)
	}
	select {
	case <-dl.quit:
		return false
	case <-dl.kick:
		return true
	case <-dl.idleTimer.C:
		return false
	}
}

// downloadChunkWithRetry downloads a chunk with retry logic.
func (dl *downloader) downloadChunkWithRetry(start, end int64) (int64, error) {
	attempts := dl.retryAttempts()
	chunkLen := end - start
	delay := config.DefaultRetryDelay
	maxDelay := config.DefaultRetryDelayMax

	// attempts >= 1 always (retryAttempts floors at 3), so the "last attempt
	// failed" return inside the loop is the guaranteed exit on failure.
	for attempt := 1; ; attempt++ {
		written, err := dl.streamChunk(start, end)

		if err == nil {
			dl.adjustChunkSize(chunkLen, written, true)
			return written, nil
		}

		dl.adjustChunkSize(chunkLen, written, false)

		// Non-retriable conditions
		if errors.Is(err, io.EOF) {
			return written, err
		}
		if dl.ctx.Err() != nil {
			return written, dl.ctx.Err()
		}
		if !customerror.IsRetriableError(err) {
			return written, err
		}
		// The session already retried, rotated the link and gave up; another
		// round here would multiply its attempts, not add to them.
		if library.RecoverySpent(err) {
			return written, err
		}

		// Last attempt failed
		if attempt == attempts {
			return written, err
		}

		// Log and backoff
		if !customerror.IsSilentError(err) {
			dl.dls.item.logger.Debug().
				Err(err).
				Int("attempt", attempt).
				Msg("stream error, retrying")
		}

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-dl.ctx.Done():
			timer.Stop()
			return written, dl.ctx.Err()
		}

		// Exponential backoff
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}

// getRange returns the current download range: its start and the offset
// downloaded up to.
func (dl *downloader) getRange() (int64, int64) {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	return dl.start, dl.offset
}

// ensureSession lazily opens the downloader's session. It is untracked because
// Downloaders keeps one active-stream registration for the shared file (see
// ensureStreamTracked), and it declares DFS as the rewind owner so an NZB is
// not staged through a second persistent cache underneath this one.
func (dl *downloader) ensureSession() (library.StreamReader, error) {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	if dl.stopped {
		return nil, io.EOF
	}
	if dl.session != nil {
		return dl.session, nil
	}
	s, err := dl.dls.backend.OpenStreamUntrackedForCache(dl.ctx, dl.dls.item.entry, dl.dls.item.filename, dl.offset)
	if err != nil {
		return nil, err
	}
	dl.session = s
	if reporter, ok := s.(library.FailureReporter); ok {
		dl.failures.Store(&reporter)
	}
	return s, nil
}

// lastFailure is the failure the downloader's stream is recovering from, if
// the stream can tell. It never takes dl.mu.
func (dl *downloader) lastFailure() error {
	if reporter := dl.failures.Load(); reporter != nil {
		return (*reporter).LastFailure()
	}
	return nil
}

func (dl *downloader) streamChunk(start, end int64) (int64, error) {
	dl.mu.Lock()
	if dl.stopped {
		dl.mu.Unlock()
		return 0, io.EOF
	}
	dl.mu.Unlock()

	// Check if this range is already cached BEFORE calling the streaming function.
	// This avoids expensive network/reader operations for already-present data.
	requestedRange := ranges.Range{Pos: start, Size: end - start}
	missingRange := dl.dls.item.FindMissing(requestedRange)
	if missingRange.Size <= 0 {
		// All data already present - just advance offset and return
		dl.mu.Lock()
		dl.offset = end
		dl.mu.Unlock()
		return 0, nil
	}

	// Stream the missing portion
	// Advance offset to skip already-cached data before the missing range
	if missingRange.Pos > start {
		dl.mu.Lock()
		dl.offset = missingRange.Pos
		dl.mu.Unlock()
	}

	writer := &cacheWriter{
		dl:       dl,
		item:     dl.dls.item,
		offset:   missingRange.Pos,
		ackStart: missingRange.Pos,
	}

	// Pull the missing bytes from the downloader's long-lived session. The
	// session owns connection reuse, in-place link refresh, and stall/resume
	// recovery (its own watchdog cancels a wedged read and reconnects), so
	// this call replaces both the old per-chunk stream and the
	// no-progress watchdog that used to wrap it. dl.ctx cancellation (stop)
	// propagates into the session and unblocks any in-flight read.
	stream, err := dl.ensureSession()
	if err != nil {
		return 0, dl.preferCtxErr(err)
	}
	// Only NZB sources own disposable decoded extents. Avoid putting even a
	// no-op acknowledgement/mutex on the HTTP/debrid hot path.
	if dl.dls.item.entry != nil && dl.dls.item.entry.IsNZB() {
		if acknowledger, ok := stream.(library.CacheRangeAcknowledger); ok {
			writer.acknowledge = acknowledger.AcknowledgeCachedRange
		}
	}
	if _, seekErr := stream.Seek(missingRange.Pos, io.SeekStart); seekErr != nil {
		return writer.written, dl.preferCtxErr(seekErr)
	}

	// Batch to one DFS block in the background. While a reader is parked, cap
	// the source Read itself at that reader's remaining range before publishing
	// it. Checking only after Read is too late for Usenet: ReadAtContext waits
	// for every segment covering the supplied slice.
	err = copyBatched(writer, stream, missingRange.Size, dl.batchBuf(missingRange.Size), func() int64 {
		return dl.nextReadLimit(writer.offset)
	})
	// io.EOF is successful only when the session delivered the whole missing
	// range, or when cacheWriter deliberately stopped after skipping cached
	// data. Treat an earlier source EOF as truncated input. Previously it was
	// cleared here and then reported as the generic "stream produced no data",
	// which hid the real condition and emitted one debug line per scanned file.
	if errors.Is(err, io.EOF) {
		err = dl.classifyEOF(writer.offset, missingRange)
	}
	if err != nil {
		return writer.written, dl.preferCtxErr(err)
	}

	// Ensure we made progress (either written data or skipped existing data).
	// If offset hasn't moved, re-check whether a concurrent downloader filled
	// this range while we were streaming. Under high load (ffprobe + import
	// scan + prefetch all touching the same file) overlapping downloaders are
	// common; the range being present now is a benign race, NOT a failure —
	// treating it as one used to trip the circuit breaker and lock the file
	// out for minutes.
	if writer.offset == missingRange.Pos {
		if dl.dls.item.FindMissing(requestedRange).Size <= 0 {
			dl.mu.Lock()
			dl.offset = end
			dl.mu.Unlock()
			return writer.written, nil
		}
		return writer.written, errors.New("stream produced no data")
	}

	// Final kick to notify waiters of any remaining data
	if writer.written > 0 {
		dl.dls.kickWaiters()
	}

	return writer.written, nil
}

// preferCtxErr reports the downloader's own cancellation over err: once
// stop() cancels dl.ctx, whatever the stream returned is a symptom of that.
func (dl *downloader) preferCtxErr(err error) error {
	if ctxErr := dl.ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

// classifyEOF decides what a source EOF at offset means for the missing
// range: success when the range is complete or the writer stopped on purpose
// (skipping cached data), truncated input otherwise.
func (dl *downloader) classifyEOF(offset int64, missing ranges.Range) error {
	dl.mu.Lock()
	stopped := dl.stopped
	dl.mu.Unlock()
	if stopped || offset >= missing.End() {
		return nil
	}
	return fmt.Errorf(
		"stream ended at offset %d before requested range %d-%d: %w",
		offset,
		missing.Pos,
		missing.End(),
		io.ErrUnexpectedEOF,
	)
}

// setMaxOffset extends the download range. Caller must hold dls.mu.
func (dl *downloader) setMaxOffset(target int64) {
	dl.mu.Lock()
	advanced := target > dl.maxOffset
	if advanced {
		dl.maxOffset = target
	}
	dl.mu.Unlock()

	// A no-advance call is just a keepalive; rate-limit those kicks so
	// cached reads don't wake the downloader each time. One per second still
	// beats the idle timeout by a wide margin.
	if !advanced {
		now := time.Now().UnixNano()
		last := dl.lastKickNano.Load()
		if now-last < int64(time.Second) || !dl.lastKickNano.CompareAndSwap(last, now) {
			return
		}
	}
	select {
	case dl.kick <- struct{}{}:
	default:
	}
}

func (dl *downloader) followLocked(run *readRun) {
	if dl.readAhead == nil {
		return
	}
	dl.mu.Lock()
	end := dl.maxOffset
	dl.mu.Unlock()
	dl.readAhead.Set(run.end, end, run.rate)
}

func (dl *downloader) nextReadLimit(off int64) int64 {
	if dl.dls.waiterCount.Load() <= 0 && !dl.urgency.Waiting() {
		return 0
	}
	dl.dls.mu.Lock()
	defer dl.dls.mu.Unlock()
	limit := dl.dls.waiterReadLimitLocked(off)
	dl.urgency.SetWaiting(limit > 0)
	return limit
}

func (dl *downloader) adjustChunkSize(chunkLen, _ int64, success bool) {
	dl.mu.Lock()
	defer dl.mu.Unlock()

	// Only reset on actual failure, not on partial writes due to pre-cached data
	// If success is false, it means the stream itself failed
	if !success {
		dl.currentChunkSize = dl.baseChunkSize
		return
	}

	// If no data needed to be written (all cached), don't change chunk size
	if chunkLen <= 0 {
		return
	}

	// Priority downloaders stay small on purpose — never ramp them up, or a
	// probe stream would start hogging a connection like a bulk download.
	if dl.priority {
		dl.currentChunkSize = dl.baseChunkSize
		return
	}

	// Double chunk size on successful download to quickly ramp up on good connections,
	// but cap at maxChunkSizeMultiplier × base to avoid oversized HTTP range requests on seeks.
	next := dl.currentChunkSize * chunkGrowthFactor
	if maxChunk := dl.baseChunkSize * maxChunkSizeMultiplier; next > maxChunk {
		next = maxChunk
	}
	if next <= 0 {
		next = dl.baseChunkSize
	}
	dl.currentChunkSize = next
}

// stop signals the downloader to stop and cancels its context so any
// in-flight stream call is interrupted promptly.
func (dl *downloader) stop() {
	dl.mu.Lock()
	if !dl.stopped {
		dl.stopped = true
		close(dl.quit)
	}
	session := dl.session
	dl.session = nil
	dl.mu.Unlock()
	dl.cancel() // interrupt an in-flight session read
	if session != nil {
		_ = session.Close()
	}
}

// markClosed marks the downloader closed and detaches its stream session for
// the caller to close outside dls.mu.
func (dl *downloader) markClosed() library.StreamReader {
	dl.mu.Lock()
	dl.closed = true
	session := dl.session
	dl.session = nil
	dl.mu.Unlock()
	dl.copyBuf = nil
	return session
}

// isClosed returns true if downloader is closed.
func (dl *downloader) isClosed() bool {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	return dl.closed
}

func (dl *downloader) retryAttempts() int {
	if dl.dls.retries <= 0 {
		return defaultRetries
	}
	return dl.dls.retries
}

// cacheWriter writes streamed body bytes straight through to the cache item.
//
// copyBatched handles only transport batching: up to one 1 MiB DFS block when
// nobody is waiting, or the exact waiter frontier on a latency-sensitive read.
// Once Write is called, cacheWriter publishes immediately. The buffer beneath
// it owns block storage, persistence, and disk-write coalescing.
type cacheWriter struct {
	dl          *downloader
	item        *CacheItem
	offset      int64 // next write offset; advances with Write
	written     int64
	ackStart    int64
	acknowledge func(off, length int64)
	// onProgress is called whenever bytes are consumed from the stream.
	onProgress func(int)
}

func (w *cacheWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// Stop writing to disk once the cache is over budget. Returning ENOSPC
	// fast-trips the circuit breaker so the downloader stops immediately and
	// the waiter is unblocked — the next GetFile call will create a
	// DirectStreamFile instead of reusing this item.
	if w.item.cache.IsOverBudget() {
		return 0, syscall.ENOSPC
	}
	n, skipped, err := w.item.WriteAtNoOverwrite(p, w.offset)
	if err != nil {
		return n, err
	}
	if n > 0 && w.onProgress != nil {
		w.onProgress(n)
	}

	w.dl.mu.Lock()
	if skipped == n {
		w.dl.skipped += int64(skipped)
	} else {
		w.dl.skipped = 0
	}
	w.dl.offset += int64(n)
	if w.dl.skipped > maxSkipBytes {
		w.dl.stopped = true
		w.dl.mu.Unlock()
		return n, io.EOF
	}
	w.dl.mu.Unlock()

	w.offset += int64(n)
	actuallyWritten := int64(n - skipped)
	w.written += actuallyWritten
	if w.acknowledge != nil {
		// The cumulative interval makes segments split across 1 MiB DFS
		// batches releasable once their final bytes have been published.
		w.acknowledge(w.ackStart, w.offset-w.ackStart)
	}

	if actuallyWritten > 0 {
		w.dl.dls.item.cache.AddDownloadedBytes(actuallyWritten)
		// No waiter can be satisfiable by this downloader before its
		// frontier crosses the lowest waiting range-end; other fills are
		// rescued by the active-waiter ticker.
		if w.offset >= w.dl.dls.minWaiterEnd.Load() {
			w.dl.dls.kickWaiters()
		}
	}
	return n, nil
}
