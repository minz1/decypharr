package reader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	appconfig "github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
)

// StreamingReader provides [io.ReaderAt] over NNTP segments with automatic
// caching, prefetching, and error recovery.
//
// Key features:
//   - Pin/Unpin pattern prevents the "chunk does not exist" race condition
//   - Disk caching with transparent re-download
//   - Request deduplication for concurrent reads of the same segment
//   - Background prefetching for smooth sequential reads
//   - AES-CBC decryption support for encrypted archives
//
// Usage:
//
//	reader, err := NewStreamingReader(ctx, client, segments, opts...)
//	defer reader.Close()
//	n, err := reader.ReadAt(buf, offset)
type StreamingReader struct {
	// Dependencies
	cache   *SegmentCache
	fetcher *SegmentFetcher
	config  Config

	// File metadata
	totalSize int64
	segCount  int

	// Encryption support. decryptBufs stores *[]byte so Put does not box
	// the slice header.
	encryption  EncryptionConfig
	decryptBufs sync.Pool

	// Read position for io.Reader interface
	readOffset atomic.Int64

	// Cursor registry: each concurrent consumer owns a Cursor so a tail
	// probe and sequential playback on the same file don't fight over the
	// prefetch queue or the eviction window. defaultCursor backs the
	// StreamingReader.ReadAt entry points, registered lazily on first use.
	cursorMu      sync.Mutex
	cursors       map[*Cursor]struct{}
	defaultCursor *Cursor

	// Lifecycle: g is the reader's group, a child of the pools' group. The
	// fetcher runs on a child of g; the cache closes in g's cache-closer task.
	g      *task.Group
	closed atomic.Bool
	logger zerolog.Logger

	// Stats
	stats *Stats
}

// ReadCursor is one consumer's view of a shared StreamingReader, with its
// own seek detection and consume tracking. The cache evicts behind the
// slowest cursor.
type ReadCursor interface {
	ReadAtContext(ctx context.Context, p []byte, off int64) (int, error)
	Prefetch(ctx context.Context, off, length int64)
	FollowReadAhead(r *ReadAhead)
	Close()
}

// Cursor implements ReadCursor over a StreamingReader.
type Cursor struct {
	sr *StreamingReader

	queue    *prefetchQueue
	position atomic.Int64

	// lastEndSeg is the final segment of this cursor's most recent read
	// (-1 until the first); only a jump relative to this cursor cancels
	// prefetch.
	lastEndSeg atomic.Int64

	// consumed is the end offset of the last bytes delivered through this
	// cursor (-1 until the first). Not monotonic: a seek-back pulls the
	// mark (and the eviction floor) back, protecting the region being
	// re-read.
	consumed atomic.Int64

	// queuedThrough is the highest segment this cursor has hinted for
	// prefetch (-1 = none), so the per-read hint pass only covers the
	// window delta. Reset on seek.
	queuedThrough atomic.Int64

	runStart  atomic.Int64
	readAhead atomic.Pointer[ReadAhead]

	closed atomic.Bool
}

