package reader

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	appconfig "github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
)

// SegmentFetcher deduplicates downloads and submits them to the shared scheduler.
type SegmentFetcher struct {
	client *nntp.Client
	cache  *SegmentCache
	config Config
	logger zerolog.Logger
	stats  *Stats

	// Request deduplication: inFlight holds the segments a prefetch batch has
	// claimed, demand the ones a waiting read asked for.
	inFlight   map[int]*fetchPromise
	demand     map[int]*demandFetch
	inFlightMu sync.Mutex

	// Background prefetch
	scheduler      *FetchScheduler
	queue          *prefetchQueue
	prefetchQueued []atomic.Uint64 // one deduplication bit per segment
	prefetchMu     sync.Mutex
	queues         []*prefetchQueue
	queuesClosed   bool
	prefetchCtx    context.Context
	prefetchCancel context.CancelFunc

	// Lifecycle: g is the fetcher's group. Its owner stops it, which cancels
	// ctx and waits for the closures running under its leases.
	g   *task.Group
	ctx context.Context

	// afterMarkFetchingHook runs after a fetch wins the Empty -> Fetching
	// claim. Nil in production; tests set it before any fetch starts.
	afterMarkFetchingHook func()
}

type prefetchClaim struct {
	segIdx  int
	promise *fetchPromise
}

// NewSegmentFetcher creates a segment fetcher whose work is owned by g. The
// fetcher's context is g's; stopping g cancels it and waits for the closures
// running under its leases. config.Scheduler is required.
func NewSegmentFetcher(
	g *task.Group,
	client *nntp.Client,
	cache *SegmentCache,
	config Config,
	stats *Stats,
	logger zerolog.Logger,
) *SegmentFetcher {
	config.BodyPipelineDepth = appconfig.NormalizeBodyPipelineDepth(config.BodyPipelineDepth)

	prefetchCtx, prefetchCancel := context.WithCancel(g.Context())
	sf := &SegmentFetcher{
		client:   client,
		cache:    cache,
		config:   config,
		logger:   logger.With().Str("component", "fetcher").Logger(),
		stats:    stats,
		inFlight: make(map[int]*fetchPromise),
		demand:   make(map[int]*demandFetch),
		// A packed bitmap avoids per-segment goroutines and large bool arrays.
		prefetchQueued: make([]atomic.Uint64, (cache.SegmentCount()+bitsPerWord-1)/bitsPerWord),
		scheduler:      config.Scheduler,
		g:              g,
		ctx:            g.Context(),
		prefetchCtx:    prefetchCtx,
		prefetchCancel: prefetchCancel,
	}
	sf.queue = sf.newQueue(func(segIdx int) time.Duration { return sf.lead(segIdx, 0, 0) })
	if err := g.Go("prefetch-queues", sf.closeQueuesWhenStopped); err != nil {
		sf.closeQueues()
	}
	return sf
}

func (sf *SegmentFetcher) closeQueuesWhenStopped(ctx context.Context) error {
	<-ctx.Done()
	sf.closeQueues()
	return nil
}

func (sf *SegmentFetcher) closeQueues() {
	sf.prefetchMu.Lock()
	queues := sf.queues
	sf.queues = nil
	sf.queuesClosed = true
	sf.prefetchMu.Unlock()
	for _, q := range queues {
		sf.scheduler.removeQueue(q)
	}
}

func (sf *SegmentFetcher) newQueue(lead func(segIdx int) time.Duration) *prefetchQueue {
	q := sf.scheduler.newQueue(lead)
	sf.prefetchMu.Lock()
	closed := sf.queuesClosed
	if !closed {
		sf.queues = append(sf.queues, q)
	}
	sf.prefetchMu.Unlock()
	if closed {
		sf.scheduler.removeQueue(q)
	}
	return q
}

func (sf *SegmentFetcher) removeQueue(q *prefetchQueue) {
	sf.prefetchMu.Lock()
	sf.queues = slices.DeleteFunc(sf.queues, func(open *prefetchQueue) bool { return open == q })
	sf.prefetchMu.Unlock()
	sf.scheduler.removeQueue(q)
}

const defaultConsumeRate = 2 << 20

