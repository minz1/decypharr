package vfs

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
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	"github.com/sirrobot01/decypharr/pkg/library/link"
	dfsconfig "github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
)

const (
	// fuseReadTimeout mirrors hanwen.ReadTimeout, the deadline of one FUSE
	// read; the backend package imports this one, so it cannot be imported.
	fuseReadTimeout = 120 * time.Second
	// fuseHeadroom is what a failing read must leave of the FUSE deadline to
	// answer with its real error rather than be timed out by the kernel side.
	fuseHeadroom = 20 * time.Second

	resilienceFile = "movie.mkv"
	resilienceItem = "hash"
	resilienceSize = int64(1 << 20)
	readLength     = 4096
)

// connReset is a transport failure as the HTTP client reports it.
func connReset() error {
	return fmt.Errorf("read tcp 10.0.0.2:51234->203.0.113.7:443: %w", syscall.ECONNRESET)
}

// scriptedStream is a stream whose every Read does what read says and which
// reports cause as the failure it is recovering from.
type scriptedStream struct {
	ctx     context.Context
	backend *scriptedBackend
}

func (s *scriptedStream) Read([]byte) (int, error) {
	s.backend.reads.Add(1)
	return 0, s.backend.read(s.ctx)
}

func (s *scriptedStream) Seek(offset int64, _ int) (int64, error) { return offset, nil }
func (s *scriptedStream) Close() error {
	if s.backend.onClose != nil {
		s.backend.onClose()
	}
	return nil
}
func (s *scriptedStream) Size() int64        { return resilienceSize }
func (s *scriptedStream) Prime() error       { return nil }
func (s *scriptedStream) LastFailure() error { return s.backend.cause }

var _ library.FailureReporter = (*scriptedStream)(nil)

// scriptedBackend opens scriptedStreams and counts opens and reads.
type scriptedBackend struct {
	read    func(ctx context.Context) error
	cause   error
	onClose func()

	opens atomic.Int32
	reads atomic.Int32
}

func (b *scriptedBackend) TrackStream(*library.Entry, string, string) string { return "stream" }
func (b *scriptedBackend) UntrackStream(string)                              {}

func (b *scriptedBackend) OpenStream(
	ctx context.Context, entry *library.Entry, filename string, offset int64, _ string,
) (library.StreamReader, error) {
	return b.OpenStreamUntrackedForCache(ctx, entry, filename, offset)
}

func (b *scriptedBackend) OpenStreamUntrackedForCache(
	ctx context.Context, _ *library.Entry, _ string, _ int64,
) (library.StreamReader, error) {
	b.opens.Add(1)
	return &scriptedStream{ctx: ctx, backend: b}, nil
}

// newResilienceItem is a cache item over backend, closed when the test ends.
func newResilienceItem(t *testing.T, backend Backend, entry *library.Entry) *CacheItem {
	t.Helper()
	cfg := dfsconfig.DefaultFuseConfig()
	cfg.CacheDir = t.TempDir()
	cfg.CacheCleanupInterval = time.Hour
	cache, err := NewCache(newTestGroup(t), backend, cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	item, err := cache.GetItem(entry, resilienceFile, resilienceSize)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func scriptedEntry() *library.Entry {
	return librarytest.Entry(resilienceItem, "Movie", librarytest.File(resilienceFile, resilienceSize))
}

// (c) A read whose own deadline ends while its stream is stuck recovering
// fails with that deadline and with the transport failure behind it.
func TestATimedOutReadNamesTheTransportFailure(t *testing.T) {
	t.Parallel()
	for name, cause := range map[string]error{"recovering": connReset(), "healthy": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &scriptedBackend{cause: cause, read: func(ctx context.Context) error {
					<-ctx.Done()
					return ctx.Err()
				}}
				item := newResilienceItem(t, backend, scriptedEntry())
				ctx, cancel := context.WithTimeout(t.Context(), fuseReadTimeout)
				defer cancel()

				_, err := item.ReadAtContext(ctx, make([]byte, readLength), 0)

				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("read = %v, want the read's deadline", err)
				}
				if cause != nil && !errors.Is(err, syscall.ECONNRESET) {
					t.Errorf("read = %v, want it to carry the transport failure %v", err, cause)
				}
				if cause == nil && strings.Contains(err.Error(), "last download failure") {
					t.Errorf("read = %v names a failure that never happened", err)
				}
			})
		})
	}
}