// NewStreamingReader creates a new streaming reader for NNTP segments. It
// requires WithPools and WithFetchScheduler. The reader runs on a group made
// by the pools, and its fetcher on a child of that group: their contexts are
// not derived from ctx, so cancelling ctx does not stop in-flight fetches;
// Close or Stop does. ctx only refuses the construction if it is already
// done. It returns task.ErrStopped, before allocating anything, if the pools
// have stopped.
func NewStreamingReader(
	ctx context.Context,
	client *nntp.Client,
	segments []SegmentMeta,
	opts ...Option,
) (*StreamingReader, error) {
	if len(segments) == 0 {
		return nil, fmt.Errorf("no segments provided")
	}
	if client == nil {
		return nil, fmt.Errorf("NNTP client is required")
	}

	// Apply configuration options
	config := DefaultConfig()
	for _, opt := range opts {
		opt(&config)
	}
	config.BodyPipelineDepth = appconfig.NormalizeBodyPipelineDepth(config.BodyPipelineDepth)
	if config.Pools == nil {
		return nil, errPoolsRequired
	}
	if config.Scheduler == nil {
		return nil, errSchedulerRequired
	}

	g := config.Pools.newReaderGroup()
	if g.Context().Err() != nil {
		return nil, task.ErrStopped
	}
	if err := ctx.Err(); err != nil {
		g.Close()
		return nil, err
	}
	logger := zerolog.Nop() // Use logger from config if available

	stats := &Stats{}

	// The cache runs on the reader group's context, so a stop wakes its waiters.
	cache, err := NewSegmentCache(g.Context(), segments, config, stats, logger)
	if err != nil {
		g.Close()
		return nil, fmt.Errorf("create cache: %w", err)
	}

	// The cache closes after the fetcher stopped: the fetcher child is newer
	// than this task, so the group stops it first.
	if err = g.Go("cache-closer", func(ctx context.Context) error {
		<-ctx.Done()
		return cache.Close()
	}); err != nil {
		_ = cache.Close()
		g.Close()
		return nil, err
	}
	fetcher := NewSegmentFetcher(g.Child("fetcher"), client, cache, config, stats, logger)

	sr := &StreamingReader{
		g:         g,
		cache:     cache,
		fetcher:   fetcher,
		config:    config,
		totalSize: cache.TotalSize(),
		segCount:  cache.SegmentCount(),
		cursors:   make(map[*Cursor]struct{}),
		logger:    logger,
		stats:     stats,
	}

	return sr, nil
}

// NewStreamingReaderWithEncryption creates an encrypted reader.
func NewStreamingReaderWithEncryption(
	ctx context.Context,
	client *nntp.Client,
	segments []SegmentMeta,
	encConfig EncryptionConfig,
	opts ...Option,
) (*StreamingReader, error) {
	sr, err := NewStreamingReader(ctx, client, segments, opts...)
	if err != nil {
		return nil, err
	}
	sr.encryption = encConfig
	return sr, nil
}

// OpenCursor registers and returns a new cursor. Callers must Close it.
func (sr *StreamingReader) OpenCursor() ReadCursor {
	return sr.newCursor()
}

func (sr *StreamingReader) newCursor() *Cursor {
	sr.cursorMu.Lock()
	defer sr.cursorMu.Unlock()
	sr.cache.ActivateDelivery()
	return sr.registerCursorLocked()
}

// getDefaultCursor lazily creates the cursor behind the ReadAt entry points.
// It is not registered until first use, so a reader driven purely through
// explicit cursors has no phantom consumer pinning the eviction floor.
func (sr *StreamingReader) getDefaultCursor() *Cursor {
	sr.cursorMu.Lock()
	defer sr.cursorMu.Unlock()
	if sr.defaultCursor == nil {
		sr.defaultCursor = sr.registerCursorLocked()
	}
	return sr.defaultCursor
}

func (sr *StreamingReader) registerCursorLocked() *Cursor {
	c := &Cursor{sr: sr}
	c.queue = sr.fetcher.newQueue(c.lead)
	c.position.Store(-1)
	c.lastEndSeg.Store(-1)
	c.consumed.Store(-1)
	c.queuedThrough.Store(-1)
	c.runStart.Store(-1)
	sr.cursors[c] = struct{}{}
	return c
}

func (c *Cursor) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return c.sr.readAtCursor(ctx, c, p, off)
}

func (c *Cursor) Prefetch(ctx context.Context, off, length int64) {
	c.position.CompareAndSwap(-1, off)
	c.sr.prefetch(ctx, c.queue, off, min(length, c.sr.firstWindow(c, off)))
}

func (c *Cursor) FollowReadAhead(r *ReadAhead) { c.readAhead.Store(r) }

func (c *Cursor) lead(segIdx int) time.Duration {
	var pos, rate int64
	if r := c.readAhead.Load(); r != nil {
		pos, rate = r.pos.Load(), r.rate.Load()
	}
	if pos <= 0 {
		pos = c.position.Load()
	}
	return c.sr.fetcher.lead(segIdx, pos, rate)
}

func (c *Cursor) readAheadEnd() int64 {
	if r := c.readAhead.Load(); r != nil {
		return r.End()
	}
	return 0
}

// ReleaseCachedRange acknowledges that a persistent downstream cache owns an
// independent copy of the range. It is intentionally optional on ReadCursor.
func (c *Cursor) ReleaseCachedRange(off, length int64) {
	c.sr.cache.ReleaseCachedRange(off, length)
}

