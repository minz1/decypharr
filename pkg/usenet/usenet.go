package usenet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/usenet/fs"
	"github.com/sirrobot01/decypharr/pkg/usenet/fs/reader"
	"github.com/sirrobot01/decypharr/pkg/usenet/types"
)

const (
	bufferSize = 256 * 1024 // 256KB buffer for streaming
	// defaultReadAhead applies when the configured read-ahead is invalid.
	defaultReadAhead = 16 << 20
	// idleSweepInterval is how often idle readers are checked for teardown.
	idleSweepInterval = 30 * time.Second
)

type fsEntry struct {
	fs            *fs.FS
	volumes       []*types.Volume
	reader        fs.PrefetchableReaderAt // Shared reader with prefetch capability
	readerSize    int64                   // Size of the volume
	readerCleanup func(context.Context)   // Stops the reader, bounded by its ctx
	readerOnce    sync.Once               // Ensures reader is created exactly once
	readerErr     error                   // Error from reader creation (if any)
	retention     Retention
	lifecycleMu   sync.Mutex // serializes acquire/release/idle teardown
	refCount      atomic.Int32
	lastAccessed  atomic.Int64 // Unix timestamp
}

// fsEntryTombstone marks an entry claimed for teardown. Once refCount holds
// this value no new stream can acquire the entry (see acquire), which is what
// makes cleanup safe against a concurrent Stream that already Load()ed the
// entry from the map.
const fsEntryTombstone = int32(-1 << 30)

// cleanup stops the entry's reader and waits for it to release its memory,
// bounded by ctx. An entry whose reader was never created has nothing to stop.
// The reader fields are cleared under lifecycleMu, since finalize may clean an
// entry that a stream still holds and releases concurrently; the stop itself
// runs outside the lock.
func (fe *fsEntry) cleanup(ctx context.Context) {
	fe.lifecycleMu.Lock()
	stop := fe.readerCleanup
	fe.readerCleanup = nil
	fe.reader = nil
	fe.lifecycleMu.Unlock()
	if stop != nil {
		stop(ctx)
	}
}

// acquire takes a reference unless the entry has been claimed for teardown.
func (fe *fsEntry) acquire() bool {
	fe.lifecycleMu.Lock()
	defer fe.lifecycleMu.Unlock()
	n := fe.refCount.Load()
	if n < 0 {
		return false
	}
	fe.refCount.Store(n + 1)
	return true
}

// claimForCleanup atomically claims an idle (refCount == 0) entry for
// teardown, fencing out any future acquire.
func (fe *fsEntry) claimForCleanup() bool {
	fe.lifecycleMu.Lock()
	defer fe.lifecycleMu.Unlock()
	return fe.refCount.CompareAndSwap(0, fsEntryTombstone)
}

// release drops one handle reference. Delivery readers shed resident extents
// when the final downstream handle closes, while keeping metadata warm until
// the ordinary idle janitor removes the entry.
func (fe *fsEntry) release() {
	fe.lifecycleMu.Lock()
	defer fe.lifecycleMu.Unlock()
	if fe.refCount.Add(-1) != 0 || fe.retention != RetentionDelivery {
		return
	}
	if releaser, ok := fe.reader.(interface{ ReleaseIdleDelivery() }); ok {
		releaser.ReleaseIdleDelivery()
	}
}