// A cause that carries a cancellation is quoted, not wrapped: it must not turn
// a timed-out read (ETIMEDOUT) into an interrupted one (EINTR).
func TestAnInterruptedReadKeepsItsOwnContextError(t *testing.T) {
	t.Parallel()
	cause := fmt.Errorf("stream stalled: %w", context.Canceled)
	err := interrupted(context.DeadlineExceeded, cause)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted = %v, want only the deadline in its chain", err)
	}
	if !strings.Contains(err.Error(), cause.Error()) {
		t.Errorf("interrupted = %v, want it to name %v", err, cause)
	}
	if bare := interrupted(context.Canceled, nil); !errors.Is(bare, context.Canceled) ||
		bare.Error() != context.Canceled.Error() {
		t.Errorf("interrupted with no cause = %v, want the bare context error", bare)
	}
}

// (b) A stream that spent its own recovery budget is not reopened or re-read
// by the cache: every read parked on it fails at once with the stream's error.
func TestASpentStreamRecoveryIsNotRunAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		spent := &library.RecoveryError{
			Err: link.NewRetryableError(connReset(), "stalled"), Attempts: 3, Refreshed: true,
		}
		giveUp := make(chan struct{})
		backend := &scriptedBackend{read: func(context.Context) error {
			<-giveUp
			return spent
		}}
		item := newResilienceItem(t, backend, scriptedEntry())

		errs := make([]error, 3)
		var readers sync.WaitGroup
		for i := range errs {
			readers.Go(func() { _, errs[i] = item.ReadAtContext(t.Context(), make([]byte, readLength), 0) })
		}
		synctest.Wait() // every reader is parked on the one stream
		begin := time.Now()
		close(giveUp)
		readers.Wait()
		synctest.Wait()

		for i, err := range errs {
			if !errors.Is(err, spent) {
				t.Errorf("read %d = %v, want the spent recovery", i, err)
			}
		}
		if opens, reads := backend.opens.Load(), backend.reads.Load(); opens != 1 || reads != 1 {
			t.Errorf("the stream was opened %d and read %d times, want once each", opens, reads)
		}
		if elapsed := time.Since(begin); elapsed != 0 {
			t.Errorf("the reads waited %s more for a recovery that was already spent", elapsed)
		}
	})
}

func TestDirectStreamFileDoesNotRerunASpentRecovery(t *testing.T) {
	t.Parallel()
	spent := &library.RecoveryError{Err: link.NewRetryableError(connReset(), "stalled"), Attempts: 3}
	src := &failingSource{err: spent}
	f := &DirectStreamFile{src: src, filename: "test.bin", size: 1024, retries: 3}
	if _, err := f.ReadAtContext(t.Context(), make([]byte, 16), 0); !errors.Is(err, spent) {
		t.Fatalf("err = %v, want the spent recovery", err)
	}
	if got := src.opens.Load(); got != 1 {
		t.Errorf("%d opens, want 1", got)
	}
}

// cdn serves a file by Range, except on URLs dead says are blackholed: those
// accept the request and never answer.
type cdn struct {
	data []byte
	dead func(url string) bool

	mu   sync.Mutex
	hits map[string]int
}

func (c *cdn) RoundTrip(req *http.Request) (*http.Response, error) {
	url := req.URL.String()
	c.mu.Lock()
	c.hits[url]++
	c.mu.Unlock()
	if c.dead(url) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	start, end := byteRange(req.Header.Get("Range"), int64(len(c.data)))
	return &http.Response{
		StatusCode: http.StatusPartialContent, Header: http.Header{}, Request: req,
		Body: io.NopCloser(bytes.NewReader(c.data[start:end])),
	}, nil
}