// Close unregisters the cursor so its consume mark stops holding the
// eviction floor back, and drops its queued read-ahead. The last close also
// aborts the batches in flight; it holds cursorMu until then, so a cursor
// opened meanwhile registers after the abort and keeps its own work.
func (c *Cursor) Close() {
	if !c.closed.CompareAndSwap(false, true) {
		return
	}
	sr := c.sr
	sr.cursorMu.Lock()
	delete(sr.cursors, c)
	sr.fetcher.removeQueue(c.queue)
	if sr.openCursorsLocked() == 0 {
		sr.fetcher.StopPrefetch()
	}
	sr.forgetQueuedHintsLocked()
	sr.cursorMu.Unlock()
	sr.publishConsumedFloor()
}

func (sr *StreamingReader) openCursorsLocked() int {
	if sr.defaultCursor != nil {
		return len(sr.cursors) - 1
	}
	return len(sr.cursors)
}

func (c *Cursor) dropReadAhead() {
	c.sr.fetcher.scheduler.clearQueue(c.queue)
	c.sr.cursorMu.Lock()
	defer c.sr.cursorMu.Unlock()
	c.sr.forgetQueuedHintsLocked()
}

func (sr *StreamingReader) forgetQueuedHintsLocked() {
	for c := range sr.cursors {
		c.queuedThrough.Store(-1)
	}
}

// markConsumed records delivery through c and republishes the floor.
func (c *Cursor) markConsumed(end int64) {
	c.consumed.Store(end)
	c.sr.publishConsumedFloor()
}

// publishConsumedFloor hands the cache the minimum consume mark across live
// cursors (the slowest active consumer); cursors that have not delivered
// anything yet are ignored.
func (sr *StreamingReader) publishConsumedFloor() {
	sr.cursorMu.Lock()
	floor := int64(-1)
	for c := range sr.cursors {
		v := c.consumed.Load()
		if v < 0 {
			continue
		}
		if floor < 0 || v < floor {
			floor = v
		}
	}
	sr.cursorMu.Unlock()
	if floor >= 0 {
		sr.cache.SetConsumedFloor(floor)
	}
}

const (
	minReadAheadSegments = 16
	readAheadRampFactor  = 4
	readAheadTime        = 60 * time.Second
)

func (sr *StreamingReader) firstWindow(c *Cursor, off int64) int64 {
	if sr.config.PrefetchAhead <= 0 {
		return 0
	}
	if end := c.readAheadEnd(); end > 0 {
		return max(end-off, 0)
	}
	first, _ := sr.cache.SegmentsForRange(off, 1)
	return sr.cache.SegmentOffset(min(first+minReadAheadSegments, sr.segCount)) - off
}

func (sr *StreamingReader) prefetchEnd(cur *Cursor, endSeg int) int {
	last := sr.segCount - 1
	if sr.config.PrefetchAhead <= 0 {
		return endSeg
	}
	limit := sr.cache.MaxPrefetchSegments()
	if end := cur.readAheadEnd(); end > 0 {
		_, target := sr.cache.SegmentsForRange(end-1, 1)
		return min(target, endSeg+limit, last)
	}
	run := endSeg - int(cur.runStart.Load()) + 1
	ahead := min(sr.config.PrefetchAhead, limit, max(readAheadRampFactor*run, minReadAheadSegments))
	if rate := sr.cache.consumeRate.Load(); rate > 0 && sr.cache.segBytesHint > 0 {
		timed := int(rate * int64(readAheadTime/time.Second) / sr.cache.segBytesHint)
		ahead = min(ahead, max(timed, minReadAheadSegments))
	}
	return min(endSeg+ahead, last)
}

// seekAbandonedWindow reports whether a read landing on [startSeg, endSeg]
// after a previous read that ended at prevEnd constitutes a seek that
// abandons the queued read-ahead window. Reads within one prefetch window of
// the previous position (in either direction) are sequential-ish — kernel
// readahead reorders and overlaps small reads constantly — and keep their
// queued hints. Anything further is a jump whose pending hints are dead
// weight.
func seekAbandonedWindow(prevEnd int64, startSeg, endSeg, ahead int) bool {
	if prevEnd < 0 || ahead <= 0 {
		return false
	}
	return int64(startSeg) > prevEnd+int64(ahead) || int64(endSeg) < prevEnd-int64(ahead)
}