func (sf *SegmentFetcher) lead(segIdx int, pos, rate int64) time.Duration {
	if pos <= 0 {
		pos = sf.cache.consumedFloor.Load()
	}
	if rate <= 0 {
		rate = sf.cache.consumeRate.Load()
	}
	if rate <= 0 {
		rate = defaultConsumeRate
	}
	ahead := max(sf.cache.SegmentOffset(segIdx)-pos, 0)
	return time.Duration(float64(ahead) / float64(rate) * float64(time.Second))
}

// Fetch downloads one segment for a waiting read and waits for it. Provider
// concurrency is shared across readers, so opening more files cannot multiply
// workers.
func (sf *SegmentFetcher) Fetch(ctx context.Context, segIdx int) error {
	return sf.require(ctx, segIdx, segIdx).wait(ctx)
}

func (sf *SegmentFetcher) submit(q *prefetchQueue, priority fetchPriority, seg int, run, drop func()) bool {
	return sf.scheduler.submit(q, priority, scheduledFetch{owner: sf.g, run: run, drop: drop, seg: seg})
}

// fetchDirect performs one fetch inside a scheduler worker.
func (sf *SegmentFetcher) fetchDirect(ctx context.Context, segIdx int, workload nntp.Workload) error {
	// Fast path: already cached, or wait until an extent eviction completes.
	for {
		switch sf.cache.GetState(segIdx) {
		case StateEvicting:
			if err := sf.cache.WaitForEvictionRelease(ctx, segIdx); err != nil {
				return err
			}
			// slot is Empty now; re-evaluate
		case StateOnDisk:
			return nil
		case StateFailed:
			return sf.cache.GetError(segIdx)
		case StateEmpty, StateFetching:
			return sf.doFetchAttempt(ctx, segIdx, workload, 0)
		}
	}
}

// doFetchRestarts bounds how many times a single fetch may restart because
// another party held the slot and then lost it (a cancelled fetch, or an
// eviction landing between the state check and the claim). Each restart does
// real work, so this only stops a pathological loop.
const doFetchRestarts = 4

func (sf *SegmentFetcher) doFetchAttempt(ctx context.Context, segIdx int, workload nntp.Workload, restarts int) error {
	if sf.cache.GetSegment(segIdx) == nil {
		return ErrSegmentNotFound
	}
	if restarts > doFetchRestarts {
		return fmt.Errorf("segment %d: slot contended after %d restarts", segIdx, restarts)
	}

	// Try to mark as fetching (atomic transition Empty -> Fetching)
	if !sf.cache.MarkFetching(segIdx) {
		return sf.awaitOtherFetch(ctx, segIdx, workload, restarts)
	}

	// A panic before the outcome below must not leave the slot claimed.
	claimed := true
	defer func() {
		if claimed {
			sf.cache.ReleaseFetching(segIdx)
		}
	}()
	if sf.afterMarkFetchingHook != nil {
		sf.afterMarkFetchingHook()
	}

	answer, err := sf.fetchArticle(ctx, segIdx, workload)
	claimed = false
	return sf.finishClaim(segIdx, answer, err)
}

func (sf *SegmentFetcher) fetchArticle(
	ctx context.Context,
	segIdx int,
	workload nntp.Workload,
) (nntp.Answer, error) {
	messageID := sf.cache.GetSegment(segIdx).MessageID
	return sf.client.ExecuteArticle(ctx, workload, func(conn *nntp.Connection) error {
		return sf.downloadSegment(ctx, conn, segIdx, messageID)
	})
}

func (sf *SegmentFetcher) finishClaim(segIdx int, answer nntp.Answer, err error) error {
	if err == nil {
		sf.stats.Downloads.Add(1)
		return nil
	}
	sf.stats.DownloadErrors.Add(1)
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		sf.cache.ReleaseFetching(segIdx)
		return err
	case sf.fillHole(segIdx, answer, err):
		return nil
	}
	off := sf.cache.SegmentOffset(segIdx)
	err = ArticleError(off, sf.cache.SegmentOffset(segIdx+1)-off, answer, err)
	if ProvenMissing(err) || nntp.IsYencDecodeError(err) {
		sf.cache.MarkFailed(segIdx, err)
	} else {
		sf.cache.ReleaseFetching(segIdx)
	}
	return err
}