func (c *cdn) hitsOn(url string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[url]
}

func (c *cdn) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, hits := range c.hits {
		total += hits
	}
	return total
}

func byteRange(header string, size int64) (int64, int64) {
	first, last, _ := strings.Cut(strings.TrimPrefix(header, "bytes="), "-")
	start, _ := strconv.ParseInt(first, 10, 64)
	end := size
	if inclusive, err := strconv.ParseInt(last, 10, 64); err == nil {
		end = min(inclusive+1, size)
	}
	return start, end
}

// cdnProvider is a debrid account that hands out a fresh CDN URL for the file
// on every unrestrict.
type cdnProvider struct {
	filesJSON string
	served    atomic.Int32
}

func (p *cdnProvider) Provider() string  { return librarytest.Provider }
func (p *cdnProvider) AccountID() string { return librarytest.Provider }

func (p *cdnProvider) Submit(context.Context, provider.SubmitRequest) provider.SubmitResult {
	return provider.SubmitResult{}
}

func (p *cdnProvider) Poll(_ context.Context, placement outcome.PlacementContext) provider.PollResult {
	return provider.PollResult{Observation: outcome.Ready(placement), FilesJSON: p.filesJSON}
}

func (p *cdnProvider) List(context.Context) provider.ListResult { return provider.ListResult{} }

func (p *cdnProvider) ResolveLink(
	_ context.Context, placement outcome.PlacementContext, locator string,
) (string, outcome.Observation) {
	return fmt.Sprintf("http://cdn/%s?v=%d", locator, p.served.Add(1)), outcome.Ready(placement)
}

func (p *cdnProvider) DeleteTorrent(_ context.Context, placement outcome.PlacementContext) outcome.Observation {
	return outcome.Ready(placement)
}

const firstCDNURL = "http://cdn/locator?v=1"

// cdnRig is the real library and cache streaming one debrid file from a CDN.
type cdnRig struct {
	cdn      *cdn
	provider *cdnProvider
	item     *CacheItem

	mu     sync.Mutex
	broken []string
}

func newCDNRig(t *testing.T, dead func(url string) bool) *cdnRig {
	t.Helper()
	filesJSON, err := provider.EncodeFiles([]provider.File{
		{Name: resilienceFile, Path: resilienceFile, Size: resilienceSize, Link: "locator"},
	})
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, resilienceSize)
	for i := range data {
		data[i] = byte(i*31 + 7)
	}
	rig := &cdnRig{
		cdn:      &cdn{data: data, dead: dead, hits: map[string]int{}},
		provider: &cdnProvider{filesJSON: filesJSON},
	}
	lib, _ := librarytest.Open(t, library.Config{
		Links: library.NewLinks(
			[]library.LinkAccount{{Client: rig.provider, Lifetime: time.Hour}}, nil, zerolog.Nop()),
		StreamClient: &http.Client{Transport: rig.cdn},
		OnBroken:     rig.report,
	}, librarytest.Item(resilienceItem, "Movie", librarytest.File(resilienceFile, resilienceSize)))
	entry, found := lib.Entry(resilienceItem)
	if !found {
		t.Fatal("the item is not in the library")
	}
	rig.item = newResilienceItem(t, lib, entry)
	return rig
}

func (r *cdnRig) report(itemID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.broken = append(r.broken, itemID)
}

func (r *cdnRig) reports() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.broken)
}

// read reads the first block from n readers at once under one FUSE deadline.
func (r *cdnRig) read(t *testing.T, n int) ([][]byte, []error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), fuseReadTimeout)
	defer cancel()
	got, errs := make([][]byte, n), make([]error, n)
	var readers sync.WaitGroup
	for i := range n {
		readers.Go(func() {
			got[i] = make([]byte, readLength)
			_, errs[i] = r.item.ReadAtContext(ctx, got[i], 0)
		})
	}
	readers.Wait()
	return got, errs
}

