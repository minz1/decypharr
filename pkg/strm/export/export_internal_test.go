package export

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/strm"
)

func newTestReconciler(t *testing.T) *Reconciler {
	t.Helper()
	g := task.NewRoot(t.Context(), "test", zerolog.Nop())
	t.Cleanup(func() {
		g.Close()
		<-g.Done()
	})
	return newTestReconcilerOn(t, g)
}

func newTestReconcilerOn(t *testing.T, g *task.Group) *Reconciler {
	t.Helper()
	loaded, err := config.Load(t.TempDir(), config.MapEnv(nil))
	if err != nil {
		t.Fatal(err)
	}

	m := NewReconciler(g, config.NewStore(loaded), &shelf{}, nil, zerolog.Nop())

	cfg := m.config.Get()
	cfg.AppURL = "http://media.local:8282"
	cfg.Strm.Enabled = true
	cfg.Strm.Path = t.TempDir()
	noSidecars := false
	cfg.Strm.DownloadSidecars = &noSidecars
	return m
}

type shelf struct {
	mu      sync.Mutex
	entries []*library.Entry
}

func (s *shelf) Entries() []*library.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.entries)
}

func (s *shelf) EntryByFolder(folder string) (*library.Entry, bool) {
	for _, entry := range s.Entries() {
		if entry.Folder == folder {
			return entry, true
		}
	}
	return nil, false
}

func (s *shelf) set(entries ...*library.Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = entries
}

func shelfOf(t *testing.T, m *Reconciler) *shelf {
	t.Helper()
	held, ok := m.library.(*shelf)
	if !ok {
		t.Fatal("the reconciler has no test library")
	}
	return held
}

func (s *shelf) Entry(itemID string) (*library.Entry, bool) {
	for _, entry := range s.Entries() {
		if entry.ID == itemID {
			return entry, true
		}
	}
	return nil, false
}

func testEntry(itemID, name string, files ...string) *library.Entry {
	held := make([]store.LibraryFileSnapshot, 0, len(files))
	for _, file := range files {
		sum := sha256.Sum256([]byte(itemID + "\x00" + file))
		held = append(held, store.LibraryFileSnapshot{
			ID: hex.EncodeToString(sum[:8]), Name: file, SizeBytes: 100,
		})
	}
	return library.NewEntry(store.LibraryItemSnapshot{ID: itemID, MountPath: "/mnt/__all__/" + name, Files: held})
}

func addStrmTestEntry(t *testing.T, m *Reconciler, itemID, name string, files ...string) *library.Entry {
	t.Helper()
	held := shelfOf(t, m)
	entry := testEntry(itemID, name, files...)
	held.mu.Lock()
	defer held.mu.Unlock()
	held.entries = append(held.entries, entry)
	return entry
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Golden-tree: seed the export tree with current, stale, orphaned, and
// foreign .strm files, then assert the sweep converges disk to the desired
// state and leaves foreign files alone.
func TestStrmSweepGoldenTree(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	cfg := m.config.Get()

	infohash := "aabbccddeeff00112233445566778899aabbccdd"
	entry := addStrmTestEntry(t, m, infohash, "Movie.2023.1080p", "Movie.2023.1080p.mkv")
	fileID := entry.Files[0].ID
	want := strm.FileURL(strm.BaseURL(cfg), cfg.Strm.Secret, infohash, fileID, "Movie.2023.1080p.mkv")

	unknown := strings.Repeat("00", 20)
	strmPath := filepath.Join(cfg.Strm.Path, "Movie.2023.1080p", "Movie.2023.1080p.strm")
	orphanPath := filepath.Join(cfg.Strm.Path, "Gone.2020", "Gone.2020.strm")
	foreignPath := filepath.Join(cfg.Strm.Path, "foreign.strm")

	// Stale content at the desired path (old signature on this server), an
	// orphan from a deleted entry, and a foreign file we must never touch.
	stale := strm.BaseURL(cfg) + "/stream/" + infohash + "/" + fileID + "/Movie.2023.1080p.mkv?s=deadbeef"
	mustWrite(t, strmPath, stale)
	mustWrite(
		t,
		orphanPath,
		strm.FileURL("http://media.local:8282", cfg.Strm.Secret, unknown, "0123456789abcdef", "Gone.mkv"),
	)
	mustWrite(t, foreignPath, "plex://movie/12345")

	rep, err := m.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) != 0 {
		t.Fatalf("sweep errors: %v", rep.Errors)
	}
	if got := mustRead(t, strmPath); got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
	if rep.Written != 1 || rep.Deleted != 1 {
		t.Errorf("written = %d, deleted = %d, want 1, 1", rep.Written, rep.Deleted)
	}
	if _, statErr := os.Stat(orphanPath); !os.IsNotExist(statErr) {
		t.Error("orphan not deleted")
	}
	if _, statErr := os.Stat(filepath.Dir(orphanPath)); !os.IsNotExist(statErr) {
		t.Error("empty orphan folder not pruned")
	}
	if got := mustRead(t, foreignPath); got != "plex://movie/12345" {
		t.Errorf("foreign file touched: %q", got)
	}

	// Convergence: a second sweep verifies everything and writes nothing.
	rep, err = m.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Written != 0 || rep.Deleted != 0 || rep.Verified != 1 {
		t.Errorf("second sweep written = %d, deleted = %d, verified = %d", rep.Written, rep.Deleted, rep.Verified)
	}
}

