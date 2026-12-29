package runtime

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/strm"
)

type nothing struct{}

func (nothing) Download(context.Context, DownloadRequest, io.Writer) error { return nil }

func planning(names ...string) []plannedFile {
	out := make([]plannedFile, 0, len(names))
	for i, name := range names {
		out = append(out, plannedFile{ID: fileID("item", name, 0), Name: name, RelPath: name, SizeBytes: int64(i + 1)})
	}
	return out
}

func entries(tb testing.TB, dir string) []string {
	tb.Helper()
	held, err := os.ReadDir(dir)
	if err != nil {
		tb.Fatal(err)
	}
	var out []string
	for _, entry := range held {
		out = append(out, entry.Name())
	}
	return out
}

func TestEveryOutputHasAPathOfItsOwn(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now, func(c *Config) { c.LinkDownloader = nothing{} })
	for name, tc := range map[string]struct {
		action profile.DownloadAction
		files  []string
	}{
		"partials":        {profile.ActionDownload, []string{"name.partial", "name", "name.partial.partial"}},
		"streams":         {profile.ActionSTRM, []string{"movie.mkv", "movie.mp4.avi", "movie.mp4"}},
		"stream and file": {profile.ActionSTRM, []string{"movie.mkv", "movie.strm", "movie.srt"}},
		"file and folder": {profile.ActionSymlink, []string{"extras", "extras/a.mkv", "a.mkv"}},
	} {
		files := planning(tc.files...)
		st := grab.State{Protocol: grab.ProtocolTorrent, Admission: grab.Admission{DownloadAction: tc.action}}
		seen := map[string]string{}
		planned := r.layout(st, files)
		for _, out := range planned {
			for _, path := range []string{out.name, out.partial} {
				for other, owner := range seen {
					if other == path || strings.HasPrefix(other, path+"/") || strings.HasPrefix(path, other+"/") {
						t.Errorf("%s: %q of %s is in the way of %q of %s", name, path, out.file.Name, other, owner)
					}
				}
				seen[path] = out.file.Name
			}
		}
		if len(planned) != len(files) {
			t.Errorf("%s: planned %d outputs for %d files", name, len(planned), len(files))
		}
		slices.Reverse(files)
		if again := r.layout(st, files); !slices.Equal(again, planned) {
			t.Errorf("%s: the paths depend on the order of the files", name)
		}
	}
}

func writable(tb testing.TB, r *Runtime) (output, string) {
	tb.Helper()
	held := acting(tb, r)
	out, err := r.openOutput(tb.Context(), held.State)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(out.close)
	return out, held.State.Admission.DownloadDir
}

func TestEveryOutputSurvivesTheOthers(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now, func(c *Config) { c.LinkDownloader = nothing{} })
	out, dir := writable(t, r)
	st := grab.State{Protocol: grab.ProtocolTorrent, Admission: grab.Admission{DownloadAction: profile.ActionDownload}}
	files := planning("name.partial", "name")
	for _, planned := range r.layout(st, files) {
		if err := out.write(planned, func(into io.Writer) error {
			_, err := io.WriteString(into, planned.file.Name)
			return err
		}); err != nil {
			t.Error(err)
		}
	}
	for _, file := range files {
		if text, err := os.ReadFile(filepath.Join(dir, file.Name)); err != nil || string(text) != file.Name {
			t.Errorf("%s holds %q, %v", file.Name, text, err)
		}
	}
	if got := entries(t, dir); len(got) != len(files) {
		t.Errorf("the directory holds %q", got)
	}
}