// (a) Through the cache, a blackholed CDN edge is retried once, the link is
// rotated, and every parked read completes well inside the FUSE deadline.
func TestTheCacheRotatesADeadEdgeWithinTheReadDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rig := newCDNRig(t, func(url string) bool { return url == firstCDNURL })
		begin := time.Now()
		got, errs := rig.read(t, 3)
		elapsed := time.Since(begin)

		for i, err := range errs {
			if err != nil || !bytes.Equal(got[i], rig.cdn.data[:readLength]) {
				t.Fatalf("read %d = %v, want the first block", i, err)
			}
		}
		if hits := rig.cdn.hitsOn(firstCDNURL); hits != 2 {
			t.Errorf("the dead edge was asked %d times, want 2: the attempt and one retry", hits)
		}
		if served := rig.provider.served.Load(); served != 2 {
			t.Errorf("the provider unrestricted %d links, want 2: the first and one rotation", served)
		}
		if elapsed+fuseHeadroom > fuseReadTimeout {
			t.Errorf("recovered after %s, too close to the %s FUSE deadline", elapsed, fuseReadTimeout)
		}
		if broken := rig.reports(); len(broken) != 0 {
			t.Errorf("a stream that recovered reported %v broken", broken)
		}
	})
}

// (b)+(d) Through the cache, a file whose every edge is dead costs one
// bounded recovery however many reads wait on it: they all fail with the
// real cause before the FUSE deadline, and the item is reported once, also
// when it is read again.
func TestTheCacheGivesUpOnADeadFileOnceAndReportsIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rig := newCDNRig(t, func(string) bool { return true })
		begin := time.Now()
		_, errs := rig.read(t, 3)
		elapsed := time.Since(begin)

		for i, err := range errs {
			if !library.RecoverySpent(err) || errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("read %d = %v, want the spent recovery, not the FUSE deadline", i, err)
			}
		}
		if hits := rig.cdn.total(); hits != 3 {
			t.Errorf("the CDN saw %d requests for three parked reads, want one recovery of 3", hits)
		}
		if served := rig.provider.served.Load(); served != 2 {
			t.Errorf("the provider unrestricted %d links, want 2", served)
		}
		if elapsed+fuseHeadroom > fuseReadTimeout {
			t.Errorf("gave up after %s, too close to the %s FUSE deadline", elapsed, fuseReadTimeout)
		}
		if broken := rig.reports(); !slices.Equal(broken, []string{resilienceItem}) {
			t.Fatalf("reported %v, want one report", broken)
		}

		if _, again := rig.read(t, 1); again[0] == nil {
			t.Fatal("a read of the dead file succeeded")
		}
		if broken := rig.reports(); len(broken) != 1 {
			t.Errorf("a repeated failure within the rest reported %v", broken)
		}
	})
}

// Fix #2: a read with a cached prefix is assigned to a downloader starting at
// its first missing byte (> w.r.Pos). When that downloader exhausts recovery,
// failServedWaitersLocked must match on the waiter's first missing byte and
// fail the waiter immediately instead of launching a second recovery cycle.
func TestSpentRecoveryWithCachedPrefixFailsWaiterImmediately(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		spent := &library.RecoveryError{
			Err: link.NewRetryableError(connReset(), "stalled"), Attempts: 3, Refreshed: true,
		}
		giveUp := make(chan struct{})
		backend := &scriptedBackend{read: func(context.Context) error {
			<-giveUp
			return spent
		}}
		item := newResilienceItem(t, backend, scriptedEntry())

		// Pre-populate the cached prefix [0, readLength).
		prefix := bytes.Repeat([]byte{0xAB}, readLength)
		if _, _, err := item.WriteAtNoOverwrite(prefix, 0); err != nil {
			t.Fatal(err)
		}

		// Read spans [cachedPrefix + missingSuffix], so the downloader starts
		// at readLength while w.r.Pos is 0.
		var readErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			_, readErr = item.ReadAtContext(t.Context(), make([]byte, 2*readLength), 0)
		})
		synctest.Wait()

		begin := time.Now()
		close(giveUp)
		wg.Wait()
		synctest.Wait()

		if !errors.Is(readErr, spent) {
			t.Fatalf("read = %v, want %v", readErr, spent)
		}
		if opens, reads := backend.opens.Load(), backend.reads.Load(); opens != 1 || reads != 1 {
			t.Errorf("opens=%d reads=%d, want 1 and 1 (must not launch a second downloader)", opens, reads)
		}
		if elapsed := time.Since(begin); elapsed != 0 {
			t.Errorf("elapsed = %s, want 0s", elapsed)
		}
	})
}

