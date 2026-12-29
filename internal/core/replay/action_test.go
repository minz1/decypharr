package replay_test

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const bookName = "Author.Name-A.Synthetic.Novel.2024.RETAIL.EPUB"

func TestSABnzbdListsEachCategoryOnce(t *testing.T) {
	t.Parallel()
	replay(t, nil, func(t *testing.T, s *stack) {
		var got struct {
			Categories []string `json:"categories"`
		}
		body := s.sabGet(url.Values{"mode": {"get_cats"}})
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("get_cats = %s: %v", body, err)
		}
		sorted := slices.Sorted(slices.Values(got.Categories))
		if len(slices.Compact(sorted)) != len(got.Categories) {
			t.Errorf("get_cats repeats a category: %q", got.Categories)
		}
		for _, want := range []string{"*", tvCategory, booksCategory} {
			if !slices.Contains(got.Categories, want) {
				t.Errorf("get_cats = %q, want %q in it", got.Categories, want)
			}
		}
	})
}

func TestEachProfileKeepsItsOwnDownloadAction(t *testing.T) {
	t.Parallel()
	replay(t, nil, func(t *testing.T, s *stack) {
		book, show := infohash(1), infohash(2)
		s.rd.script(book, release{files: []releaseFile{
			{path: bookName + "/" + bookName + ".epub", size: 3 << 10},
			{path: bookName + "/cover.jpg", size: 1 << 10},
		}})
		s.submit(book, bookName, booksCategory)
		s.submit(show, showName, tvCategory)
		s.await("both grabs complete", time.Hour, s.completes(book, show))

		assertDownloadedBooks(t, s.grabDir(booksCategory, s.grabOf(book).State.ID))
		assertSymlinkedShows(t, s.grabDir(tvCategory, s.grabOf(show).State.ID), s.mount)
		s.noDeletes()
		s.noBlocklists()
	})
}

func assertDownloadedBooks(t *testing.T, books string) {
	t.Helper()
	written := files(t, books)
	if len(written) == 0 {
		t.Fatalf("the books profile wrote nothing below %s", books)
	}
	for _, name := range written {
		at := filepath.Join(books, name)
		info, err := os.Lstat(at)
		if err != nil || !info.Mode().IsRegular() {
			t.Errorf("%s is not a regular file: %v %v", name, info, err)
			continue
		}
		got, err := os.ReadFile(at)
		if err != nil || len(got) == 0 || !bytes.Equal(got, bytes.Repeat(got[:1], len(got))) {
			t.Errorf("%s does not hold what the CDN served: %v", name, err)
		}
	}
	if !slices.ContainsFunc(written, func(name string) bool { return strings.HasSuffix(name, ".epub") }) {
		t.Errorf("the books profile wrote %q, want the .epub", written)
	}
}

func assertSymlinkedShows(t *testing.T, shows, mount string) {
	t.Helper()
	linked := files(t, shows)
	if len(linked) == 0 {
		t.Fatalf("the sonarr profile wrote nothing below %s", shows)
	}
	for i, target := range links(t, shows, linked) {
		if !strings.HasPrefix(target, mount+string(filepath.Separator)) {
			t.Errorf("%s links to %s, want a path in the mount %s", linked[i], target, mount)
		}
	}
}