// getOrCreateReader returns the shared reader, creating it lazily on first use.
// Uses [sync.Once] to ensure the reader is created exactly once even under concurrent access.
func (fe *fsEntry) getOrCreateReader() (fs.PrefetchableReaderAt, int64, error) {
	fe.readerOnce.Do(func() {
		var readerAt fs.PrefetchableReaderAt
		var size int64
		var cleanup func(context.Context)
		var err error

		// Single volume optimization - skip multi-volume overhead
		if len(fe.volumes) == 1 {
			readerAt, size, cleanup, err = fe.fs.CreateReaderAtForVolume(fe.volumes[0])
		} else {
			// Multi-volume case - need to create reader differently
			// For now, fall back to io.ReaderAt (no prefetch for multi-volume)
			var plainReaderAt io.ReaderAt
			var closeFiles func()
			plainReaderAt, size, closeFiles, err = fe.fs.CreateReaderAt()
			if err != nil {
				fe.readerErr = err
				return
			}
			// File.Close starts each volume reader's shutdown without waiting; the
			// pools' group waits for them.
			cleanup = func(context.Context) { closeFiles() }
			// Wrap in a no-op prefetchable reader
			readerAt = &noPrefetchReader{ReaderAt: plainReaderAt}
		}

		if err != nil {
			fe.readerErr = err
			return
		}

		fe.lifecycleMu.Lock()
		fe.reader = readerAt
		fe.readerSize = size
		fe.readerCleanup = cleanup
		fe.lifecycleMu.Unlock()
	})

	if fe.readerErr != nil {
		return nil, 0, fe.readerErr
	}
	// cleanup() nils the reader after the Once has fired; a caller racing a
	// shutdown-path cleanup must get an error, not a nil interface.
	fe.lifecycleMu.Lock()
	readerAt := fe.reader
	fe.lifecycleMu.Unlock()
	if readerAt == nil {
		return nil, 0, fmt.Errorf("reader has been closed")
	}
	return readerAt, fe.readerSize, nil
}

// noPrefetchReader wraps [io.ReaderAt] for cases where prefetch isn't available.
type noPrefetchReader struct {
	io.ReaderAt
}

func (n *noPrefetchReader) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	nr, err := n.ReaderAt.ReadAt(p, off)
	if ctxErr := ctx.Err(); ctxErr != nil && nr == 0 {
		return 0, ctxErr
	}
	return nr, err
}

func (n *noPrefetchReader) Prefetch(_ context.Context, _, _ int64) {
	// No-op for multi-volume readers
}

// OpenCursor returns a pass-through cursor: multi-volume readers have no
// shared prefetch/eviction state to isolate per consumer.
func (n *noPrefetchReader) OpenCursor() reader.ReadCursor {
	return passthroughCursor{r: n}
}

type passthroughCursor struct {
	r fs.PrefetchableReaderAt
}

func (c passthroughCursor) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return c.r.ReadAtContext(ctx, p, off)
}
func (c passthroughCursor) Prefetch(ctx context.Context, off, length int64) {
	c.r.Prefetch(ctx, off, length)
}
func (c passthroughCursor) FollowReadAhead(*reader.ReadAhead) {}
func (c passthroughCursor) Close()                            {}

type contextSectionReader struct {
	ctx   context.Context
	r     reader.ReadCursor
	base  int64
	limit int64
	off   int64
}

func newContextSectionReader(ctx context.Context, r reader.ReadCursor, off, length int64) *contextSectionReader {
	return &contextSectionReader{
		ctx:   ctx,
		r:     r,
		base:  off,
		limit: length,
	}
}

