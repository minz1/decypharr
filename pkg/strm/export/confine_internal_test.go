package export

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/strm"
)

const (
	testInfohash = "aabbccddeeff00112233445566778899aabbccdd"
	victimText   = "not yours to change"
)

func link(t *testing.T, target, path string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.Symlink(target, path)); err != nil {
		t.Fatal(err)
	}
}

func TestASweepWritesNothingThroughALinkedFile(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	cfg := m.config.Get()
	entry := addStrmTestEntry(t, m, testInfohash, "Movie", "Movie.mkv", "Movie.srt")
	entry.Files[1].SizeBytes = 4
	sidecars := true
	cfg.Strm.DownloadSidecars = &sidecars
	m.openStream = func(context.Context, *library.Entry, string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("subs")), nil
	}
	victim := filepath.Join(t.TempDir(), "victim")
	mustWrite(t, victim, victimText)
	dir := filepath.Join(cfg.Strm.Path, entry.Folder)
	for _, name := range []string{
		"Movie.strm", "Movie.srt", "Movie.srt.part", partialName(entry.Files[0].ID), partialName(entry.Files[1].ID),
	} {
		link(t, victim, filepath.Join(dir, name))
	}
	rep, err := m.Sweep(t.Context())
	if err != nil || len(rep.Errors) != 0 {
		t.Fatalf("Sweep = %+v, %v", rep, err)
	}
	if got := mustRead(t, victim); got != victimText {
		t.Fatalf("a sweep wrote %q outside the export folder", got)
	}
	for name, want := range map[string]string{"Movie.strm": "http://media.local:8282/stream/", "Movie.srt": "subs"} {
		info, statErr := os.Lstat(filepath.Join(dir, name))
		if statErr != nil || !info.Mode().IsRegular() {
			t.Errorf("%s is not a file of its own: %v, %v", name, info, statErr)
			continue
		}
		if got := mustRead(t, filepath.Join(dir, name)); !strings.HasPrefix(got, want) {
			t.Errorf("%s holds %q", name, got)
		}
	}
}

func TestLinkedExportFoldersAreRefused(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(t *testing.T, outside string) (root, entry string){
		"the root": func(t *testing.T, outside string) (string, string) {
			root := filepath.Join(t.TempDir(), "strm")
			link(t, outside, root)
			return root, filepath.Join(root, "Movie")
		},
		"an ancestor of the root": func(t *testing.T, outside string) (string, string) {
			linked := filepath.Join(t.TempDir(), "linked")
			link(t, outside, linked)
			root := filepath.Join(linked, "exports")
			return root, filepath.Join(root, "Movie")
		},
		"an entry folder": func(t *testing.T, outside string) (string, string) {
			root := filepath.Join(t.TempDir(), "strm")
			entry := filepath.Join(root, "Movie")
			link(t, outside, entry)
			return root, entry
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newTestReconciler(t)
			cfg := m.config.Get()
			outside := t.TempDir()
			root, _ := setup(t, outside)
			cfg.Strm.Path = root
			entry := addStrmTestEntry(t, m, testInfohash, "Movie", "Movie.mkv")
			gone := strm.FileURL(strm.BaseURL(cfg), cfg.Strm.Secret, testInfohash, "0123456789abcdef", "Old.mkv")
			mustWrite(t, filepath.Join(outside, "Old.strm"), gone)
			rep, err := m.Sweep(t.Context())
			if err == nil && len(rep.Errors) == 0 {
				t.Error("a linked folder was not reported")
			}
			shelfOf(t, m).set()
			m.removeEntry(entry)
			left, err := os.ReadDir(outside)
			if err != nil || len(left) != 1 || left[0].Name() != "Old.strm" {
				t.Errorf("the linked folder now holds %v, %v", left, err)
			}
		})
	}
}

