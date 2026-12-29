package vfs

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/pkg/manager"
	dfsconfig "github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs/ranges"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/fs/reader"
)

func newReadAheadDownloaders(t *testing.T) *Downloaders {
	t.Helper()
	return &Downloaders{
		item:          newTestItem(t, 1024*testMiB),
		chunkSize:     16 * testMiB,
		readAheadSize: 128 * testMiB,
		run:           newReadRun(),
	}
}

func (dls *Downloaders) windowAt(pos int64) int64 {
	r := ranges.Range{Pos: pos, Size: 128 * testKiB}
	dls.run.trackLocked(r)
	return dls.extendAndFindMissingRangeLocked(dls.run, r).End() - r.End()
}

func TestReadAheadGrowsWithSequentialRun(t *testing.T) {
	t.Parallel()
	dls := newReadAheadDownloaders(t)
	if got := dls.windowAt(0); got != minReadAhead {
		t.Fatalf("window on the first read = %d, want %d", got, minReadAhead)
	}
	for pos := int64(0); pos < 8*testMiB; pos += testMiB {
		dls.windowAt(pos)
	}
	if got, want := dls.windowAt(8*testMiB), readAheadRampFactor*(8*testMiB+128*testKiB); got != want {
		t.Fatalf("window after an 8MB run = %d, want %d", got, want)
	}
	if got := dls.windowAt(100 * testMiB); got != minReadAhead {
		t.Fatalf("window after a seek = %d, want %d", got, minReadAhead)
	}
	for pos := 100 * testMiB; pos < 140*testMiB; pos += testMiB {
		dls.windowAt(pos)
	}
	if got := dls.windowAt(140 * testMiB); got != dls.readAheadSize {
		t.Fatalf("window after a 40MB run = %d, want %d", got, dls.readAheadSize)
	}
	dls.item.opens.Store(2)
	if got := dls.windowAt(500 * testMiB); got != minReadAhead {
		t.Fatalf("window with two handles open = %d, want %d", got, minReadAhead)
	}
}

func TestReadAheadHoldsTimeAtTheReadRate(t *testing.T) {
	t.Parallel()
	dls := newReadAheadDownloaders(t)
	for pos := int64(0); pos < 40*testMiB; pos += testMiB {
		dls.windowAt(pos)
	}
	if got := dls.windowAt(40 * testMiB); got != dls.readAheadSize {
		t.Fatalf("window before the rate is known = %d, want %d", got, dls.readAheadSize)
	}
	dls.run.rate = 500 * testKiB
	if got, want := dls.windowAt(41*testMiB), 60*500*testKiB; got != want {
		t.Fatalf("window at 500KB/s = %d, want 60 seconds, %d", got, want)
	}
	dls.run.rate = 1
	if got := dls.windowAt(42 * testMiB); got != minReadAhead {
		t.Fatalf("window at 1 B/s = %d, want %d", got, minReadAhead)
	}
}

func TestReadRateFollowsReads(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dls := newReadAheadDownloaders(t)
		read := func(pos, size int64) {
			dls.run.trackLocked(ranges.Range{Pos: pos, Size: size})
		}
		read(0, testMiB)
		time.Sleep(2 * time.Second)
		read(testMiB, 3*testMiB)
		if got := dls.run.rate; got != 2*testMiB {
			t.Fatalf("rate = %d B/s, want %d", got, 2*testMiB)
		}
		read(500*testMiB, testMiB)
		if got := dls.run.rate; got != 2*testMiB {
			t.Fatalf("rate after a seek = %d B/s, want it kept", got)
		}
		time.Sleep(time.Second)
		read(501*testMiB, 6*testMiB)
		if got := dls.run.rate; got != 3*testMiB {
			t.Fatalf("smoothed rate = %d B/s, want %d", got, 3*testMiB)
		}
	})
}

type readAheadBackend struct {
	bytesBackend

	ahead chan *reader.ReadAhead
}

func (b *readAheadBackend) OpenStreamUntrackedForCache(
	ctx context.Context,
	entry *storage.Entry,
	filename string,
	offset int64,
) (manager.StreamReader, error) {
	b.ahead <- reader.ReadAheadFrom(ctx)
	return b.bytesBackend.OpenStreamUntrackedForCache(ctx, entry, filename, offset)
}

func TestSourceReadsAheadOnlyToTheCacheWindow(t *testing.T) {
	t.Parallel()
	const (
		filename = "movie.mkv"
		fileSize = 32 << 20
	)
	backend := &readAheadBackend{ahead: make(chan *reader.ReadAhead, 1)}
	backend.content = make([]byte, fileSize)
	backend.entry = &storage.Entry{
		InfoHash: "hash",
		Name:     "Movie",
		Files:    map[string]*storage.File{filename: {Name: filename, Size: fileSize}},
	}
	cfg := dfsconfig.DefaultFuseConfig()
	cfg.CacheDir = t.TempDir()
	cfg.CacheCleanupInterval = time.Hour
	cfg.ReadAheadSize = 16 << 20
	cache, err := NewCache(newTestGroup(t), backend, cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	item, err := cache.GetItem(backend.entry, filename, fileSize)
	if err != nil {
		t.Fatal(err)
	}
	dls := item.downloaders.Load()

	req := ranges.Range{Pos: 8 << 20, Size: 128 << 10}
	if downloadErr := dls.Download(t.Context(), req); downloadErr != nil {
		t.Fatal(downloadErr)
	}
	ahead := <-backend.ahead
	if ahead == nil {
		t.Fatal("the source got no read-ahead from the cache")
	}
	if got, want := ahead.End(), req.End()+minReadAhead; got != want {
		t.Fatalf("source read-ahead ends at %d, want %d", got, want)
	}

	next := ranges.Range{Pos: 9 << 20, Size: 1 << 20}
	if downloadErr := dls.Download(t.Context(), next); downloadErr != nil {
		t.Fatal(downloadErr)
	}
	dls.mu.Lock()
	extendErr := dls.ensureDownloaderLocked(dls.run, next, false)
	dls.mu.Unlock()
	if extendErr != nil {
		t.Fatal(extendErr)
	}
	if got, want := ahead.End(), next.End()+readAheadRampFactor*(2<<20); got != want {
		t.Fatalf("source read-ahead after 2MB ends at %d, want %d", got, want)
	}
}