func (r *contextSectionReader) Read(p []byte) (int, error) {
	if r.off >= r.limit {
		return 0, io.EOF
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	remaining := r.limit - r.off
	if int64(len(p)) > remaining {
		p = p[:int(remaining)]
	}
	n, err := r.r.ReadAtContext(r.ctx, p, r.base+r.off)
	r.off += int64(n)
	if errors.Is(err, io.EOF) && r.off < r.limit {
		return n, io.ErrUnexpectedEOF
	}
	if err == nil && r.off >= r.limit {
		return n, io.EOF
	}
	return n, err
}

type Usenet struct {
	// g is the usenet service's group: the service's components and tasks run on it.
	g *task.Group
	// work is the group of the idle sweep and entry creation; it is the newest
	// child, so it stops first.
	work                     *task.Group
	bufferPools              *reader.Pools
	nntp                     *nntp.Client
	fetchScheduler           *reader.FetchScheduler
	logger                   zerolog.Logger
	manifests                *meta.Store
	streamSettings           config.Usenet // fixed at creation: buffers and pipelining
	processingMaxConnections int           // Connections allocated per NZB download
	prefetchSize             int64         // Streaming prefetch size in bytes
	failedFiles              *xsync.Map[string, failedFile]

	fs *xsync.Map[string, *fsEntry]
}

type Retention = reader.Retention

const (
	RetentionWindow   = reader.RetentionWindow
	RetentionRewind   = reader.RetentionRewind
	RetentionDelivery = reader.RetentionDelivery
)

// fsKey identifies a file independently of its retention tier.
func fsKey(nzoID, filename string) string {
	buf := make([]byte, len(nzoID)+2+len(filename))
	n := copy(buf, nzoID)
	buf[n] = ':'
	buf[n+1] = ':'
	copy(buf[n+2:], filename)
	return string(buf)
}

func New(
	g *task.Group, cfg *config.Config, manifests *meta.Store, logs *logger.Factory, opts ...nntp.ClientOption,
) (*Usenet, error) {
	if g == nil || manifests == nil {
		return nil, errors.New("usenet: a service group and a manifest store are required")
	}
	usenetConfig := cfg.Usenet
	if len(usenetConfig.Providers) == 0 {
		return nil, fmt.Errorf("no usenet providers configured")
	}
	// Disk rewind files are session-scoped; clear any left by an interrupted run.
	if clearErr := clearStaleStreamCache(strings.TrimSpace(usenetConfig.DiskPath)); clearErr != nil {
		return nil, clearErr
	}

	processingMaxConns := usenetConfig.ProcessingMaxConnections
	if processingMaxConns <= 0 {
		processingMaxConns = config.DefaultProcessingMaxConnections
	}
	prefetchSize, err := config.ParseSize(usenetConfig.ReadAhead)
	if err != nil {
		prefetchSize = defaultReadAhead
	}

	parts, err := buildParts(g, cfg, logs, opts)
	if err != nil {
		return nil, err
	}

	u := &Usenet{
		g:                        g,
		work:                     parts.work,
		bufferPools:              parts.pools,
		nntp:                     parts.client,
		streamSettings:           usenetConfig,
		fetchScheduler:           parts.scheduler,
		logger:                   logs.New("usenet"),
		manifests:                manifests,
		processingMaxConnections: processingMaxConns,
		prefetchSize:             prefetchSize,
		fs:                       xsync.NewMap[string, *fsEntry](),
		failedFiles:              xsync.NewMap[string, failedFile](),
	}

	if startErr := u.startTasks(); startErr != nil {
		parts.stop()
		return nil, startErr
	}
	return u, nil
}

// startTasks starts the service's own tasks: the idle sweep on the work group,
// and finalize on the service group.
func (u *Usenet) startTasks() error {
	if err := u.work.Go("idle-sweep", u.cleanupIdleFS); err != nil {
		return fmt.Errorf("start idle sweep: %w", err)
	}
	if err := u.g.Go("finalize", u.finalize); err != nil {
		return fmt.Errorf("start finalize: %w", err)
	}
	return nil
}

// finalize is the service group's own task. It runs once every child group
// has stopped, so no stream, entry creation or reader is left: it removes the
// entries from the map, stops their readers (already done, so each wait ends at
// once). It is the single owner of that teardown.
//
// A rushed stop (its deadline already passed) cancels finalize together with
// the children, so it first waits for the work group: an entry creator still
// holding its lease stores its entry before the map is collected. The service
// group's own stop waits for the work group anyway, so this adds no wait.
func (u *Usenet) finalize(ctx context.Context) error {
	<-ctx.Done()
	<-u.work.Done()
	u.logger.Info().Msg("Closing Usenet")

	entries := make([]*fsEntry, 0, u.fs.Size())
	u.fs.Range(func(_ string, entry *fsEntry) bool {
		entries = append(entries, entry)
		return true
	})
	u.fs.Clear()
	var cleanup sync.WaitGroup
	for _, entry := range entries {
		cleanup.Go(func() { entry.cleanup(ctx) })
	}
	cleanup.Wait()

	u.logger.Info().Msg("Usenet closed")
	return nil
}

// parts are the components New builds, each on its own child of the service
// group.
type parts struct {
	made      []*task.Group // in creation order
	client    *nntp.Client
	scheduler *reader.FetchScheduler
	pools     *reader.Pools
	work      *task.Group
}

// child makes the named child of g and remembers it for stop.
func (p *parts) child(g *task.Group, name string) *task.Group {
	child := g.Child(name)
	p.made = append(p.made, child)
	return child
}

// stop stops the children made so far, newest first, waiting for each. It
// undoes a failed New, before any work has run on them.
func (p *parts) stop() {
	for _, child := range slices.Backward(p.made) {
		child.Close()
		<-child.Done()
	}
}

// buildParts creates the nntp, scheduler, pools and work children of g, in
// that order: stop runs the other way. On error the children made so far are
// stopped.
func buildParts(
	g *task.Group,
	cfg *config.Config,
	logs *logger.Factory,
	opts []nntp.ClientOption,
) (*parts, error) {
	p := &parts{}
	client, err := nntp.NewClient(p.child(g, "nntp"), cfg, logs.New("nntp-client"), opts...)
	if err != nil {
		p.stop()
		return nil, err
	}
	p.client = client

	scheduler, err := reader.NewFetchScheduler(p.child(g, "scheduler"), streamWorkers(cfg.Usenet.Providers))
	if err != nil {
		p.stop()
		return nil, fmt.Errorf("create fetch scheduler: %w", err)
	}
	p.scheduler = scheduler

	pools, err := reader.NewPools(p.child(g, "pools"), cfg.Usenet.BufferMemoryBytes())
	if err != nil {
		p.stop()
		return nil, fmt.Errorf("create buffer pools: %w", err)
	}
	p.pools = pools

	p.work = p.child(g, "work")
	return p, nil
}

const reservedConnectionShare = 4

func streamWorkers(providers []config.UsenetProvider) int {
	var primary, backup int
	for _, p := range providers {
		if p.Backup {
			backup += p.MaxConnections
		} else {
			primary += p.MaxConnections
		}
	}
	total := primary
	if total == 0 {
		total = backup
	}
	return max(total-total/reservedConnectionShare, 1)
}

// clearStaleStreamCache removes rewind files ("cache-*") left in dir by an
// interrupted run. An empty dir means no disk cache is configured.
func clearStaleStreamCache(dir string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create Usenet stream cache: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read Usenet stream cache: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "cache-") {
			continue
		}
		if removeErr := os.RemoveAll(filepath.Join(dir, entry.Name())); removeErr != nil {
			return fmt.Errorf("clear stale Usenet stream cache %q: %w", entry.Name(), removeErr)
		}
	}
	return nil
}