// Fix #3: closing the downloader, recording errors, and failing affected
// waiters happen inside one dls.mu critical section, with session.Close
// running after unlock. A concurrent kickWaiters racing with exit (here
// invoked directly during session.Close) must neither deadlock nor spawn a
// replacement downloader before the affected waiter is failed.
func TestConcurrentKickWaitersCannotSpawnReplacementDuringRecoveryExit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		spent := &library.RecoveryError{
			Err: link.NewRetryableError(connReset(), "stalled"), Attempts: 3, Refreshed: true,
		}
		giveUp := make(chan struct{})
		var closeKicks atomic.Int32
		backend := &scriptedBackend{read: func(context.Context) error {
			<-giveUp
			return spent
		}}
		item := newResilienceItem(t, backend, scriptedEntry())
		backend.onClose = func() {
			closeKicks.Add(1)
			item.downloaders.Load().kickWaiters()
		}

		var readErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			_, readErr = item.ReadAtContext(t.Context(), make([]byte, readLength), 0)
		})
		synctest.Wait()

		close(giveUp)
		wg.Wait()
		synctest.Wait()

		if !errors.Is(readErr, spent) {
			t.Fatalf("read = %v, want %v", readErr, spent)
		}
		if kicks := closeKicks.Load(); kicks != 1 {
			t.Errorf("session.Close kickWaiters count = %d, want 1", kicks)
		}
		if opens, reads := backend.opens.Load(), backend.reads.Load(); opens != 1 || reads != 1 {
			t.Errorf("opens=%d reads=%d, want 1 and 1 (concurrent kickWaiters spawned replacement)", opens, reads)
		}
	})
}

const (
	breakerFileSize = int64(16 << 20)
	breakerRangeB   = int64(8 << 20)
	breakerRangeC   = int64(12 << 20)
)

type rangedStream struct {
	ctx     context.Context
	backend *rangedBackend
	pos     int64
}

func (s *rangedStream) Read(p []byte) (int, error) {
	n, err := s.backend.read(s.ctx, s.pos, p)
	s.pos += int64(n)
	return n, err
}

func (s *rangedStream) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		s.pos = offset
	case io.SeekCurrent:
		s.pos += offset
	case io.SeekEnd:
		s.pos = breakerFileSize + offset
	}
	return s.pos, nil
}

func (s *rangedStream) Close() error { return nil }
func (s *rangedStream) Size() int64  { return breakerFileSize }
func (s *rangedStream) Prime() error { return nil }

type rangedBackend struct {
	read  func(ctx context.Context, pos int64, p []byte) (int, error)
	opens atomic.Int32
}

func (b *rangedBackend) TrackStream(*library.Entry, string, string) string { return "stream" }
func (b *rangedBackend) UntrackStream(string)                              {}

func (b *rangedBackend) OpenStream(
	ctx context.Context, entry *library.Entry, filename string, offset int64, _ string,
) (library.StreamReader, error) {
	return b.OpenStreamUntrackedForCache(ctx, entry, filename, offset)
}

func (b *rangedBackend) OpenStreamUntrackedForCache(
	ctx context.Context, _ *library.Entry, _ string, offset int64,
) (library.StreamReader, error) {
	b.opens.Add(1)
	return &rangedStream{ctx: ctx, backend: b, pos: offset}, nil
}

