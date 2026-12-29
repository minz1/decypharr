package meta

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func crafted(tb testing.TB, store *Store, header, columns, ids []byte) []byte {
	tb.Helper()
	out := []byte{codecMagicV2}
	for _, region := range [][]byte{header, columns} {
		packed := store.codec.enc.EncodeAll(region, nil)
		out = append(binary.AppendUvarint(out, uint64(len(packed))), packed...)
	}
	return append(out, store.codec.enc.EncodeAll(ids, nil)...)
}

func headerWith(tail ...[]byte) []byte {
	header := encodeHeader(Manifest{ID: "crafted"})
	return slices.Concat(append([][]byte{header[:len(header)-2]}, tail...)...)
}

func TestReadBoundsWhatItAllocates(t *testing.T) {
	t.Parallel()
	const many = 1 << 23
	count := binary.AppendUvarint(nil, many)
	file := func(segments uint64) []byte { return binary.AppendUvarint(make([]byte, 13), segments) }
	for name, build := range map[string]func(store *Store) []byte{
		"a huge file count": func(store *Store) []byte {
			return crafted(t, store, headerWith(count, make([]byte, many)), nil, nil)
		},
		"an oversized header": func(store *Store) []byte {
			columns, ids := encodeSegments(nil)
			title := strings.Repeat("a", maxHeaderBytes)
			return crafted(t, store, encodeHeader(Manifest{ID: "crafted", Title: title}), columns, ids)
		},
		"a huge segment count": func(store *Store) []byte {
			header := headerWith([]byte{1}, file(maxSegments+1), []byte{1})
			return crafted(t, store, header, make([]byte, 1<<16), nil)
		},
		"too many segments across files": func(store *Store) []byte {
			header := headerWith([]byte{2}, file(maxSegments), file(maxSegments), []byte{1})
			return crafted(t, store, header, make([]byte, 2*maxSegments*minSegmentRecord), nil)
		},
		"too many header groups": func(store *Store) []byte {
			header := encodeHeader(Manifest{ID: "crafted", Groups: make([]string, maxGroups+1)})
			columns, ids := encodeSegments(nil)
			return crafted(t, store, header, columns, ids)
		},
		"too many file groups": func(store *Store) []byte {
			header := encodeHeader(Manifest{
				ID:    "crafted",
				Files: []File{{Name: "a.mkv", Groups: make([]string, maxGroups+1)}},
			})
			columns, ids := encodeSegments(nil)
			return crafted(t, store, header, columns, ids)
		},
	} {
		dir := t.TempDir()
		store := openStore(t, dir)
		data := build(store)
		if err := os.WriteFile(filepath.Join(dir, "crafted.meta"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := store.Read("crafted")
		runtime.ReadMemStats(&after)
		if _, corrupt := errors.AsType[*CorruptError](err); !corrupt {
			t.Errorf("%s: Read = %v, want corrupt", name, err)
		}
		if used := after.TotalAlloc - before.TotalAlloc; used > 256<<20 {
			t.Errorf("%s: Read allocated %d MiB", name, used>>20)
		}
	}
}

func TestReadRefusesAnOversizedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := openStore(t, dir)
	path := filepath.Join(dir, "huge.meta")
	if err := os.WriteFile(path, []byte{codecMagicV2}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxFileBytes+1); err != nil {
		t.Fatal(err)
	}
	_, err := store.Read("huge")
	if _, corrupt := errors.AsType[*CorruptError](err); !corrupt || !errors.Is(err, errTooLarge) {
		t.Fatalf("Read = %v, want too large", err)
	}
}

func TestWriteRefusesWhatReadWouldRefuse(t *testing.T) {
	t.Parallel()
	store := openStore(t, t.TempDir())
	for name, manifest := range map[string]Manifest{
		"too many files":       {ID: "big-files", Files: make([]File, maxFiles+1)},
		"too many groups":      {ID: "big-groups", Groups: make([]string, maxGroups+1)},
		"too many file groups": {ID: "big-file-groups", Files: []File{{Groups: make([]string, maxGroups+1)}}},
	} {
		if err := store.Write(manifest); !errors.Is(err, errTooLarge) {
			t.Errorf("%s: Write = %v, want too large", name, err)
		}
		if found, err := store.Exists(manifest.ID); found || err != nil {
			t.Errorf("%s: Exists = %v, %v", name, found, err)
		}
	}
}

func TestGCKeepsAReferencedIDThatLooksTemporary(t *testing.T) {
	t.Parallel()
	store := openStore(t, t.TempDir())
	ids := []string{"release.meta.tmp-v1", ".tmp-release.partial", "release.meta.tmp"}
	keep := map[string]bool{}
	for _, id := range ids {
		if err := store.Write(sample(id)); err != nil {
			t.Fatal(err)
		}
		keep[id] = true
	}
	removed, err := store.GCOrphans(t.Context(), keep, time.Hour, time.Now().Add(48*time.Hour))
	if err != nil || len(removed) != 0 {
		t.Fatalf("removed %v, %v", removed, err)
	}
}

func TestGCDoesNotDeleteAManifestWrittenWhileItRuns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := openStore(t, dir)
	if err := store.Write(sample("release")); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "release.meta"), old, old); err != nil {
		t.Fatal(err)
	}
	var writing sync.WaitGroup
	written := make(chan struct{})
	store.collecting = func(string) {
		writing.Go(func() {
			defer close(written)
			if err := store.Write(sample("release")); err != nil {
				t.Error(err)
			}
		})
		select {
		case <-written:
		case <-time.After(200 * time.Millisecond):
		}
	}
	if _, err := store.GCOrphans(t.Context(), map[string]bool{}, time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	writing.Wait()
	if found, err := store.Exists("release"); !found || err != nil {
		t.Fatalf("the manifest written during collection is gone: %v, %v", found, err)
	}
}

func TestGCDoesNotDeleteAnActiveTemporaryFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := openStore(t, dir)
	paused := make(chan string, 1)
	resume := make(chan struct{})
	store.beforeSync = func(tempPath string) {
		old := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(tempPath, old, old); err != nil {
			t.Error(err)
		}
		paused <- tempPath
		<-resume
	}
	var writing sync.WaitGroup
	var writeErr error
	writing.Go(func() {
		writeErr = store.Write(sample("in-flight"))
	})
	<-paused
	removed, err := store.GCOrphans(t.Context(), map[string]bool{}, time.Hour, time.Now())
	close(resume)
	writing.Wait()
	if err != nil || len(removed) != 0 {
		t.Fatalf("GC removed %v, err = %v", removed, err)
	}
	if writeErr != nil {
		t.Fatalf("Write failed during concurrent GC: %v", writeErr)
	}
	if found, existsErr := store.Exists("in-flight"); !found || existsErr != nil {
		t.Fatalf("manifest missing after write: %v, %v", found, existsErr)
	}
}