// buildEntry builds an fs entry for one file; the caller holds the work lease.
func (u *Usenet) buildEntry(
	file *meta.File,
	prefetchSize int64,
	retention Retention,
	extra ...fs.Option,
) (*fsEntry, error) {
	volumes := fileVolumes(file)
	if len(volumes) == 0 {
		return nil, fmt.Errorf("no volumes available for file %s", file.Name)
	}

	usenetFS, err := fs.NewFS(
		u.bufferPools.Context(),
		u.nntp,
		prefetchSize,
		volumes,
		u.logger,
		append([]fs.Option{
			fs.WithRetention(retention),
			fs.WithFetchScheduler(u.fetchScheduler),
			fs.WithPools(u.bufferPools),
			fs.WithBodyPipelineDepth(u.streamSettings.BodyPipelineDepth),
			fs.WithDiskPath(u.streamSettings.DiskPath),
		}, extra...)...,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create usenet FS: %w", err)
	}

	return &fsEntry{
		fs:        usenetFS,
		volumes:   volumes,
		retention: retention,
	}, nil
}

type Source struct {
	MetaID string
	FileID string
	Files  []store.LibraryFileSnapshot
}

func (s Source) key() string { return fsKey(s.MetaID, s.FileID) }

func (u *Usenet) resolve(source Source) (*meta.File, error) {
	manifest, err := u.manifests.Read(source.MetaID)
	if err != nil {
		return nil, fmt.Errorf("metadata load failed: %w: %w", err, customerror.ErrUsenetManifestInvalid)
	}
	file, found := runtime.MatchManifest(manifest, source.Files)[source.FileID]
	if !found {
		return nil, fmt.Errorf(
			"file %s not found in NZB %s: %w", source.FileID, source.MetaID, customerror.ErrUsenetManifestInvalid)
	}
	return &file, nil
}