func TestStrmSweepDisabled(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	m.config.Get().Strm.Enabled = false

	if _, err := m.Sweep(context.Background()); err == nil {
		t.Fatal("sweep must refuse to run while disabled")
	}
}

// A repair that renames a file (new file ID) must replace the old .
func TestStrmSyncEntryRemovesStaleAfterRename(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	cfg := m.config.Get()

	infohash := "aabbccddeeff00112233445566778899aabbccdd"
	entry := addStrmTestEntry(t, m, infohash, "Show.S01", "Show.S01E01.mkv")

	rep := &Report{}
	m.syncEntry(context.Background(), entry.ID, rep)
	oldPath := filepath.Join(cfg.Strm.Path, entry.Folder, "Show.S01E01.strm")
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatal(err)
	}

	// Repair replaces the file under a new name.
	entry = testEntry(infohash, "Show.S01", "Show.S01E01.Repack.mkv")
	shelfOf(t, m).set(entry)
	m.syncEntry(context.Background(), entry.ID, rep)

	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Error("stale .strm for renamed file not removed")
	}
	newPath := filepath.Join(cfg.Strm.Path, entry.Folder, "Show.S01E01.Repack.strm")
	content := mustRead(t, newPath)
	named, ok := strm.ParseURL(content)
	if !ok || named.ItemID != infohash || named.FileID != entry.Files[0].ID {
		t.Errorf("new .strm content = %q", content)
	}
}

// Deleting an entry removes its files from the export tree without waiting
// for a sweep; the folder is pruned when empty.
func TestStrmRemoveEntry(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	cfg := m.config.Get()

	infohash := "aabbccddeeff00112233445566778899aabbccdd"
	entry := addStrmTestEntry(t, m, infohash, "Movie.2023", "Movie.2023.mkv")
	rep := &Report{}
	m.syncEntry(context.Background(), entry.ID, rep)

	dir := filepath.Join(cfg.Strm.Path, entry.Folder)
	if _, err := os.Stat(filepath.Join(dir, "Movie.2023.strm")); err != nil {
		t.Fatal(err)
	}

	// The remove runs as a task of the group; stopping the group waits for it.
	shelfOf(t, m).set()
	m.RemoveEntryAsync(entry)
	m.group.Close()
	<-m.group.Done()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("entry folder %s not removed: %v", dir, err)
	}
}

// Stopping the group waits for every async task and leaves none behind.
func TestReconcilerSnapshotEmptyAfterStop(t *testing.T) {
	t.Parallel()
	g := task.NewRoot(t.Context(), "test", zerolog.Nop())
	m := newTestReconcilerOn(t, g)
	entry := addStrmTestEntry(t, m, "aabbccddeeff00112233445566778899aabbccdd", "Movie.2023", "Movie.2023.mkv")

	m.SyncEntryAsync(entry)
	m.SweepAsync("test")
	m.RemoveEntryAsync(entry)
	g.Close()
	<-g.Done()

	if got := g.Snapshot(); len(got) != 0 {
		t.Fatalf("tasks left after stop: %v", got)
	}
}

// Work asked for after the group stopped is dropped: nothing is written.
func TestAsyncWorkAfterStopNotRun(t *testing.T) {
	t.Parallel()
	g := task.NewRoot(t.Context(), "test", zerolog.Nop())
	m := newTestReconcilerOn(t, g)
	cfg := m.config.Get()
	entry := addStrmTestEntry(t, m, "aabbccddeeff00112233445566778899aabbccdd", "Movie.2023", "Movie.2023.mkv")
	g.Close()
	<-g.Done()

	m.SyncEntryAsync(entry)
	m.SweepAsync("test")

	if got := g.Snapshot(); len(got) != 0 {
		t.Fatalf("tasks started on a stopped group: %v", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.Strm.Path, entry.Folder)); !os.IsNotExist(err) {
		t.Fatalf("export folder written after stop: %v", err)
	}
}

