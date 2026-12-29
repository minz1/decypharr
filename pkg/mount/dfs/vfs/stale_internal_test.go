package vfs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	dfsconfig "github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs/ranges"
)

func staleConfig(t *testing.T, uncached bool) *dfsconfig.FuseConfig {
	t.Helper()
	cfg := dfsconfig.DefaultFuseConfig()
	cfg.CacheDir, cfg.CacheCleanupInterval, cfg.CacheDiskSize = t.TempDir(), time.Hour, 1<<30
	cfg.DisableCache, cfg.Retries = uncached, 0
	return cfg
}

func replaceRelease(t *testing.T, held *library.Library, looked *library.FileInfo) {
	t.Helper()
	folder, err := held.GetTorrentEntry(looked.Parent())
	if err != nil {
		t.Fatal(err)
	}
	if err = held.RemoveEntry(t.Context(), folder, "upgraded"); err != nil {
		t.Fatal(err)
	}
	now, err := held.GetTorrentFile(looked.Parent(), looked.Name())
	if err != nil || now.ItemID() == looked.ItemID() {
		t.Fatalf("the path holds %+v, %v, want the other release", now, err)
	}
}

func TestAHandleGoesStaleWhenAnotherReleaseTakesItsPath(t *testing.T) {
	t.Parallel()
	const filename, size = "a.mkv", int64(1 << 20)
	for name, uncached := range map[string]bool{"cached": false, "direct": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			held := librarytest.New(t, librarytest.Item("one", "Movie", librarytest.File(filename, size)),
				librarytest.Item("two", "Movie", librarytest.File(filename, size)))
			m, err := NewManager(newTestGroup(t), held, staleConfig(t, uncached), logger.Discard())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = m.Close() })
			looked, err := held.GetTorrentFile("Movie", filename)
			if err != nil {
				t.Fatal(err)
			}
			opened, err := m.GetFile(looked)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = opened.Close() })

			replaceRelease(t, held, looked)

			if _, err = m.GetFile(looked); !errors.Is(err, syscall.ESTALE) {
				t.Errorf("opening the old lookup = %v, want ESTALE", err)
			}
			if _, err = opened.ReadAtContext(t.Context(), make([]byte, 16), 0); !errors.Is(err, syscall.ESTALE) {
				t.Errorf("reading the old handle = %v, want ESTALE", err)
			}
		})
	}
}

func TestTheCacheKeepsAnotherFilesBytesApart(t *testing.T) {
	t.Parallel()
	const filename, size = "a.mkv", int64(1 << 20)
	file := librarytest.File(filename, size)
	other := file
	other.ID = "other"
	larger := file
	larger.SizeBytes *= 2
	first := librarytest.Entry("hash", "Movie", file)
	backend := &bytesBackend{entry: first, content: make([]byte, 2*size)}
	cfg := staleConfig(t, false)
	open := func() *Cache {
		cache, err := NewCache(newTestGroup(t), backend, cfg, zerolog.Nop())
		if err != nil {
			t.Fatal(err)
		}
		return cache
	}
	fill := func(cache *Cache, entry *library.Entry, length int64) *CacheItem {
		t.Helper()
		item, err := cache.GetItem(entry, filename, length)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = item.WriteAtNoOverwrite(make([]byte, length), 0); err != nil {
			t.Fatal(err)
		}
		return item
	}
	whole := ranges.Range{Pos: 0, Size: size}

	cache := open()
	fill(cache, first, size)
	for name, entry := range map[string]*library.Entry{
		"another identity": librarytest.Entry("hash", "Movie", other),
		"another size":     librarytest.Entry("hash", "Movie", larger),
	} {
		if _, err := cache.GetItem(entry, filename, entry.Files[0].SizeBytes); !errors.Is(err, errOtherFile) {
			t.Errorf("%s shares the live item: %v", name, err)
		}
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.CacheDir, "hash", filename)); err != nil {
		t.Fatal(err)
	}

	same := open()
	item, err := same.GetItem(first, filename, size)
	if err != nil || !item.HasRange(whole) {
		t.Fatalf("the same file lost its cached bytes: %v", err)
	}
	if err = same.Close(); err != nil {
		t.Fatal(err)
	}

	replaced := open()
	t.Cleanup(func() { _ = replaced.Close() })
	item, err = replaced.GetItem(librarytest.Entry("hash", "Movie", other), filename, size)
	if err != nil {
		t.Fatal(err)
	}
	if missing := item.FindMissing(whole); missing != whole {
		t.Errorf("only %+v is missing, want nothing kept from the earlier file", missing)
	}
	if used := replaced.totalSize.Load(); used != 0 {
		t.Errorf("%d bytes still counted for the dropped file", used)
	}
}
