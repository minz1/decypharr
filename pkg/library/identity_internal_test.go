package library

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"syscall"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library/link"
	"github.com/sirrobot01/decypharr/pkg/usenet"
)

type recordedArticles struct{ asked []string }

func (r *recordedArticles) OpenFile(
	_ context.Context, source usenet.Source, _ usenet.Retention,
) (*usenet.FileHandle, error) {
	r.asked = append(r.asked, source.MetaID+"/"+source.FileID)
	return nil, errors.New("no backbone")
}

func reloaded(t *testing.T, l *Library, ids ...string) {
	t.Helper()
	changed := map[string]bool{}
	for _, id := range ids {
		changed[id] = true
	}
	if err := l.reload(t.Context(), changed); err != nil {
		t.Fatal(err)
	}
}

func wantStale(t *testing.T, what string, err error) {
	t.Helper()
	if refused := link.GetLinkError(err); !errors.Is(err, syscall.ESTALE) || refused == nil || !refused.IsPermanent() {
		t.Errorf("%s = %v, want a permanent stale-file error", what, err)
	}
}

func TestAnOldLookupNeverOpensTheReleaseThatReplacedIt(t *testing.T) {
	t.Parallel()
	resolver := &fakeResolver{name: "rd", answer: readyAt("http://cdn")}
	held := newShelf(torrentItem("old", "Movie", "rd", "1"))
	l := openLibrary(t, Config{Source: held, Links: linksOf(nil, resolver), StreamClient: &http.Client{}})
	looked, err := l.GetTorrentFile("Movie", testFile)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := l.EntryForFile(looked)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := l.debrid(opened, testFile, fileOf(t, opened))
	if err != nil {
		t.Fatal(err)
	}
	streaming, ok := reader.(*httpTransport)
	if !ok {
		t.Fatalf("transport = %T", reader)
	}

	held.put(torrentItem("new", "Movie", "rd", "2"))
	if err = held.RemoveLibraryItem(t.Context(), "old", "upgraded"); err != nil {
		t.Fatal(err)
	}
	reloaded(t, l, "old", "new")

	_, err = l.OpenStreamForFile(t.Context(), looked, 0, "test")
	wantStale(t, "opening the old lookup", err)
	_, err = l.EntryForFile(looked)
	wantStale(t, "resolving the old lookup", err)
	_, err = l.OpenStream(t.Context(), opened, testFile, 0, "test")
	wantStale(t, "opening the old entry", err)
	_, err = l.DownloadURL(t.Context(), opened, testFile)
	wantStale(t, "a link for the old entry", err)
	_, err = streaming.getLink(t.Context())
	wantStale(t, "reconnecting the old stream", err)
	if asked := resolver.requests(); len(asked) != 0 {
		t.Errorf("the provider was asked for %v", asked)
	}
}

func TestAFileThatChangedInPlaceIsStale(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*store.LibraryFileSnapshot){
		"another size":     func(file *store.LibraryFileSnapshot) { file.SizeBytes++ },
		"another identity": func(file *store.LibraryFileSnapshot) { file.ID = "other" },
		"deleted":          func(file *store.LibraryFileSnapshot) { file.Deleted = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			held := newShelf(torrentItem("hash1", "Movie", "rd", "1"))
			l := openLibrary(t, Config{Source: held})
			looked, err := l.GetTorrentFile("Movie", testFile)
			if err != nil {
				t.Fatal(err)
			}
			changed := torrentItem("hash1", "Movie", "rd", "1")
			change(&changed.Files[0])
			held.put(changed)
			reloaded(t, l, "hash1")
			_, err = l.OpenStreamForFile(t.Context(), looked, 0, "test")
			wantStale(t, "opening it", err)
		})
	}
}

func TestAnNZBStreamReopensTheManifestItsItemHasNow(t *testing.T) {
	t.Parallel()
	nzb := func(metaID string) store.LibraryItemSnapshot {
		item := torrentItem("hash1", "Movie", "", "")
		item.Protocol, item.Placements, item.NZBMetaID = grab.ProtocolNZB, nil, metaID
		return item
	}
	held, articles := newShelf(nzb("first")), &recordedArticles{}
	l := openLibrary(t, Config{Source: held, Articles: articles})
	entry, _ := l.Entry("hash1")
	source, err := l.articles(entry, testFile, fileOf(t, entry), RewindOwnerApplication)
	if err != nil {
		t.Fatal(err)
	}
	streaming, ok := source.(*usenetTransport)
	if !ok {
		t.Fatalf("transport = %T", source)
	}
	_, _ = streaming.openFile(t.Context())
	held.put(nzb("second"))
	reloaded(t, l, "hash1")
	_, _ = streaming.openFile(t.Context())
	if want := []string{"first/file-hash1", "second/file-hash1"}; !slices.Equal(articles.asked, want) {
		t.Fatalf("opened %v, want %v", articles.asked, want)
	}
	if err = held.RemoveLibraryItem(t.Context(), "hash1", "gone"); err != nil {
		t.Fatal(err)
	}
	reloaded(t, l, "hash1")
	_, err = streaming.openFile(t.Context())
	wantStale(t, "reopening a removed item", err)
}

func TestCallersCannotChangeTheLibraryThroughWhatItReturns(t *testing.T) {
	t.Parallel()
	held := newShelf(torrentItem("hash1", "Movie", "rd", "1"))
	var told []*Entry
	l := openLibrary(t, Config{Source: held, OnChange: func(changed, _ []*Entry) { told = changed }})
	reloaded(t, l, "hash1")

	byID, _ := l.Entry("hash1")
	byFolder, _ := l.EntryByFolder("Movie")
	withFile, err := l.EntryWithFile("Movie", testFile)
	if err != nil {
		t.Fatal(err)
	}
	looked, err := l.GetTorrentFile("Movie", testFile)
	if err != nil {
		t.Fatal(err)
	}
	forFile, err := l.EntryForFile(looked)
	if err != nil {
		t.Fatal(err)
	}
	returned := slices.Concat([]*Entry{byID, byFolder, withFile, forFile}, l.Entries(), l.All(), told)
	if len(returned) != 7 {
		t.Fatalf("%d entries returned, want 7", len(returned))
	}
	for _, entry := range returned {
		entry.Folder, entry.Size = "Changed", 0
		entry.Files[0].Name, entry.Files[0].Deleted = "changed.mkv", true
		entry.Placements[0].FilesJSON = "changed"
	}
	for range 2 {
		folder, children := l.GetEntryChildren(EntryAllFolder)
		if len(children) != 1 || children[0].Name() != "Movie" || folder.Sys() != nil {
			t.Fatalf("the listing now holds %v under %+v", names(children), folder)
		}
		children[0] = FileInfo{name: "changed"}
		folder.SetSys("changed")
	}

	kept, found := l.Entry("hash1")
	if !found || kept.Folder != "Movie" || kept.Size != 10 || kept.Files[0].Name != testFile || kept.Files[0].Deleted ||
		kept.Placements[0].FilesJSON == "changed" {
		t.Fatalf("the held entry is now %+v", kept)
	}
	if held.items["hash1"].Files[0].Name != testFile {
		t.Fatal("the source's own slice was changed")
	}
}