// awaitOtherFetch handles a lost Empty->Fetching claim: the segment is
// cached, failed, or owned by another fetch or eviction.
func (sf *SegmentFetcher) awaitOtherFetch(ctx context.Context, segIdx int, workload nntp.Workload, restarts int) error {
	switch sf.cache.GetState(segIdx) {
	case StateOnDisk:
		return nil
	case StateFailed:
		return sf.cache.GetError(segIdx)
	case StateFetching:
		// Wait for the other fetcher. If it released the slot (cancel)
		// or the segment was dropped right after it landed, the wait
		// reports ErrSegmentEvicted rather than blocking on an event
		// that is no longer coming — retry the fetch ourselves.
		err := sf.cache.WaitForSegment(ctx, segIdx)
		if errors.Is(err, ErrSegmentEvicted) {
			return sf.doFetchAttempt(ctx, segIdx, workload, restarts+1)
		}
		return err
	case StateEvicting:
		if err := sf.cache.WaitForEvictionRelease(ctx, segIdx); err != nil {
			return err
		}
		return sf.doFetchAttempt(ctx, segIdx, workload, restarts+1)
	case StateEmpty:
		// Freed between the claim attempt and the state read; claim again.
	}
	return sf.doFetchAttempt(ctx, segIdx, workload, restarts+1)
}

// downloadSegment decodes one article on conn straight into the cache. A
// cancelled download closes the connection to unblock the read.
func (sf *SegmentFetcher) downloadSegment(
	ctx context.Context,
	conn *nntp.Connection,
	segIdx int,
	messageID string,
) error {
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancel()

	writer := sf.cache.StreamWriter(segIdx)
	if writer == nil {
		return ErrCacheClosed
	}

	var n int64
	var err error
	if sf.cache.memoryMode {
		var decoded []byte
		decoded, err = conn.DecodeBodyWithBuffer(messageID, writer)
		if err == nil && len(decoded) > 0 {
			n, err = writer.Adopt(decoded)
		}
	} else {
		n, err = conn.StreamBody(messageID, writer)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		writer.Discard()
		return ctxErr
	}
	if err != nil {
		writer.Discard()
		return err
	}
	if n == 0 {
		writer.Discard()
		return nntp.NewYencDecodeError(nntp.ErrNoDecodedData)
	}

	// Commit (updates cache state to StateOnDisk).
	writer.Finalize()
	return nil
}

func (sf *SegmentFetcher) markPrefetchQueued(segIdx int) bool {
	if segIdx < 0 || segIdx >= sf.cache.SegmentCount() {
		return false
	}
	word := &sf.prefetchQueued[segIdx/bitsPerWord]
	mask := uint64(1) << uint(segIdx%bitsPerWord)
	for {
		old := word.Load()
		if old&mask != 0 {
			return false
		}
		if word.CompareAndSwap(old, old|mask) {
			return true
		}
	}
}

func (sf *SegmentFetcher) clearPrefetchQueued(segIdx int) {
	if segIdx < 0 || segIdx >= sf.cache.SegmentCount() {
		return
	}
	word := &sf.prefetchQueued[segIdx/bitsPerWord]
	mask := uint64(1) << uint(segIdx%bitsPerWord)
	word.And(^mask)
}

// QueuePrefetch submits speculative work without creating a per-file worker.
func (sf *SegmentFetcher) QueuePrefetch(segIdx int) {
	sf.QueuePrefetchRange(segIdx, segIdx)
}

// QueuePrefetchRange queues multiple segments for prefetch.
func (sf *SegmentFetcher) QueuePrefetchRange(startSeg, endSeg int) {
	sf.queueSpeculativeRange(sf.queue, startSeg, endSeg, priorityPrefetch)
}

func (sf *SegmentFetcher) queueSpeculativeRange(q *prefetchQueue, startSeg, endSeg int, priority fetchPriority) {
	if priority == priorityProbe && sf.scheduler.workers <= 1 {
		return
	}
	singleCount := sf.streamBodyPipelineSingleCount(endSeg - startSeg + 1)
	for segIdx := startSeg; segIdx < startSeg+singleCount; segIdx++ {
		sf.queueSpeculativeBatch(q, segIdx, segIdx, priority)
	}
	depth := sf.config.BodyPipelineDepth
	for start := startSeg + singleCount; start <= endSeg; start += depth {
		sf.queueSpeculativeBatch(q, start, min(start+depth-1, endSeg), priority)
	}
}

