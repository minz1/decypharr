package vfs

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/pkg/manager"
	dfsconfig "github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs/ranges"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/fs/reader"
)

type urgentRead struct {
	off    int64
	urgent bool
}

type urgencyBackend struct {
	bytesBackend

	mu    sync.Mutex
	reads []urgentRead
	seen  chan struct{}
}

func (b *urgencyBackend) OpenStreamUntrackedForCache(
	ctx context.Context,
	entry *storage.Entry,
	filename string,
	offset int64,
) (manager.StreamReader, error) {
	stream, err := b.bytesBackend.OpenStreamUntrackedForCache(ctx, entry, filename, 0)
	if err != nil {
		return nil, err
	}
	if _, err = stream.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return &urgencyStream{StreamReader: stream, backend: b, urgency: reader.PriorityFrom(ctx)}, nil
}

type urgencyStream struct {
	manager.StreamReader

	backend *urgencyBackend
	urgency *reader.Priority
}

func (s *urgencyStream) Read(p []byte) (int, error) {
	off, err := s.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	s.backend.mu.Lock()
	s.backend.reads = append(s.backend.reads, urgentRead{off: off, urgent: s.urgency.Waiting()})
	s.backend.mu.Unlock()
	n, err := s.StreamReader.Read(p)
	select {
	case s.backend.seen <- struct{}{}:
	default:
	}
	return n, err
}

func newRunItem(t *testing.T, backend Backend, entry *storage.Entry, filename string, size int64) *CacheItem {
	t.Helper()
	cfg := dfsconfig.DefaultFuseConfig()
	cfg.CacheDir = t.TempDir()
	cfg.CacheCleanupInterval = time.Hour
	cfg.ReadAheadSize = 32 << 20
	cache, err := NewCache(newTestGroup(t), backend, cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	item, err := cache.GetItem(entry, filename, size)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func runEntry(filename string, size int64) *storage.Entry {
	return &storage.Entry{
		InfoHash: "hash",
		Name:     "Movie",
		Files:    map[string]*storage.File{filename: {Name: filename, Size: size}},
	}
}

func TestSourceIsUrgentOnlyWhileAReaderWaits(t *testing.T) {
	t.Parallel()
	const (
		filename = "movie.mkv"
		fileSize = 32 << 20
	)
	backend := &urgencyBackend{seen: make(chan struct{}, 1)}
	backend.content = make([]byte, fileSize)
	backend.entry = runEntry(filename, fileSize)
	item := newRunItem(t, backend, backend.entry, filename, fileSize)

	req := ranges.Range{Pos: 8 << 20, Size: 128 << 10}
	if err := item.downloaders.Load().Download(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	filled := ranges.Range{Pos: req.Pos, Size: req.Size + minReadAhead}
	giveUp := time.After(10 * time.Second)
	for !item.HasRange(filled) {
		select {
		case <-backend.seen:
		case <-time.After(10 * time.Millisecond):
		case <-giveUp:
			t.Fatal("the window was not filled")
		}
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	var background int
	for _, read := range backend.reads {
		if want := read.off < req.End(); read.urgent != want {
			t.Errorf("source read at %d urgent = %t, want %t", read.off, read.urgent, want)
		}
		if !read.urgent {
			background++
		}
	}
	if background == 0 {
		t.Fatal("no source read filled the window")
	}
}

func TestParkedReaderRaisesTheDownloaderServingIt(t *testing.T) {
	t.Parallel()
	serving := &downloader{offset: 10 * testMiB, urgency: reader.NewReadAheadPriority()}
	other := &downloader{offset: 500 * testMiB, urgency: reader.NewReadAheadPriority()}
	dls := &Downloaders{
		dls:     []*downloader{serving, other},
		waiters: []waiter{{r: ranges.Range{Pos: 11 * testMiB, Size: 128 * testKiB}}},
	}
	dls.raiseServingLocked()
	if !serving.urgency.Waiting() {
		t.Error("the downloader about to serve a parked reader stayed in the background")
	}
	if other.urgency.Waiting() {
		t.Error("a parked reader raised a downloader that does not serve it")
	}
}

func TestHandlesKeepTheirOwnReadAhead(t *testing.T) {
	t.Parallel()
	const (
		filename = "movie.mkv"
		fileSize = 192 << 20
		step     = 1 << 20
		steps    = 6
		far      = 96 << 20
	)
	backend := &urgencyBackend{seen: make(chan struct{}, 1)}
	backend.content = make([]byte, fileSize)
	backend.entry = runEntry(filename, fileSize)
	item := newRunItem(t, backend, backend.entry, filename, fileSize)
	first, second := NewStreamingFile(item), NewStreamingFile(item)
	t.Cleanup(func() { _, _ = first.Close(), second.Close() })

	var readers sync.WaitGroup
	for start, file := range map[int64]*StreamingFile{0: first, far: second} {
		readers.Go(func() {
			buf := make([]byte, step)
			for i := range int64(steps) {
				if _, err := file.ReadAtContext(t.Context(), buf, start+i*step); err != nil {
					t.Error(err)
				}
			}
		})
	}
	readers.Wait()

	dls := item.downloaders.Load()
	dls.mu.Lock()
	defer dls.mu.Unlock()
	const want = steps * step
	for start, file := range map[int64]*StreamingFile{0: first, far: second} {
		if file.run.start != start || file.run.end != start+want {
			t.Errorf("run of the handle at %d = %d-%d, want %d-%d",
				start, file.run.start, file.run.end, start, start+want)
		}
		file.run.rate = 0
		if got := file.run.windowLocked(); got != readAheadRampFactor*want {
			t.Errorf("window of the handle at %d = %d, want %d", start, got, readAheadRampFactor*want)
		}
	}
}

func TestBackwardSeekStartsANewRun(t *testing.T) {
	t.Parallel()
	run := newReadRun()
	for pos := int64(0); pos < 40*testMiB; pos += testMiB {
		run.trackLocked(ranges.Range{Pos: pos, Size: testMiB})
	}
	run.trackLocked(ranges.Range{Pos: 38 * testMiB, Size: testMiB})
	if got := run.windowLocked(); got != readAheadRampFactor*40*testMiB {
		t.Fatalf("window after a reordered read = %d, want it kept", got)
	}
	run.trackLocked(ranges.Range{Pos: 10 * testMiB, Size: testMiB})
	if got := run.windowLocked(); got != minReadAhead {
		t.Fatalf("window after a seek back = %d, want %d", got, minReadAhead)
	}
}