func fileVolumes(file *meta.File) []*types.Volume {
	size := file.Size
	if size <= 0 {
		for _, segment := range file.Segments {
			size = max(size, segment.EndOffset+1)
		}
	}
	return []*types.Volume{{
		Name: file.Name, Size: size, Segments: file.Segments, IsEncrypted: file.Encrypted,
		EncryptionKey: file.EncryptionKey, EncryptionIV: file.EncryptionIV,
	}}
}

func retentionKey(baseKey string, retention Retention) string {
	switch retention {
	case RetentionRewind:
		return baseKey + "::rewind"
	case RetentionDelivery:
		return baseKey + "::delivery"
	case RetentionWindow:
		// default key
	}
	return baseKey + "::window"
}

// getOrCreateEntry returns the shared fsEntry for one file with a reference
// taken. The caller releases that same entry, by pointer, with releaseUsed.
func (u *Usenet) getOrCreateEntry(
	ctx context.Context,
	source Source,
	retention Retention,
) (*fsEntry, error) {
	key := retentionKey(source.key(), retention)

	// The lease covers both paths. Once the work group has stopped no entry
	// is handed out, not even one already in the map, since finalize is about
	// to stop its reader. On the slow path it spans the creation and the
	// store, so the work group's stop waits for both, and finalize (which
	// runs after it) finds every entry that was ever stored.
	leave, err := u.work.Enter("entry")
	if err != nil {
		return nil, fmt.Errorf("get entry for %s: %w", source.FileID, err)
	}
	defer leave()

	if failedErr := u.checkNotFailed(source.key()); failedErr != nil {
		return nil, failedErr
	}

	// Fast path: entry already exists and isn't being torn down. acquire() (a
	// CAS, not a blind Add) is what closes the race against cleanupIdleFS:
	// once the janitor claims an idle entry no new reference can be taken, so
	// a stream can never end up on an entry whose reader is being closed.
	if entry, ok := u.fs.Load(key); ok && entry.acquire() {
		entry.lastAccessed.Store(time.Now().Unix())
		return entry, nil
	}

	file, err := u.resolve(source)
	if err != nil {
		return nil, err
	}

	// Pre-checks
	if preStreamChecksErr := preStreamChecks(file); preStreamChecksErr != nil {
		return nil, preStreamChecksErr
	}

	newEntry, err := u.buildEntry(file, u.prefetchSize, retention)
	if err != nil {
		return nil, err
	}
	return u.storeEntry(ctx, key, newEntry)
}