func (sf *SegmentFetcher) streamBodyPipelineSingleCount(segmentCount int) int {
	depth := sf.config.BodyPipelineDepth
	if segmentCount <= 1 || sf.scheduler.workers <= 1 || depth <= 1 {
		return max(segmentCount, 0)
	}
	availableWorkers := sf.scheduler.workers - 1 // one scheduler worker is reserved for demand
	if segmentCount >= availableWorkers*depth {
		return 0 // every worker can start with a pipeline
	}
	if segmentCount > availableWorkers+1 {
		// Fill every usable worker with a single article first, then pipeline
		// the tail without sacrificing initial connection parallelism.
		return availableWorkers
	}
	return segmentCount
}

// submitSpeculative queues a batch for segments whose dedup bits are claimed.
// The task owns those bits until it has run or been dropped.
func (sf *SegmentFetcher) submitSpeculative(q *prefetchQueue, priority fetchPriority, segs []int) {
	sf.prefetchMu.Lock()
	ctx := sf.prefetchCtx
	sf.prefetchMu.Unlock()
	release := sync.OnceFunc(func() { sf.clearPrefetchQueuedAll(segs) })
	accepted := sf.submit(q, priority, segs[0], func() {
		defer release()
		sf.prefetchBatch(ctx, segs)
	}, func() {
		release()
		sf.stats.PrefetchCancelled.Add(int64(len(segs)))
	})
	if !accepted {
		release()
		sf.stats.PrefetchMisses.Add(int64(len(segs)))
	}
}

func (sf *SegmentFetcher) clearPrefetchQueuedAll(segs []int) {
	for _, segIdx := range segs {
		sf.clearPrefetchQueued(segIdx)
	}
}

func (sf *SegmentFetcher) queueSpeculativeBatch(q *prefetchQueue, startSeg, endSeg int, priority fetchPriority) {
	batch := make([]int, 0, appconfig.MaxBodyPipelineDepth)
	for segIdx := startSeg; segIdx <= endSeg; segIdx++ {
		state := sf.cache.GetState(segIdx)
		if state != StateOnDisk && state != StateFetching && sf.markPrefetchQueued(segIdx) {
			batch = append(batch, segIdx)
		}
	}
	if len(batch) > 0 {
		sf.submitSpeculative(q, priority, batch)
	}
}

func (sf *SegmentFetcher) claimPrefetch(segIdx int, lease *fetchLease) (prefetchClaim, bool) {
	sf.inFlightMu.Lock()
	defer sf.inFlightMu.Unlock()
	if sf.inFlight[segIdx] != nil || sf.demand[segIdx] != nil {
		return prefetchClaim{}, false
	}
	if sf.cache.GetState(segIdx) == StateFailed {
		sf.cache.ResetFailed(segIdx)
	}
	if !sf.cache.MarkFetching(segIdx) {
		return prefetchClaim{}, false
	}
	promise := newFetchPromise(lease)
	sf.inFlight[segIdx] = promise
	return prefetchClaim{segIdx: segIdx, promise: promise}, true
}

func (sf *SegmentFetcher) finishPrefetchClaim(claim prefetchClaim, answer nntp.Answer, err error) error {
	claim.promise.err = sf.finishClaim(claim.segIdx, answer, err)
	sf.inFlightMu.Lock()
	if sf.inFlight[claim.segIdx] == claim.promise {
		delete(sf.inFlight, claim.segIdx)
	}
	sf.inFlightMu.Unlock()
	close(claim.promise.done)
	return claim.promise.err
}