func TestAnOutputThatCannotBePlacedLeavesNoTemporaryFile(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now)
	out, dir := writable(t, r)
	if err := os.MkdirAll(filepath.Join(dir, "taken", "inside"), 0o770); err != nil {
		t.Fatal(err)
	}
	blocked := plannedOutput{name: "taken", partial: ".temporary"}
	if err := out.write(blocked, func(io.Writer) error { return nil }); err == nil {
		t.Error("a file replaced a directory")
	}
	if err := out.link(blocked, "/mnt/x"); err == nil {
		t.Error("a link replaced a directory")
	}
	failing := plannedOutput{name: "free", partial: ".temporary"}
	if err := out.write(failing, func(io.Writer) error { return errors.New("full") }); err == nil {
		t.Error("a failed write was placed")
	}
	if got := entries(t, dir); !slices.Equal(got, []string{"taken"}) {
		t.Errorf("the directory holds %q", got)
	}
}

func TestNothingIsWrittenThroughASymlink(t *testing.T) {
	t.Parallel()
	for name, at := range map[string]func(root, category, dir string) string{
		"root":     func(root, _, _ string) string { return root },
		"category": func(_, category, _ string) string { return category },
		"grab":     func(_, _, dir string) string { return dir },
	} {
		r := idle(t, time.Now)
		held := acting(t, r)
		dir := held.State.Admission.DownloadDir
		link, outside := at(r.config.DownloadRoot, filepath.Dir(dir), dir), t.TempDir()
		if err := errors.Join(
			os.MkdirAll(link, 0o770), os.Remove(link), os.Symlink(outside, link)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.openOutput(t.Context(), held.State); err == nil {
			t.Errorf("opened a grab directory behind a linked %s", name)
		}
		if got := entries(t, outside); len(got) != 0 {
			t.Errorf("a linked %s let %q out", name, got)
		}
	}
}

func TestAGrabDirectoryIsBelowTheRootAndNamedAfterTheGrab(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now)
	root := r.config.DownloadRoot
	for _, dir := range []string{
		"", "tv/g", root, filepath.Dir(root), root + "/tv/other", root + "/../g", root + "/tv/../g", root + "-other/g",
	} {
		st := grab.State{ID: "g", Admission: grab.Admission{DownloadDir: dir}}
		if parts, err := r.grabPath(st); err == nil {
			t.Errorf("%q was taken as %q", dir, parts)
		}
	}
	st := grab.State{ID: "g", Admission: grab.Admission{DownloadDir: root + "/tv/g"}}
	if parts, err := r.grabPath(st); err != nil || !slices.Equal(parts, []string{"tv", "g"}) {
		t.Errorf("split into %q, %v", parts, err)
	}
}

const heldID = "0123456789abcdef"

func (r *Runtime) publishLinked(tb testing.TB, itemID string) string {
	tb.Helper()
	key := grab.PlacementKey{Provider: "realdebrid", AccountID: "main", ProviderTorrentID: "X"}
	item, err := r.store.PublishLibraryItem(tb.Context(), store.PublishLibraryItemParams{
		ID: itemID, Protocol: grab.ProtocolTorrent, Name: "Movie", Category: "manual", MountPath: "/mnt/Movie",
		Files:  []store.LibraryFile{{ID: heldID, Name: "Movie.mkv", RelPath: "Movie.mkv", SizeBytes: 1}},
		Active: key, Placements: []store.LibraryPlacement{{Key: key, FilesJSON: "[]", DownloadedAt: r.now()}},
		PublishedAt: r.now(),
	})
	if err != nil {
		tb.Fatal(err)
	}
	return filepath.Join(item.MountPath, "Movie.mkv")
}

func streamText(fileID string) string {
	return "http://decypharr/stream/" + testHash + "/" + fileID + "/Movie.mkv\n"
}