// storeEntry publishes newEntry under key, or takes the entry another creator
// published first. It returns the entry with a reference taken.
func (u *Usenet) storeEntry(ctx context.Context, key string, newEntry *fsEntry) (*fsEntry, error) {
	for {
		actual, loaded := u.fs.LoadOrStore(key, newEntry)
		if !loaded {
			// We won the race - use our new entry
			if !newEntry.acquire() {
				return nil, fmt.Errorf("new file-system entry was claimed during creation")
			}
			newEntry.lastAccessed.Store(time.Now().Unix())
			return newEntry, nil
		}
		// Another goroutine created the entry first - use theirs.
		// Our newEntry was never used (readers are lazy), GC reclaims it.
		if actual.acquire() {
			actual.lastAccessed.Store(time.Now().Unix())
			return actual, nil
		}
		// The mapped entry is claimed for teardown; the janitor removes it
		// from the map immediately after claiming, so retry until our entry
		// can be stored.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if u.work.Context().Err() != nil {
			return nil, task.ErrStopped
		}
		goruntime.Gosched()
	}
}

// releaseUsed drops the reference acquire took and stamps the entry as just
// used. It acts on the entry the caller holds, never on whatever the map holds
// under the same key now.
func (fe *fsEntry) releaseUsed() {
	fe.lastAccessed.Store(time.Now().Unix())
	fe.release()
}

// cleanupIdleFS removes sessions with refCount=0 that haven't been used recently.
// It is the work group's idle-sweep task and ends with ctx.
func (u *Usenet) cleanupIdleFS(ctx context.Context) error {
	// Keep a warm reader through short pauses, then tear it down. Usenet segment
	// buffering is only for active latency hiding; stale buffers should disappear
	// quickly instead of behaving like a VFS cache.
	const idleThreshold = int64(120) // 2 minutes idle
	ticker := time.NewTicker(idleSweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		now := time.Now().Unix()

		u.fs.Range(func(key string, entry *fsEntry) bool {
			if entry.refCount.Load() == 0 {
				lastUsed := entry.lastAccessed.Load()
				if now-lastUsed > idleThreshold {
					// Claim before touching anything: the CAS fences out a
					// concurrent Stream that already Load()ed this entry from
					// the map (it will fail acquire() and create a fresh
					// entry). Delete from the map before the (potentially
					// slow) cleanup so waiting creators aren't stalled.
					if entry.claimForCleanup() {
						u.fs.Delete(key)
						entry.cleanup(ctx)
					}
				}
			}
			return true
		})
	}
}

func preStreamChecks(file *meta.File) error {
	if len(file.Segments) == 0 {
		return fmt.Errorf("file has no Segments: %s", file.Name)
	}
	return nil
}

type trackedCursor struct {
	reader.ReadCursor

	u          *Usenet
	failureKey string
}

func (c trackedCursor) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	c.u.coolingDown(c.failureKey)
	n, err := c.ReadCursor.ReadAtContext(ctx, p, off)
	if n > 0 {
		c.u.markRecovered(c.failureKey, off, int64(n))
	}
	if ctx.Err() == nil {
		c.u.markFailed(c.failureKey, err)
	}
	return n, err
}

// FileHandle is a pull-based handle over one usenet file, backed by the
// entry's shared reader through a private cursor. It holds the entry
// refcount for its lifetime (blocking idle teardown) and releases it on
// Close.
type FileHandle struct {
	u      *Usenet
	entry  *fsEntry
	cursor reader.ReadCursor
	reads  trackedCursor
	size   int64
	closed atomic.Bool
}

// OpenFile opens a pull-based handle for one file of an NZB. The returned
// handle must be Closed; it pins the underlying fs entry (and its reader)
// while open.
func (u *Usenet) OpenFile(ctx context.Context, source Source, retention Retention) (*FileHandle, error) {
	entry, err := u.getOrCreateEntry(ctx, source, retention)
	if err != nil {
		return nil, fmt.Errorf("failed to get or create file system: %w", err)
	}
	readerAt, size, err := entry.getOrCreateReader()
	if err != nil {
		entry.releaseUsed()
		return nil, fmt.Errorf("failed to get reader: %w", err)
	}
	cursor := readerAt.OpenCursor()
	if ahead := reader.ReadAheadFrom(ctx); ahead != nil {
		cursor.FollowReadAhead(ahead)
	}
	return &FileHandle{
		u:      u,
		entry:  entry,
		cursor: cursor,
		reads:  trackedCursor{ReadCursor: cursor, u: u, failureKey: source.key()},
		size:   size,
	}, nil
}