func (sf *SegmentFetcher) fetchPrefetchBatch(ctx context.Context, segIndices []int) error {
	lease := newFetchLease(ctx)
	defer func() {
		sf.inFlightMu.Lock()
		defer sf.inFlightMu.Unlock()
		lease.endLocked()
	}()
	pipeline := &prefetchPipeline{sf: sf, lease: lease}
	answer, err := sf.client.ExecuteArticle(
		lease.ctx,
		nntp.WorkloadStreamPrefetch,
		func(conn *nntp.Connection) error {
			if !pipeline.initialized {
				pipeline.initialized = true
				if claimErr := pipeline.claim(segIndices); claimErr != nil {
					return claimErr
				}
			}
			if len(pipeline.claims) == 0 {
				return nil
			}
			return pipeline.attempt(lease.ctx, conn)
		},
	)
	return pipeline.finish(lease.ctx, answer, err)
}

// prefetchPipeline is one pipelined BODY batch across provider failover.
// Claims and writers are made on the first attempt; a later attempt (another
// provider) re-requests the bodies but skips writers that already accepted
// one, so failover never overwrites accepted storage.
type prefetchPipeline struct {
	sf           *SegmentFetcher
	lease        *fetchLease
	claims       []prefetchClaim
	writers      []SegmentWriter
	messageIDs   []string
	destinations []nntp.BodyDestination
	decoded      [][]byte
	written      []int64
	bodyErrors   []error
	initialized  bool
}

// claim takes ownership of every segment not cached or fetched elsewhere.
func (pp *prefetchPipeline) claim(segIndices []int) error {
	sf := pp.sf
	for _, segIdx := range segIndices {
		claim, ok := sf.claimPrefetch(segIdx, pp.lease)
		if !ok {
			if sf.cache.GetState(segIdx) == StateOnDisk {
				sf.stats.PrefetchHits.Add(1)
			}
			continue
		}
		pp.claims = append(pp.claims, claim)
		segment := sf.cache.GetSegment(segIdx)
		writer := sf.cache.StreamWriter(segIdx)
		if segment == nil || writer == nil {
			return ErrCacheClosed
		}
		pp.writers = append(pp.writers, writer)
		pp.messageIDs = append(pp.messageIDs, segment.MessageID)
		var destination nntp.BodyDestination
		if sf.cache.memoryMode {
			destination.BufferSource = writer
		} else {
			destination.Writer = writer
		}
		pp.destinations = append(pp.destinations, destination)
	}
	return nil
}

// attempt pipelines the bodies on one connection, closing it if ctx ends.
func (pp *prefetchPipeline) attempt(ctx context.Context, conn *nntp.Connection) error {
	if pp.bodyErrors == nil {
		pp.bodyErrors = make([]error, len(pp.claims))
		pp.decoded = make([][]byte, len(pp.claims))
		pp.written = make([]int64, len(pp.claims))
	}
	cancelFinished := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelFinished)
		_ = conn.Close()
	})
	results, decodeErr := conn.PipelineBodies(pp.messageIDs, pp.destinations)
	for i, result := range results {
		pp.record(i, result)
	}
	if !stopCancel() {
		<-cancelFinished
	}
	return decodeErr
}

// record keeps one body's outcome, adopting a decoded memory-mode body at
// once so a failover attempt skips it.
func (pp *prefetchPipeline) record(i int, result nntp.DecodedBodyResult) {
	switch {
	case len(result.Body) > 0:
		pp.decoded[i] = result.Body
		pp.bodyErrors[i] = nil
		if result.Error != nil || pp.destinations[i].Writer != nil {
			return
		}
		if n, adoptErr := pp.writers[i].Adopt(result.Body); adoptErr == nil && n > 0 {
			pp.written[i] = n
			pp.destinations[i].Skip = true
			pp.decoded[i] = nil
		}
	case result.Bytes > 0:
		pp.written[i] = result.Bytes
		pp.bodyErrors[i] = nil
	case result.Error != nil:
		pp.bodyErrors[i] = result.Error
	}
}