// ReadAt implements [io.ReaderAt] with blocking semantics.
// Blocks until the requested byte range is available, or the reader stops.
//
// THE CRITICAL PATH: Uses Pin/Unpin to prevent the race condition.
func (sr *StreamingReader) ReadAt(p []byte, off int64) (int, error) {
	return sr.ReadAtContext(sr.g.Context(), p, off)
}

// ReadAtContext implements context-aware random reads. The context is carried
// into segment waits and NNTP fetches so DFS/FUSE read timeouts can cancel the
// underlying work instead of waiting for the reader lifetime to end.
//
// This entry point shares one default cursor; independent consumers should
// use OpenCursor.
func (sr *StreamingReader) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return sr.readAtCursor(ctx, sr.getDefaultCursor(), p, off)
}

func (sr *StreamingReader) readAtCursor(ctx context.Context, cur *Cursor, p []byte, off int64) (int, error) {
	if sr.closed.Load() {
		return 0, io.ErrClosedPipe
	}

	if len(p) == 0 {
		return 0, nil
	}

	if off >= sr.totalSize {
		return 0, io.EOF
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	sr.stats.Reads.Add(1)

	if sr.encryption.Enabled {
		return sr.readAtEncrypted(ctx, cur, p, off)
	}
	return sr.readAtPlain(ctx, cur, p, off)
}

// readAtPlain handles non-encrypted reads.
func (sr *StreamingReader) readAtPlain(ctx context.Context, cur *Cursor, p []byte, off int64) (int, error) {
	// Clamp to file bounds
	readLen := int64(len(p))
	eofAfter := false
	if off+readLen > sr.totalSize {
		readLen = sr.totalSize - off
		eofAfter = true
	}

	// Determine which segments we need
	startSeg, endSeg := sr.cache.SegmentsForRange(off, readLen)

	// CRITICAL: Pin segments to prevent eviction during read
	sr.cache.PinRange(startSeg, endSeg)
	defer sr.cache.UnpinRange(startSeg, endSeg)

	// On a seek relative to this cursor, drop the read-ahead hints queued
	// for the old position BEFORE queueing the new window — the prefetch
	// workers would otherwise keep downloading data the consumer jumped away
	// from while this read waits for connection slots.
	cur.position.Store(off)
	prevEnd := cur.lastEndSeg.Swap(int64(endSeg))
	if prevEnd < 0 || int64(startSeg) > prevEnd+1 || int64(endSeg) < prevEnd {
		cur.runStart.Store(int64(startSeg))
	}
	if seekAbandonedWindow(prevEnd, startSeg, endSeg, sr.config.PrefetchAhead) {
		cur.dropReadAhead()
	}

	waitRequired := sr.fetcher.PrepareSegments(ctx, startSeg, endSeg)
	if prevEnd < 0 && startSeg == 0 && endSeg < sr.segCount-1 {
		sr.fetcher.queueSpeculativeRange(
			cur.queue,
			max(sr.segCount-tailProbeSegments, 0),
			sr.segCount-1,
			priorityProbe,
		)
	}

	// Queue read-ahead hints for the part of the window this cursor hasn't
	// already hinted (non-blocking).
	prefetchEnd := sr.prefetchEnd(cur, endSeg)
	if prefetchEnd > endSeg {
		qStart := max(endSeg+1, int(cur.queuedThrough.Load())+1)
		if qStart <= prefetchEnd {
			sr.fetcher.queueSpeculativeRange(cur.queue, qStart, prefetchEnd, priorityPrefetch)
			cur.queuedThrough.Store(int64(prefetchEnd))
		}
	}
	if err := waitRequired(); err != nil {
		sr.stats.ReadErrors.Add(1)
		return 0, err
	}

	// Read data from cache
	n, err := sr.readFromCache(ctx, p[:readLen], off, startSeg, endSeg)
	if err != nil {
		sr.stats.ReadErrors.Add(1)
		return n, err
	}

	sr.stats.BytesRead.Add(int64(n))

	// Publish actual delivery so eviction follows the consumer, not prefetch.
	if n > 0 {
		cur.markConsumed(off + int64(n))
	}

	if eofAfter && int64(n) == readLen {
		return n, io.EOF
	}
	return n, err
}

// tailProbeSegments are fetched with the first head read: players probe the
// end of a file (MP4 moov, MKV cues) right after its start.
const tailProbeSegments = 2

// segmentReadyAttempts bounds the fetch/wait retry in ensureSegmentReady. A
// segment is pinned for the duration of the read, so eviction should not be
// able to take it twice; the bound is there so a pathological pressure loop
// surfaces as a read error instead of spinning on the network forever.
const segmentReadyAttempts = 4

// ensureSegmentReady blocks until segIdx is readable, re-fetching it if it
// was evicted out from under this read or its read-ahead fetch failed.
func (sr *StreamingReader) ensureSegmentReady(ctx context.Context, segIdx int) error {
	for attempt := 0; ; attempt++ {
		err := sr.cache.WaitForSegment(ctx, segIdx)
		if ctx.Err() != nil || !retryable(err, 0) {
			return err
		}
		if attempt >= segmentReadyAttempts {
			return fmt.Errorf("segment %d not readable after %d fetches: %w", segIdx, attempt, err)
		}
		if fetchErr := sr.fetcher.Fetch(ctx, segIdx); fetchErr != nil {
			return fetchErr
		}
	}
}

// readFromCache reads only the requested slices across segment boundaries.
func (sr *StreamingReader) readFromCache(ctx context.Context, p []byte, off int64, startSeg, endSeg int) (int, error) {
	totalRead := 0
	// filled is the absolute offset this read has delivered through. Segments
	// must cover disjoint, ascending ranges; see the overlap check below.
	filled := off

	for segIdx := startSeg; segIdx <= endSeg; segIdx++ {
		// Wait for the segment to be ready. A memory-mode block drop can
		// take a segment back to Empty after EnsureSegments cleared it, in
		// which case nobody is fetching it any more and WaitForSegment says
		// so instead of blocking — re-issue the fetch ourselves. Fetch
		// dedups against any in-flight download, so a lost race costs a
		// map lookup, not a second BODY.
		if err := sr.ensureSegmentReady(ctx, segIdx); err != nil {
			return totalRead, err
		}

		// Calculate the intersection of the caller's range with this segment.
		segStart := sr.cache.SegmentOffset(segIdx)
		segEnd := sr.cache.SegmentOffset(segIdx + 1)

		readStart := max(off, segStart)
		readEnd := min(off+int64(len(p)), segEnd)

		if readStart >= readEnd {
			continue
		}
		if readStart < filled {
			// Two segments claim the same bytes. Their copies would land on
			// top of each other in p while totalRead counted both, so the
			// read would report more bytes than p can hold and panic the
			// caller's copy loop. computeOffsets rejects such tables up
			// front; anything reaching here is a bug, not bad metadata.
			return totalRead, fmt.Errorf(
				"segment %d starts at %d, behind delivered offset %d",
				segIdx,
				readStart,
				filled,
			)
		}

		outOffset := readStart - off
		segDataOffset := readStart - segStart
		copyLen := readEnd - readStart

		// Read only the needed slice directly into the output buffer.
		// No intermediate scratch buffer — zero extra allocation, zero amplification.
		n, ok := sr.cache.ReadRangeInto(segIdx, segDataOffset, copyLen, p[outOffset:outOffset+copyLen])
		if !ok {
			// The slot says OnDisk but the bytes aren't readable. Force the
			// state back to Empty before re-fetching: otherwise Fetch's
			// OnDisk fast path would short-circuit and we'd loop straight to
			// the "still missing" error, leaving the segment wedged. This is
			// the self-heal for any segment that ends up OnDisk-but-empty.
			sr.logger.Warn().Int("segment", segIdx).Msg("segment data missing after wait, re-fetching")
			sr.cache.invalidateForRefetch(segIdx)
			if err := sr.fetcher.Fetch(ctx, segIdx); err != nil {
				return totalRead, fmt.Errorf("re-fetch segment %d: %w", segIdx, err)
			}
			n, ok = sr.cache.ReadRangeInto(segIdx, segDataOffset, copyLen, p[outOffset:outOffset+copyLen])
			if !ok {
				return totalRead, fmt.Errorf("segment %d still missing after re-fetch", segIdx)
			}
		}

		totalRead += n
		filled = readEnd
	}

	return totalRead, nil
}

// readAtEncrypted handles AES-CBC encrypted reads.
func (sr *StreamingReader) readAtEncrypted(ctx context.Context, cur *Cursor, p []byte, off int64) (int, error) {
	// AES-CBC requires block-aligned reads
	alignedStart := (off / crypto.BlockSize) * crypto.BlockSize

	// Determine actual end
	reqEnd := min(off+int64(len(p)), sr.totalSize)

	// Round up to next block
	alignedEnd := reqEnd
	if remainder := alignedEnd % crypto.BlockSize; remainder != 0 {
		alignedEnd += crypto.BlockSize - remainder
	}

	bufLen := alignedEnd - alignedStart
	bufPtr := sr.acquireDecryptionBuffer(int(bufLen))
	defer sr.releaseDecryptionBuffer(bufPtr)
	buf := *bufPtr

	// Read aligned data
	n, err := sr.readAtPlain(ctx, cur, buf, alignedStart)
	if n > 0 && len(sr.encryption.Key) > 0 {
		// Handle partial last block
		decryptedLen := int64(n)
		if remainder := decryptedLen % crypto.BlockSize; remainder != 0 {
			// Pad with zeros for decryption
			if int64(len(buf)) >= decryptedLen+(crypto.BlockSize-remainder) {
				for i := range crypto.BlockSize - remainder {
					buf[decryptedLen+i] = 0
				}
				decryptedLen += crypto.BlockSize - remainder
			}
		}

		// Decrypt
		if decryptErr := sr.decryptInPlace(ctx, buf[:decryptedLen], alignedStart); decryptErr != nil {
			return 0, fmt.Errorf("decrypt: %w", decryptErr)
		}
	}

	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}

	// Copy requested data to p
	validDataEnd := min(int64(n), reqEnd-alignedStart)

	copied := 0
	if startOffset := off - alignedStart; startOffset < validDataEnd {
		copied = copy(p, buf[startOffset:validDataEnd])
	}
	switch {
	case copied == len(p):
		return copied, nil
	case err != nil:
		return copied, err
	case off+int64(copied) >= sr.totalSize:
		// Block-aligned files end exactly on the aligned read, so the plain
		// read saw no EOF; honour the io.ReaderAt short-read contract here.
		return copied, io.EOF
	default:
		return copied, io.ErrUnexpectedEOF
	}
}