func newBreakerTestBackend(
	permErr error, wantB []byte, failA, releaseB <-chan struct{},
) *rangedBackend {
	return &rangedBackend{
		read: func(ctx context.Context, pos int64, p []byte) (int, error) {
			if pos < breakerRangeB {
				select {
				case <-failA:
					return 0, permErr
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}
			select {
			case <-releaseB:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
			rel := pos - breakerRangeB
			if rel < 0 || rel >= int64(len(wantB)) {
				return 0, io.EOF
			}
			return copy(p, wantB[rel:]), nil
		},
	}
}

func newSizedResilienceItem(t *testing.T, backend Backend, size int64) *CacheItem {
	t.Helper()
	entry := librarytest.Entry(resilienceItem, "Movie", librarytest.File(resilienceFile, size))
	cfg := dfsconfig.DefaultFuseConfig()
	cfg.CacheDir = t.TempDir()
	cfg.CacheCleanupInterval = time.Hour
	cache, err := NewCache(newTestGroup(t), backend, cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	item, err := cache.GetItem(entry, resilienceFile, size)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

// Fix #4: when downloader A fails permanently and trips the file-wide circuit
// breaker, kickWaiters must fail unserved waiters and block new downloader
// spawns, while keeping a concurrent waiter whose separate live downloader B
// is still fetching and succeeding on its range.
func TestCircuitBreakerDoesNotKillUnrelatedLiveDownloadersWaiter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		permErr := &library.RecoveryError{
			Err:      customerror.NewProviderStatusError(errors.New("file gone"), http.StatusNotFound).Permanent(),
			Attempts: 2,
		}
		wantB := bytes.Repeat([]byte{0x5A}, readLength)
		failA := make(chan struct{})
		releaseB := make(chan struct{})
		backend := newBreakerTestBackend(permErr, wantB, failA, releaseB)
		item := newSizedResilienceItem(t, backend, breakerFileSize)

		errACh := make(chan error, 1)
		errBCh := make(chan error, 1)
		bufB := make([]byte, readLength)

		var wg sync.WaitGroup
		wg.Go(func() {
			_, readErr := item.ReadAtContext(t.Context(), make([]byte, readLength), 0)
			errACh <- readErr
		})
		wg.Go(func() {
			_, readErr := item.ReadAtContext(t.Context(), bufB, breakerRangeB)
			errBCh <- readErr
		})
		synctest.Wait()

		if got := backend.opens.Load(); got != 2 {
			t.Fatalf("concurrent disjoint reads opened %d downloaders, want 2", got)
		}

		// Downloader A fails permanently and trips the circuit breaker.
		close(failA)
		errA := <-errACh
		synctest.Wait()

		if !errors.Is(errA, permErr) || !item.downloaders.Load().isCircuitOpen() {
			t.Fatalf("reader A = %v, circuitOpen=%v; want permErr and open circuit",
				errA, item.downloaders.Load().isCircuitOpen())
		}

		// Reader B's live downloader is still active, so Reader B must still be
		// waiting rather than killed by the breaker.
		select {
		case earlyErr := <-errBCh:
			t.Fatalf("reader B was killed early while its downloader was still live: %v", earlyErr)
		default:
		}

		// Any new/unserved read must fail immediately with the breaker error
		// without spawning a third downloader.
		if _, errC := item.ReadAtContext(t.Context(), make([]byte, readLength), breakerRangeC); errC == nil {
			t.Fatal("new unserved read succeeded while circuit breaker was open")
		}
		if got := backend.opens.Load(); got != 2 {
			t.Errorf("opens after rejected read C = %d, want 2", got)
		}

		// Downloader B finishes: Reader B must succeed with its bytes.
		close(releaseB)
		if errB := <-errBCh; errB != nil || !bytes.Equal(bufB, wantB) {
			t.Fatalf("reader B = %v (match=%v), want nil and matching bytes", errB, bytes.Equal(bufB, wantB))
		}
		wg.Wait()
		synctest.Wait()
	})
}