// A remove refused by a stopped group still deletes the entry's signed .strm
// files and sidecars before it returns; a foreign .strm stays.
func TestRefusedRemoveDeletesInline(t *testing.T) {
	t.Parallel()
	g := task.NewRoot(t.Context(), "test", zerolog.Nop())
	m := newTestReconcilerOn(t, g)
	cfg := m.config.Get()
	infohash := "aabbccddeeff00112233445566778899aabbccdd"
	entry := addStrmTestEntry(t, m, infohash, "Movie.2023", "Movie.2023.mkv", "Movie.2023.srt", "Movie.2023.nfo")
	m.syncEntry(t.Context(), entry.ID, &Report{})
	dir := filepath.Join(cfg.Strm.Path, entry.Folder)
	sidecar := filepath.Join(dir, "Movie.2023.srt")
	foreign := filepath.Join(dir, "foreign.strm")
	resized := filepath.Join(dir, "Movie.2023.nfo")
	mustWrite(t, sidecar, strings.Repeat("s", int(entry.Files[1].SizeBytes)))
	mustWrite(t, resized, "written by somebody else")
	mustWrite(t, foreign, "plex://movie/12345")
	g.Close()
	<-g.Done()
	shelfOf(t, m).set()

	m.RemoveEntryAsync(entry)

	if _, err := os.Stat(filepath.Join(dir, "Movie.2023.strm")); !os.IsNotExist(err) {
		t.Errorf("signed .strm not removed: %v", err)
	}
	if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
		t.Errorf("sidecar not removed: %v", err)
	}
	if got := mustRead(t, resized); got != "written by somebody else" {
		t.Errorf("a file of another size was taken for the sidecar: %q", got)
	}
	if got := mustRead(t, foreign); got != "plex://movie/12345" {
		t.Errorf("foreign file touched: %q", got)
	}
}

func TestSidecarStreamIsCompleteBeforePublication(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"complete", "short"} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			reconciler := newTestReconciler(t)
			entry := addStrmTestEntry(t, reconciler, "entry", "entry", "movie.srt")
			entry.Files[0].SizeBytes = 8
			file, ctx := entry.Files[0], t.Context()
			reconciler.openStream = func(
				gotCtx context.Context, gotEntry *library.Entry, filename string,
			) (io.ReadCloser, error) {
				if gotCtx != ctx || gotEntry != entry || filename != file.Name {
					t.Error("stream request lost its context or identity")
				}
				return io.NopCloser(strings.NewReader(body)), nil
			}
			dir := filepath.Join(reconciler.config.Get().Strm.Path, entry.Folder)
			_, err := reconciler.syncSidecar(ctx, entry.ID, file)
			if body == "complete" {
				assertSidecarPublished(t, filepath.Join(dir, file.Name), body, err)
				return
			}
			assertSidecarRejected(t, dir, err)
		})
	}
}

func assertSidecarPublished(t *testing.T, dest, body string, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, dest); got != body {
		t.Fatalf("sidecar = %q", got)
	}
}

func assertSidecarRejected(t *testing.T, dir string, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("short sidecar was accepted")
	}
	if left, readErr := os.ReadDir(dir); readErr != nil || len(left) != 0 {
		t.Fatalf("the short sidecar left %v, %v", left, readErr)
	}
}

// Provider-supplied entry and file names never place a .strm file outside
// the entry's folder.
func TestStrmSyncKeepsProviderNamesInsideExport(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	cfg := m.config.Get()
	root := t.TempDir()
	cfg.Strm.Path = filepath.Join(root, "export")

	parent := addStrmTestEntry(t, m, "aabbccddeeff00112233445566778899aabbccdd", "..", "parent.mkv")
	sibling := addStrmTestEntry(t, m, "bbbbccddeeff00112233445566778899aabbccdd", "Show", "../sibling.mkv")
	rep := &Report{}
	m.syncEntry(t.Context(), parent.ID, rep)
	m.syncEntry(t.Context(), sibling.ID, rep)

	for _, escaped := range []string{
		filepath.Join(root, "parent.strm"),
		filepath.Join(cfg.Strm.Path, "sibling.strm"),
	} {
		if _, err := os.Stat(escaped); !os.IsNotExist(err) {
			t.Errorf("%s was written outside its entry folder (stat: %v)", escaped, err)
		}
	}
	inside := filepath.Join(cfg.Strm.Path, parent.Folder, "parent.strm")
	if _, err := os.Stat(inside); err != nil {
		t.Errorf("entry named %q was not exported under its infohash: %v", "..", err)
	}
	if len(rep.Errors) == 0 {
		t.Error("the unsafe file name was not reported")
	}
}