func TestCleanupLeavesAnotherServersExportsAlone(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	cfg := m.config.Get()
	entry := addStrmTestEntry(t, m, testInfohash, "Movie", "Movie.mkv")
	theirs := strm.FileURL("http://other.local:8282", "secret", testInfohash, entry.Files[0].ID, "Movie.mkv")
	desired := filepath.Join(cfg.Strm.Path, entry.Folder, "Movie.strm")
	beside := filepath.Join(cfg.Strm.Path, entry.Folder, "theirs.strm")
	apart := filepath.Join(cfg.Strm.Path, "Elsewhere", "theirs.strm")
	mustWrite(t, desired, theirs)
	mustWrite(t, beside, theirs)
	mustWrite(t, apart, theirs)
	rep, err := m.Sweep(t.Context())
	if err != nil || rep.Deleted != 0 || rep.Written != 0 || len(rep.Errors) == 0 {
		t.Fatalf("Sweep = %+v, %v; want error refusing to overwrite foreign Movie.strm", rep, err)
	}
	shelfOf(t, m).set()
	m.removeEntry(entry)
	for _, path := range []string{desired, beside, apart} {
		if got := mustRead(t, path); got != theirs {
			t.Errorf("%s holds %q", path, got)
		}
	}
}

type lateShelf struct {
	*shelf

	arrive func()
}

func (s lateShelf) Entries() []*library.Entry {
	listed := s.shelf.Entries()
	s.arrive()
	return listed
}

func TestASweepKeepsWhatWasPublishedAfterItListedTheLibrary(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	held := shelfOf(t, m)
	entry := testEntry(testInfohash, "Late", "Late.mkv")
	m.library = lateShelf{shelf: held, arrive: func() {
		held.set(entry)
		m.syncEntry(t.Context(), entry.ID, &Report{})
	}}
	rep, err := m.Sweep(t.Context())
	if err != nil || rep.Deleted != 0 {
		t.Fatalf("Sweep = %+v, %v", rep, err)
	}
	if _, err = os.Stat(filepath.Join(m.config.Get().Strm.Path, "Late", "Late.strm")); err != nil {
		t.Fatal(err)
	}
}

func TestALateRemovalKeepsWhatTheLibraryExportsAgain(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	entry := addStrmTestEntry(t, m, testInfohash, "Movie", "Movie.mkv", "Movie.srt")
	m.syncEntry(t.Context(), entry.ID, &Report{})
	dir := filepath.Join(m.config.Get().Strm.Path, entry.Folder)
	sidecar := filepath.Join(dir, "Movie.srt")
	mustWrite(t, sidecar, strings.Repeat("s", int(entry.Files[1].SizeBytes)))

	m.removeEntry(entry)
	if _, err := os.Stat(filepath.Join(dir, "Movie.strm")); err != nil {
		t.Errorf("an export the library still wants is gone: %v", err)
	}
	successor := testEntry("bbbbccddeeff00112233445566778899aabbccdd", "Movie", "Movie.mkv", "Movie.srt")
	shelfOf(t, m).set(successor)
	m.syncEntry(t.Context(), successor.ID, &Report{})
	m.removeEntry(entry)
	if _, err := os.Stat(sidecar); err != nil {
		t.Errorf("the sidecar of the entry that took the folder over is gone: %v", err)
	}
	if named, ok := strm.ParseURL(mustRead(t, filepath.Join(dir, "Movie.strm"))); !ok || named.ItemID != successor.ID {
		t.Errorf("the folder exports %+v, %v", named, ok)
	}
}

func TestASidecarOfAnEntryThatLeftIsNotPublished(t *testing.T) {
	t.Parallel()
	m := newTestReconciler(t)
	entry := addStrmTestEntry(t, m, testInfohash, "Movie", "Movie.srt")
	entry.Files[0].SizeBytes = 4
	m.openStream = func(context.Context, *library.Entry, string) (io.ReadCloser, error) {
		shelfOf(t, m).set()
		return io.NopCloser(strings.NewReader("subs")), nil
	}
	if fetched, err := m.syncSidecar(t.Context(), entry.ID, entry.Files[0]); fetched || err != nil {
		t.Fatalf("syncSidecar = %t, %v", fetched, err)
	}
	if left, err := os.ReadDir(m.config.Get().Strm.Path); err != nil || len(left) != 0 {
		t.Errorf("the export folder holds %v, %v", left, err)
	}
}