func TestAKeptDirectoryKeepsNoOutputThatPointsAtNothing(t *testing.T) {
	t.Parallel()
	if named, ours := strm.ParseURL(streamText(heldID)); !ours || named.FileID != heldID {
		t.Fatalf("the stream text names %q, %v", named.FileID, ours)
	}
	for name, tc := range map[string]struct {
		action    profile.DownloadAction
		published bool
		want      []string
	}{
		"links, nothing published":   {profile.ActionSymlink, false, []string{"elsewhere", "notes.txt"}},
		"links, published":           {profile.ActionSymlink, true, []string{"elsewhere", "held", "notes.txt"}},
		"streams, nothing published": {profile.ActionSTRM, false, []string{"elsewhere", "notes.txt"}},
		"streams, published":         {profile.ActionSTRM, true, []string{"elsewhere", "held", "held.strm", "notes.txt"}},
		"downloads":                  {profile.ActionDownload, false, []string{"elsewhere", "gone", "gone.strm", "held", "held.strm", "notes.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := idle(t, time.Now)
			held := actingOn(t, r, tc.action)
			dir := held.State.Admission.DownloadDir
			target := "/mnt/Movie/Movie.mkv"
			if tc.published {
				target = r.publishLinked(t, testHash)
			}
			problems := []error{
				os.MkdirAll(dir, 0o770), os.Symlink(target, filepath.Join(dir, "held")),
				os.Symlink("/mnt/Gone/a.mkv", filepath.Join(dir, "gone")),
				os.Symlink("/somewhere/else", filepath.Join(dir, "elsewhere")),
				os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("mine"), 0o600),
			}
			if tc.action != profile.ActionSymlink {
				problems = append(problems,
					os.WriteFile(filepath.Join(dir, "held.strm"), []byte(streamText(heldID)), 0o600),
					os.WriteFile(filepath.Join(dir, "gone.strm"), []byte(streamText("fedcba9876543210")), 0o600))
			}
			if err := errors.Join(problems...); err != nil {
				t.Fatal(err)
			}
			if err := r.dropDangling(t.Context(), held.State); err != nil {
				t.Fatal(err)
			}
			if got := entries(t, dir); !slices.Equal(got, tc.want) {
				t.Errorf("kept %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGrabCleanupKeepsStreamsThatAreNotItsOwn(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now, func(c *Config) {
		c.StreamURL = func(itemID string, file store.LibraryFile) string {
			return strm.FileURL("http://decypharr", "secret", itemID, file.ID, file.Name)
		}
	})
	held := actingOn(t, r, profile.ActionSTRM)
	dir := held.State.Admission.DownloadDir
	other := strings.Repeat("9", len(testHash))
	for name, text := range map[string]string{
		"own.strm":          streamText(heldID),
		"other-server.strm": strings.Replace(streamText(heldID), "decypharr", "elsewhere", 1),
		"other-item.strm":   strings.Replace(streamText(heldID), testHash, other, 1),
	} {
		if err := errors.Join(
			os.MkdirAll(dir, 0o770), os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.dropDangling(t.Context(), held.State); err != nil {
		t.Fatal(err)
	}
	if got, want := entries(t, dir), []string{"other-item.strm", "other-server.strm"}; !slices.Equal(got, want) {
		t.Errorf("kept %q, want %q", got, want)
	}
}

func TestADirectoryOfOnlyDanglingOutputsGoesWithThem(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now)
	held := actingOn(t, r, profile.ActionSymlink)
	design, err := r.draft(t.Context(), held)
	if err != nil {
		t.Fatal(err)
	}
	defer design.free()
	if err = r.materialize(t.Context(), held, design); err != nil {
		t.Fatal(err)
	}
	dir := held.State.Admission.DownloadDir
	if got := entries(t, dir); !slices.Equal(got, []string{"Movie.mkv"}) {
		t.Fatalf("materialized %q", got)
	}
	if err = r.commander.Delete(t.Context(), held.State.ID, api.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = r.publish(t.Context(), held, design); err == nil {
		t.Error("published for a deleted grab")
	}
	snapshot, _, err := r.store.GetGrab(t.Context(), held.State.ID)
	if err != nil {
		t.Fatal(err)
	}
	r.reap(t.Context(), snapshot, 0)
	if _, err = os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("the directory of links to nothing is still there: %v", err)
	}
}