// Size returns the underlying volume size in bytes.
func (h *FileHandle) Size() int64 { return h.size }

// ReadAtContext reads at off through the handle's cursor. Article-not-found
// is surfaced as a permanent error and remembered, matching Stream.
func (h *FileHandle) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if h.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	h.entry.lastAccessed.Store(time.Now().Unix())
	n, err := h.reads.ReadAtContext(ctx, p, off)
	if err != nil && ctx.Err() != nil {
		return n, ctx.Err()
	}
	if ArticleMissing(err) {
		return n, customerror.NewArticleNotFoundError(err)
	}
	return n, err
}

// Prefetch queues a bounded read-ahead window from off without blocking.
func (h *FileHandle) Prefetch(ctx context.Context, off, length int64) {
	if h.closed.Load() {
		return
	}
	if h.u.prefetchSize > 0 && length > h.u.prefetchSize {
		length = h.u.prefetchSize
	}
	h.cursor.Prefetch(ctx, off, length)
}

// ReleaseCachedRange acknowledges that a downstream persistent cache has
// accepted an independent copy. It remains valid during the narrow interval
// between a body closing and its session publishing the final write.
func (h *FileHandle) ReleaseCachedRange(off, length int64) {
	if releaser, ok := h.cursor.(interface{ ReleaseCachedRange(int64, int64) }); ok {
		releaser.ReleaseCachedRange(off, length)
	}
}

// Close releases the cursor and the entry reference. Idempotent.
func (h *FileHandle) Close() error {
	if !h.closed.CompareAndSwap(false, true) {
		return nil
	}
	h.cursor.Close()
	h.entry.releaseUsed()
	return nil
}

// safeCopyBuffer copies from src to dst using buf, with context checking and
// validation of read counts to prevent panics from corrupted readers during shutdown.
func safeCopyBuffer(ctx context.Context, dst io.Writer, src io.Reader, buf []byte) error {
	if len(buf) == 0 {
		buf = make([]byte, bufferSize)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		nr, er := src.Read(buf)
		// A count outside the buffer would panic the slice below; corrupted
		// readers during shutdown have produced them.
		if nr < 0 || nr > len(buf) {
			return fmt.Errorf("reader returned invalid count %d (buffer size %d)", nr, len(buf))
		}
		if nr > 0 {
			if ew := writeChunk(dst, buf[:nr]); ew != nil {
				return ew
			}
		}
		if er != nil {
			if errors.Is(er, io.EOF) {
				return nil
			}
			return er
		}
	}
}

// writeChunk writes p and validates the count the writer reports.
func writeChunk(dst io.Writer, p []byte) error {
	nw, err := dst.Write(p)
	switch {
	case err != nil:
		return err
	case nw < 0 || nw > len(p):
		return fmt.Errorf("invalid write count: %d", nw)
	case nw != len(p):
		return io.ErrShortWrite
	}
	return nil
}

func (u *Usenet) Client() *nntp.Client { return u.nntp }

// Stats returns nntp statistics.
func (u *Usenet) Stats() map[string]any {
	stats := u.nntp.Stats()
	stats["readers"] = u.fs.Size()
	stats["buffers"] = u.bufferPools.Stats()
	return stats
}

func (u *Usenet) SpeedTest(ctx context.Context, providerID string, sample Source) nntp.SpeedTestResult {
	messageID := ""
	if file, err := u.resolve(sample); err == nil && len(file.Segments) > 0 {
		messageID = file.Segments[0].MessageID
	}
	return u.nntp.SpeedTest(ctx, providerID, messageID)
}

// GetSpeedTestResults returns all stored speed test results.
func (u *Usenet) GetSpeedTestResults() map[string]nntp.SpeedTestResult {
	return u.nntp.GetSpeedTestResults()
}