func (sr *StreamingReader) acquireDecryptionBuffer(size int) *[]byte {
	bufPtr, ok := sr.decryptBufs.Get().(*[]byte)
	if !ok || cap(*bufPtr) < size {
		buf := make([]byte, size)
		return &buf
	}
	*bufPtr = (*bufPtr)[:size]
	return bufPtr
}

func (sr *StreamingReader) releaseDecryptionBuffer(buf *[]byte) {
	sr.decryptBufs.Put(buf)
}

// decryptInPlace decrypts data using AES-256-CBC.
func (sr *StreamingReader) decryptInPlace(ctx context.Context, data []byte, offset int64) error {
	if len(data) == 0 {
		return nil
	}

	if len(data)%crypto.BlockSize != 0 {
		return nil // Not block-aligned, can't decrypt
	}

	iv, err := sr.computeIVForOffset(ctx, offset)
	if err != nil {
		return err
	}

	return crypto.DecryptBlock(data, sr.encryption.Key, iv)
}

// computeIVForOffset computes the IV for decrypting at a given offset.
func (sr *StreamingReader) computeIVForOffset(ctx context.Context, offset int64) ([]byte, error) {
	blockOffset := (offset / crypto.BlockSize) * crypto.BlockSize

	if blockOffset == 0 {
		// First block uses original IV
		iv := make([]byte, crypto.BlockSize)
		copy(iv, sr.encryption.IV)
		return iv, nil
	}

	// For other blocks, IV is the previous ciphertext block
	prevBlockOffset := blockOffset - crypto.BlockSize
	iv := make([]byte, crypto.BlockSize)

	// Read previous block (raw, not decrypted) through the default cursor —
	// an IV fill is a peek, not a consumer position.
	n, err := sr.readAtPlain(ctx, sr.getDefaultCursor(), iv, prevBlockOffset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read IV block at %d: %w", prevBlockOffset, err)
	}
	if n < crypto.BlockSize {
		return nil, fmt.Errorf("short read for IV: got %d, need %d", n, crypto.BlockSize)
	}

	return iv, nil
}

