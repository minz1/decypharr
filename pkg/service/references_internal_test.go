package service

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
)

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestReferencesFollowLinkChainsAndRefuseWhatTheyCannotRead(t *testing.T) {
	t.Parallel()
	const mount = "/mnt/decypharr"
	item := librarytest.Item("item", "Movie", librarytest.File("movie.mkv", 5))
	tests := map[string]struct {
		target string
		want   runtime.Reference
		fails  bool
	}{
		"a direct link":          {target: mount + "/__all__/Movie/movie.mkv", want: runtime.Referenced},
		"another virtual folder": {target: mount + "/torrents/Movie/movie.mkv", fails: true},
		"the release folder":     {target: mount + "/__all__/Movie", fails: true},
		"a file of nothing held": {target: mount + "/__all__/Movie/gone.mkv", fails: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, downloads := t.TempDir(), t.TempDir()
			symlink(t, test.target, filepath.Join(downloads, "movie.mkv"))
			symlink(t, filepath.Join(downloads, "movie.mkv"), filepath.Join(root, "Movie.mkv"))
			seen, err := newReferences([]string{root}, mount).References(t.Context(), []store.LibraryItemSnapshot{item})
			if (err != nil) != test.fails || seen[item.ID] != test.want {
				t.Fatalf("References = %v, %v; want %v, failure %t", seen, err, test.want, test.fails)
			}
		})
	}
}

func TestReferencesStopWhenTheLinkCountDrops(t *testing.T) {
	t.Parallel()
	held := newReferences(nil, "/mnt/decypharr")
	full := referenceScan{referenced: map[string]bool{"a": true, "b": true}}
	fewer := referenceScan{referenced: map[string]bool{"a": true}}
	if err := held.accept(full); err != nil {
		t.Fatal(err)
	}
	if err := held.accept(fewer); err == nil {
		t.Fatal("accepted half of the last run's items")
	}
	held.forgetBaseline()
	if err := held.accept(fewer); err != nil {
		t.Fatalf("refused the count after the baseline was accepted: %v", err)
	}
}

func TestPrunedLogsPassSummary(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	held := newReferences(nil, "/mnt/decypharr", zerolog.New(&buf))
	if err := held.accept(referenceScan{
		links:      5,
		dangling:   1,
		referenced: map[string]bool{"a": true, "b": true},
	}); err != nil {
		t.Fatal(err)
	}
	held.pruned(runtime.PruneReport{Marked: []string{"c"}, Retired: []string{"d"}}, nil)
	held.pruned(runtime.PruneReport{}, errors.New("boom"))
	out := buf.String()
	for _, want := range []string{
		`"message":"Prune pass completed"`,
		`"links":5`,
		`"referenced":2`,
		`"dangling":1`,
		`"marked":1`,
		`"retired":1`,
		`"message":"Prune pass finished with errors"`,
		`"error":"boom"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prune logs missing %s in:\n%s", want, out)
		}
	}
}

func TestABrokenStreamIsInspectedOnceInAWhile(t *testing.T) {
	t.Parallel()
	seen, now := newInspections(), time.Unix(1_700_000_000, 0)
	if !seen.due("item", now) || seen.due("item", now.Add(time.Minute)) {
		t.Fatal("the same item was due twice within the rest")
	}
	if !seen.due("other", now) || !seen.due("item", now.Add(inspectionRest)) {
		t.Fatal("another item, or the same one after the rest, was not due")
	}
}

func TestAFailedScanLogsNoCountsFromTheLastPass(t *testing.T) {
	t.Parallel()
	const mount = "/mnt/decypharr"
	item := librarytest.Item("item", "Movie", librarytest.File("movie.mkv", 5))
	root, downloads := t.TempDir(), t.TempDir()
	symlink(t, mount+"/__all__/Movie/movie.mkv", filepath.Join(downloads, "movie.mkv"))
	symlink(t, filepath.Join(downloads, "movie.mkv"), filepath.Join(root, "Movie.mkv"))
	var buf bytes.Buffer
	held := newReferences([]string{root}, mount, zerolog.New(&buf))

	if _, err := held.References(t.Context(), []store.LibraryItemSnapshot{item}); err != nil {
		t.Fatal(err)
	}
	held.pruned(runtime.PruneReport{}, nil)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	_, err := held.References(t.Context(), []store.LibraryItemSnapshot{item})
	if err == nil {
		t.Fatal("a scan of a root that is gone succeeded")
	}
	held.pruned(runtime.PruneReport{}, err)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want two log lines, got %d:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], `"links":1`) || !strings.Contains(lines[0], `"referenced":1`) {
		t.Fatalf("the completed pass did not log its counts: %s", lines[0])
	}
	warn := lines[1]
	if !strings.Contains(warn, `"message":"Prune pass finished with errors"`) {
		t.Fatalf("second line is not the failure: %s", warn)
	}
	for _, stale := range []string{`"links"`, `"referenced"`, `"dangling"`} {
		if strings.Contains(warn, stale) {
			t.Errorf("the failed pass logged %s from the previous pass: %s", stale, warn)
		}
	}
	if status := held.status(); status.Links != 1 || status.Referenced != 1 {
		t.Errorf("PruneStatus lost the last completed scan: %+v", status)
	}
}