// finish commits or discards every claimed segment and returns the first
// failure. A pipelined answer cannot prove an article missing, so each article
// it reports as not found is asked for again on its own before its claim ends.
// So is an article that decoded to nothing: the pipeline accepts an empty body
// as a success, so no other provider has been asked for it yet.
func (pp *prefetchPipeline) finish(ctx context.Context, answer nntp.Answer, err error) error {
	if len(pp.claims) == 0 {
		return err
	}
	var firstErr error
	settle := func(claim prefetchClaim, answer nntp.Answer, claimErr, cause error) {
		if claimErr != nil && ctx.Err() != nil {
			claimErr = endedErr(ctx)
			cause = claimErr
		}
		if pp.sf.finishPrefetchClaim(claim, answer, claimErr) != nil && firstErr == nil {
			firstErr = cause
		}
	}
	var unproven []prefetchClaim
	for i, claim := range pp.claims {
		claimErr := pp.settle(i, err)
		if ctx.Err() == nil && pp.asksAgain(err, claimErr) {
			unproven = append(unproven, claim)
			continue
		}
		settle(claim, answer, claimErr, cmp.Or(err, claimErr))
	}
	for _, claim := range unproven {
		single, claimErr := pp.sf.fetchArticle(ctx, claim.segIdx, nntp.WorkloadStreamPrefetch)
		settle(claim, single, claimErr, claimErr)
	}
	return firstErr
}

func (pp *prefetchPipeline) asksAgain(batchErr, claimErr error) bool {
	if batchErr == nil && errors.Is(claimErr, nntp.ErrNoDecodedData) {
		return true
	}
	return len(pp.claims) > 1 && nntp.IsArticleNotFoundError(claimErr)
}

// settle finalizes claim i's writer when it holds data, else discards it.
func (pp *prefetchPipeline) settle(i int, err error) error {
	if i >= len(pp.writers) || pp.writers[i] == nil {
		if err == nil {
			return ErrCacheClosed
		}
		return err
	}
	writer := pp.writers[i]
	n, writeErr := pp.accepted(i, err)
	if writeErr == nil && n == 0 {
		writeErr = nntp.NewYencDecodeError(nntp.ErrNoDecodedData)
	}
	if writeErr != nil {
		writer.Discard()
		return writeErr
	}
	writer.Finalize()
	return nil
}

// accepted returns the bytes claim i's writer holds, adopting a decoded body
// still pending, or the error explaining why there are none.
func (pp *prefetchPipeline) accepted(i int, err error) (int64, error) {
	switch {
	case i < len(pp.written) && pp.written[i] > 0:
		return pp.written[i], nil
	case i < len(pp.decoded) && len(pp.decoded[i]) > 0:
		return pp.writers[i].Adopt(pp.decoded[i])
	case len(pp.claims) == 1 && err != nil:
		return 0, err
	case i < len(pp.bodyErrors) && pp.bodyErrors[i] != nil:
		return 0, pp.bodyErrors[i]
	case err != nil:
		return 0, err
	}
	return 0, nntp.NewYencDecodeError(nntp.ErrNoDecodedData)
}

func (sf *SegmentFetcher) prefetchBatch(ctx context.Context, segIndices []int) {
	var err error
	for attempt := range sf.maxAttempts() {
		if attempt > 0 {
			if err = sf.backoff(ctx, attempt); err != nil {
				break
			}
		}
		err = sf.fetchPrefetchBatch(ctx, segIndices)
		if !retryable(err, attempt) || ctx.Err() != nil {
			break
		}
	}

	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		sf.logger.Debug().Err(err).
			Int("first_segment", segIndices[0]).
			Int("segments", len(segIndices)).
			Msg("prefetch pipeline failed")
	}
}

// defaultMaxAttempts is the retry budget when unconfigured.
const defaultMaxAttempts = 3

func (sf *SegmentFetcher) maxAttempts() int {
	if sf.config.MaxRetries < 1 {
		return defaultMaxAttempts
	}
	return sf.config.MaxRetries
}

// backoff waits before retry attempt, returning ctx's error if it ends first.
func (sf *SegmentFetcher) backoff(ctx context.Context, attempt int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-sf.ctx.Done():
		return sf.ctx.Err()
	case <-time.After(sf.retryBackoff(attempt)):
		return nil
	}
}

// retryable reports whether err after attempt deserves another try: not on
// success or permanent errors, and — since the failover layer already
// retried per provider — at most one outer pass after all providers failed.
func retryable(err error, attempt int) bool {
	switch {
	case err == nil,
		nntp.IsArticleNotFoundError(err),
		nntp.IsYencDecodeError(err),
		errors.Is(err, errDemandTimeout):
		return false
	case nntp.IsAllProvidersFailed(err):
		return attempt < 1
	}
	return true
}