// Prefetch triggers segment downloads for the given byte range without blocking.
func (sr *StreamingReader) Prefetch(ctx context.Context, off, length int64) {
	sr.prefetch(ctx, sr.fetcher.queue, off, length)
}

func (sr *StreamingReader) prefetch(ctx context.Context, q *prefetchQueue, off, length int64) {
	if sr.closed.Load() {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	if off >= sr.totalSize || length <= 0 {
		return
	}

	// Clamp to file bounds
	if off+length > sr.totalSize {
		length = sr.totalSize - off
	}

	startSeg, endSeg := sr.cache.SegmentsForRange(off, length)
	sr.fetcher.queueSpeculativeRange(q, startSeg, endSeg, priorityPrefetch)
}

// ReleaseIdleDelivery sheds duplicate downstream extents while retaining the
// reader metadata and shared NNTP connection pool for a fast reopen. It does
// nothing while a cursor is open.
func (sr *StreamingReader) ReleaseIdleDelivery() {
	sr.cursorMu.Lock()
	defer sr.cursorMu.Unlock()
	if sr.closed.Load() || sr.openCursorsLocked() > 0 {
		return
	}
	sr.cache.ReleaseIdleDelivery()
	sr.fetcher.CancelPendingPrefetch()
}

func (sr *StreamingReader) ForgetFailedSegments() {
	for segIdx := range sr.segCount {
		sr.cache.ResetFailed(segIdx)
	}
}

// Read implements [io.Reader] using ReadAt with tracked position.
func (sr *StreamingReader) Read(p []byte) (int, error) {
	if sr.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}

	offset := sr.readOffset.Load()
	if offset >= sr.totalSize {
		return 0, io.EOF
	}

	n, err := sr.ReadAt(p, offset)
	if n > 0 {
		sr.readOffset.Add(int64(n))
	}
	return n, err
}