// EnsureSegments fetches all missing segments through the shared scheduler.
func (sf *SegmentFetcher) EnsureSegments(ctx context.Context, startSeg, endSeg int) error {
	return sf.PrepareSegments(ctx, startSeg, endSeg)()
}

// PrepareSegments submits all required downloads before returning a waiter,
// which the caller must run. Callers can enqueue speculative work after demand
// owns its queue position.
func (sf *SegmentFetcher) PrepareSegments(ctx context.Context, startSeg, endSeg int) func() error {
	required := sf.require(ctx, startSeg, endSeg)
	return func() error { return required.wait(ctx) }
}

// StopPrefetch drops the queued read-ahead and aborts the batches in flight.
func (sf *SegmentFetcher) StopPrefetch() {
	sf.CancelPendingPrefetch()
	sf.prefetchMu.Lock()
	defer sf.prefetchMu.Unlock()
	sf.prefetchCancel()
	sf.prefetchCtx, sf.prefetchCancel = context.WithCancel(sf.ctx)
}

// CancelPendingPrefetch drops the queued read-ahead of every cursor. Tasks
// already running finish and remain reusable.
func (sf *SegmentFetcher) CancelPendingPrefetch() {
	sf.prefetchMu.Lock()
	queues := slices.Clone(sf.queues)
	sf.prefetchMu.Unlock()
	for _, q := range queues {
		sf.scheduler.clearQueue(q)
	}
}

func (sf *SegmentFetcher) fetchWithRetryDirect(ctx context.Context, segIdx int, workload nntp.Workload) error {
	var err error
	for attempt := range sf.maxAttempts() {
		if attempt > 0 {
			// Clear the failed state so the segment can be re-fetched, then
			// back off briefly before retrying. ResetFailed is a CAS: if a
			// concurrent reader fetched the segment meanwhile it stays OnDisk.
			sf.cache.ResetFailed(segIdx)
			if waitErr := sf.backoff(ctx, attempt); waitErr != nil {
				return waitErr
			}
		}
		err = sf.fetchDirect(ctx, segIdx, workload)
		// Don't retry success, permanent errors or cancellations.
		if !retryable(err, attempt) || ctx.Err() != nil || sf.ctx.Err() != nil {
			return err
		}
	}
	return err
}

// retryBackoff returns the delay before the given (1-indexed) retry attempt.
func (sf *SegmentFetcher) retryBackoff(attempt int) time.Duration {
	base := sf.config.RetryDelay
	if base <= 0 {
		base = time.Second
	}
	d := base << (attempt - 1)
	d = min(d, maxRetryBackoff)
	return d
}

// bitsPerWord is the width of one prefetch dedup bitmap word.
const bitsPerWord = 64

// maxRetryBackoff caps the exponential retry delay.
const maxRetryBackoff = 5 * time.Second

// Error types.
var (
	ErrSegmentNotFound = &segmentError{msg: "segment not found"}
	ErrCacheClosed     = &segmentError{msg: "cache closed"}
)

type MissingSegmentError struct {
	Offset int64
	Length int64
	Answer nntp.Answer
	Err    error
}

var errProvenMissing = errors.New("article missing on every provider")

func ProvenMissing(err error) bool { return errors.Is(err, errProvenMissing) }

func ArticleError(offset, length int64, answer nntp.Answer, err error) error {
	switch {
	case !nntp.IsArticleNotFoundError(err):
		return err
	case answer.Kind() == nntp.AnswerMissing:
		return &MissingSegmentError{Offset: offset, Length: length, Answer: answer, Err: err}
	}
	return nntp.NewConnectionError(
		fmt.Errorf("segment at offset %d not found, but not every provider could say so: %w", offset, err))
}

func (e *MissingSegmentError) Error() string {
	return fmt.Sprintf("segment at offset %d: %v", e.Offset, e.Err)
}

func (e *MissingSegmentError) Unwrap() error { return e.Err }

func (e *MissingSegmentError) Is(target error) bool {
	return target == errProvenMissing && e.Answer.Kind() == nntp.AnswerMissing
}

type segmentError struct {
	msg string
}

func (e *segmentError) Error() string {
	return e.msg
}