// Seek implements [io.Seeker].
func (sr *StreamingReader) Seek(offset int64, whence int) (int64, error) {
	if sr.closed.Load() {
		return 0, io.ErrClosedPipe
	}

	var newPos int64
	switch whence {
	case io.SeekStart:
		newPos = offset
	case io.SeekCurrent:
		newPos = sr.readOffset.Load() + offset
	case io.SeekEnd:
		newPos = sr.totalSize + offset
	default:
		return 0, fmt.Errorf("invalid seek whence %d", whence)
	}

	if newPos < 0 {
		return 0, fmt.Errorf("seek before beginning")
	}
	if newPos > sr.totalSize {
		newPos = sr.totalSize
	}

	sr.readOffset.Store(newPos)
	return newPos, nil
}

// Size returns the total size of the virtual file.
func (sr *StreamingReader) Size() int64 {
	return sr.totalSize
}

// Stats returns a snapshot of current statistics.
func (sr *StreamingReader) Stats() map[string]int64 {
	return sr.stats.Snapshot()
}

// Close starts the reader's shutdown and returns at once: reads after it
// return [io.ErrClosedPipe], the fetcher stops, then the cache closes. Wait
// on Done, or use Stop, to know the cache has released its memory.
func (sr *StreamingReader) Close() error {
	sr.closed.Store(true)
	sr.g.Close()
	return nil
}

// Stop closes the reader and waits for its shutdown, bounded by ctx.
func (sr *StreamingReader) Stop(ctx context.Context) error {
	sr.closed.Store(true)
	return sr.g.Stop(ctx)
}

// Done is closed once the reader has stopped and released its cache.
func (sr *StreamingReader) Done() <-chan struct{} { return sr.g.Done() }
