package library

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/pkg/library/link"
)

const testFile = "a.mkv"

type shelf struct {
	mu      sync.Mutex
	items   map[string]store.LibraryItemSnapshot
	news    chan runtime.LibraryChange
	failing bool
	removed []string
}

func newShelf(items ...store.LibraryItemSnapshot) *shelf {
	s := &shelf{items: map[string]store.LibraryItemSnapshot{}, news: make(chan runtime.LibraryChange, 8)}
	s.put(items...)
	return s
}

func (s *shelf) put(items ...store.LibraryItemSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range items {
		s.items[item.ID] = item
	}
}

func (s *shelf) fail(failing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = failing
}

func (s *shelf) LibraryItems(context.Context) ([]store.LibraryItemSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.LibraryItemSnapshot, 0, len(s.items))
	for _, item := range s.items {
		out = append(out, item)
	}
	return out, nil
}

func (s *shelf) LibraryItem(_ context.Context, itemID string) (store.LibraryItemSnapshot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing {
		return store.LibraryItemSnapshot{}, false, errors.New("the store is busy")
	}
	item, found := s.items[itemID]
	return item, found, nil
}

func (s *shelf) SubscribeLibraryChanges() (<-chan runtime.LibraryChange, func()) {
	return s.news, func() {}
}

func (s *shelf) RemoveLibraryItem(_ context.Context, itemID, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, itemID)
	s.removed = append(s.removed, itemID+" "+reason)
	return nil
}

func (s *shelf) RemoveLibraryFile(_ context.Context, itemID, fileID, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.items[itemID]
	item.Files = slices.DeleteFunc(slices.Clone(item.Files), func(file store.LibraryFileSnapshot) bool {
		return file.ID == fileID
	})
	s.items[itemID] = item
	s.removed = append(s.removed, itemID+"/"+fileID+" "+reason)
	return nil
}

func torrentItem(id, release, providerName, torrentID string) store.LibraryItemSnapshot {
	active := grab.PlacementKey{Provider: providerName, AccountID: providerName, ProviderTorrentID: torrentID}
	filesJSON, err := provider.EncodeFiles([]provider.File{
		{Name: testFile, Path: testFile, Size: 10, Link: "locator-" + torrentID},
	})
	if err != nil {
		panic(err)
	}
	return store.LibraryItemSnapshot{
		ID: id, Protocol: grab.ProtocolTorrent, Name: release, MountPath: "/mnt/__all__/" + release, Active: active,
		Files: []store.LibraryFileSnapshot{{ID: "file-" + id, Name: testFile, RelPath: testFile, SizeBytes: 10}},
		Placements: []store.LibraryPlacementSnapshot{{
			Key: active, FilesJSON: filesJSON, ItemID: id,
		}},
		CreatedAt: time.Unix(1_700_000_000, 0),
	}
}

func openLibrary(t *testing.T, cfg Config) *Library {
	t.Helper()
	cfg.Logger = zerolog.Nop()
	l, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func names(infos []FileInfo) []string {
	out := make([]string, 0, len(infos))
	for _, info := range infos {
		out = append(out, info.Name())
	}
	return out
}

func TestTheLibraryGroupsEntries(t *testing.T) {
	t.Parallel()
	nzb := torrentItem("nzb1", "Show", "", "")
	nzb.Protocol, nzb.Placements = grab.ProtocolNZB, nil
	bad := torrentItem("hash2", "Broken", "tb", "2")
	bad.Bad = true
	l := openLibrary(t, Config{
		Source: newShelf(torrentItem("hash1", "Movie", "rd", "1"), bad, nzb), Providers: []string{"rd", "tb"},
		Folders: []config.VirtualFolder{{Name: "Everything"}},
	})
	want := []string{"__all__", "__bad__", "torrents", "nzbs", "rd", "tb", "Everything", "version.txt"}
	if got := names(l.GetEntries()); !slices.Equal(got, want) {
		t.Fatalf("root = %v, want %v", got, want)
	}
	for group, want := range map[string][]string{
		"__all__": {"Broken", "Movie", "Show"}, "__bad__": {"Broken"}, "torrents": {"Broken", "Movie"}, "nzbs": {"Show"},
		"rd": {"Movie"}, "tb": {"Broken"}, "Everything": {"Movie", "Show"},
	} {
		if _, children := l.GetEntryChildren(group); !slices.Equal(names(children), want) {
			t.Errorf("%s = %v, want %v", group, names(children), want)
		}
	}
	if current, _ := l.GetEntryChildren("nowhere"); current != nil {
		t.Error("an unknown group was listed")
	}
	if _, files := l.GetTorrentChildren("Movie"); !slices.Equal(names(files), []string{testFile}) {
		t.Errorf("Movie holds %v", names(files))
	}
	if _, err := l.GetTorrentFile("Movie", "b.mkv"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing file = %v, want ErrNotFound", err)
	}
}

func TestAnUnsafeFolderNameFallsBackToTheItemID(t *testing.T) {
	t.Parallel()
	if got := NewEntry(torrentItem("hash1", "..", "rd", "1")).Folder; got != "hash1" {
		t.Fatalf("folder = %q, want the item ID", got)
	}
}

func TestChangesReachTheLibraryAndSurviveAStoreFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		held := newShelf(torrentItem("hash1", "Movie", "rd", "1"))
		var gone []string
		l := openLibrary(t, Config{Source: held, OnChange: func(_, removed []*Entry) {
			for _, entry := range removed {
				gone = append(gone, entry.Folder)
			}
		}})
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- l.Watch(ctx) }()

		held.fail(true)
		held.put(torrentItem("hash2", "Show", "rd", "2"))
		held.news <- runtime.LibraryChange{Changed: []string{"hash2"}}
		synctest.Wait()
		if _, found := l.EntryByFolder("Show"); found {
			t.Error("an item the store could not read was listed")
		}
		held.fail(false)
		time.Sleep(reloadRetry)
		synctest.Wait()
		if _, found := l.EntryByFolder("Show"); !found {
			t.Error("the item did not arrive after the store recovered")
		}
		if err := held.RemoveLibraryItem(ctx, "hash1", ""); err != nil {
			t.Error(err)
		}
		held.news <- runtime.LibraryChange{Removed: []string{"hash1"}}
		synctest.Wait()
		if _, found := l.Entry("hash1"); found || !slices.Equal(gone, []string{"Movie"}) {
			t.Errorf("removed item found = %v, reported %v", found, gone)
		}
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

func TestRemovingShowsAtOnce(t *testing.T) {
	t.Parallel()
	held := newShelf(torrentItem("hash1", "Movie", "rd", "1"), torrentItem("hash2", "Show", "rd", "2"))
	l := openLibrary(t, Config{Source: held})
	file, err := l.GetTorrentFile("Movie", testFile)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.RemoveEntry(t.Context(), file, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err = l.GetTorrentFile("Movie", testFile); !errors.Is(err, ErrNotFound) {
		t.Errorf("the removed file = %v, want ErrNotFound", err)
	}
	folder, _ := l.GetTorrentChildren("Show")
	if err = l.RemoveEntry(t.Context(), folder, "test"); err != nil {
		t.Fatal(err)
	}
	if _, found := l.EntryByFolder("Show"); found {
		t.Error("the removed item is still listed")
	}
	if err = l.RemoveEntry(t.Context(), l.RootInfo(), "test"); err == nil {
		t.Error("the root was removed")
	}
	if want := []string{"hash1/file-hash1 test", "hash2 test"}; !slices.Equal(held.removed, want) {
		t.Errorf("removed %v, want %v", held.removed, want)
	}
}

func TestInvalidVirtualFoldersKeepTheOldOnes(t *testing.T) {
	t.Parallel()
	l := openLibrary(t, Config{Source: newShelf(), Folders: []config.VirtualFolder{{Name: "Old"}}})
	broken := []config.VirtualFolder{{Name: "Broken", Conditions: []config.VirtualFolderCondition{{
		Field: config.VirtualFolderFieldEntryName, Operator: config.VirtualFolderOperatorMatchesRegex, Value: "[",
	}}}}
	if err := l.ApplyVirtualFolders(broken); err == nil {
		t.Fatal("an invalid expression was accepted")
	}
	if current, _ := l.GetEntryChildren("Old"); current == nil {
		t.Error("the failed update dropped the old folder")
	}
	if err := l.ApplyVirtualFolders([]config.VirtualFolder{{Name: "New"}}); err != nil {
		t.Fatal(err)
	}
	if current, _ := l.GetEntryChildren("Old"); current != nil {
		t.Error("the replaced folder is still listed")
	}
	if current, _ := l.GetEntryChildren("New"); current == nil {
		t.Error("the new folder is not listed")
	}
}

type fakeResolver struct {
	name   string
	answer func(placement outcome.PlacementContext, locator string) (string, outcome.Observation)
	poll   func(placement outcome.PlacementContext) provider.PollResult

	mu    sync.Mutex
	asked []string
}

func (f *fakeResolver) Provider() string  { return f.name }
func (f *fakeResolver) AccountID() string { return f.name }

func (f *fakeResolver) Poll(_ context.Context, placement outcome.PlacementContext) provider.PollResult {
	return f.poll(placement)
}

func (f *fakeResolver) ResolveLink(
	_ context.Context, placement outcome.PlacementContext, locator string,
) (string, outcome.Observation) {
	f.mu.Lock()
	f.asked = append(f.asked, locator)
	f.mu.Unlock()
	return f.answer(placement, locator)
}

func (f *fakeResolver) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

func readyAt(base string) func(outcome.PlacementContext, string) (string, outcome.Observation) {
	return func(placement outcome.PlacementContext, locator string) (string, outcome.Observation) {
		return base + "/" + locator, outcome.Ready(placement)
	}
}

func linksOf(now func() time.Time, resolvers ...*fakeResolver) *Links {
	links := NewLinks(nil, now, zerolog.Nop())
	for _, resolver := range resolvers {
		if links.owners[resolver.name] == nil {
			links.owners[resolver.name] = resolver
		}
		links.accounts[resolver.name] = append(links.accounts[resolver.name], &linkAccount{
			client: resolver, lifetime: time.Hour, billsRanges: resolver.name == "tb",
		})
	}
	return links
}

func fileOf(t *testing.T, entry *Entry) store.LibraryFileSnapshot {
	t.Helper()
	file, found := entry.File(testFile)
	if !found {
		t.Fatal("the entry has no test file")
	}
	return file
}

func TestALinkIsHeldUntilItExpiresOrIsRejected(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	resolver := &fakeResolver{name: "rd", answer: readyAt("http://cdn")}
	links := linksOf(func() time.Time { return now }, resolver)
	entry := NewEntry(torrentItem("hash1", "Movie", "rd", "1"))
	resolver.poll = listed(entry.Placements[0].FilesJSON)
	get := func(want int) Link {
		t.Helper()
		got, err := links.Get(t.Context(), entry, fileOf(t, entry))
		if err != nil || got.URL != "http://cdn/locator-1" || len(resolver.requests()) != want {
			t.Fatalf("link %q, %v after %d requests, want %d", got.URL, err, len(resolver.requests()), want)
		}
		return got
	}
	get(1)
	held := get(1)
	links.Reject(held, link.NewLinkError(errors.New("expired"), link.CategoryRefetchable, "expired"))
	get(2)
	now = now.Add(time.Hour)
	get(3)
}

func TestAnAccountWithTroubleRestsAndTheNextOneAnswers(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	limited := &fakeResolver{
		name: "rd", answer: func(placement outcome.PlacementContext, _ string) (string, outcome.Observation) {
			return "", outcome.AccountError(placement, "traffic exhausted")
		},
	}
	spare := &fakeResolver{name: "rd", answer: readyAt("http://spare")}
	links := linksOf(func() time.Time { return now }, limited, spare)
	first, second := NewEntry(torrentItem("h1", "A", "rd", "1")), NewEntry(torrentItem("h2", "B", "rd", "2"))
	for _, entry := range []*Entry{first, second} {
		if got, err := links.Get(
			t.Context(),
			entry,
			fileOf(t, entry),
		); err != nil ||
			!strings.HasPrefix(got.URL, "http://spare") {
			t.Fatalf("link %q, %v, want the spare account's", got.URL, err)
		}
	}
	if asked := limited.requests(); len(asked) != 1 {
		t.Fatalf("the limited account was asked %d times, want 1", len(asked))
	}
	now = now.Add(accountRest)
	third := NewEntry(torrentItem("h3", "C", "rd", "3"))
	if _, err := links.Get(t.Context(), third, fileOf(t, third)); err != nil || len(limited.requests()) != 2 {
		t.Fatalf("after the rest: %v, %d requests", err, len(limited.requests()))
	}
}

func TestAMissingLocatorIsPolledOnce(t *testing.T) {
	t.Parallel()
	item := torrentItem("hash1", "Movie", "rd", "1")
	fresh := item.Placements[0].FilesJSON
	item.Placements[0].FilesJSON = ""
	resolver := &fakeResolver{
		name: "rd", answer: readyAt("http://cdn"),
		poll: func(placement outcome.PlacementContext) provider.PollResult {
			return provider.PollResult{Observation: outcome.Ready(placement), FilesJSON: fresh}
		},
	}
	entry := NewEntry(item)
	got, err := linksOf(nil, resolver).Get(t.Context(), entry, fileOf(t, entry))
	if err != nil || got.URL != "http://cdn/locator-1" {
		t.Fatalf("link %q, %v", got.URL, err)
	}
}

func TestAnAbsentTorrentEndsTheStreamAndIsReported(t *testing.T) {
	t.Parallel()
	resolver := &fakeResolver{
		name: "rd", answer: func(placement outcome.PlacementContext, _ string) (string, outcome.Observation) {
			return "", outcome.ConfirmedAbsent(placement, "gone")
		},
		poll: func(placement outcome.PlacementContext) provider.PollResult {
			return provider.PollResult{Observation: outcome.ConfirmedAbsent(placement, "gone")}
		},
	}
	var broken []string
	l := openLibrary(t, Config{
		Source: newShelf(torrentItem("hash1", "Movie", "rd", "1")), Links: linksOf(nil, resolver),
		StreamClient: &http.Client{}, OnBroken: func(itemID string) { broken = append(broken, itemID) },
	})
	entry, _ := l.Entry("hash1")
	reader, err := l.OpenStream(t.Context(), entry, testFile, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if refused := link.GetLinkError(reader.Prime()); refused == nil || !refused.IsPermanent() {
		t.Fatalf("Prime = %v, want a permanent link error", refused)
	}
	if !slices.Equal(broken, []string{"hash1"}) || len(resolver.requests()) != 1 {
		t.Fatalf("reported %v after %d requests", broken, len(resolver.requests()))
	}
}

func TestAnOpenStreamFollowsASwitchToAnotherProvider(t *testing.T) {
	t.Parallel()
	cdn := &rangeLog{data: testPattern(10)}
	server := httptest.NewServer(http.HandlerFunc(cdn.handler))
	t.Cleanup(server.Close)
	held := newShelf(torrentItem("hash1", "Movie", "rd", "1"))
	l := openLibrary(t, Config{
		Source: held, StreamClient: server.Client(),
		Links: linksOf(nil, &fakeResolver{name: "rd", answer: readyAt(server.URL + "/rd")},
			&fakeResolver{name: "tb", answer: readyAt(server.URL + "/tb")}),
	})
	stale, _ := l.Entry("hash1")
	source, err := l.debrid(stale, testFile, fileOf(t, stale))
	if err != nil {
		t.Fatal(err)
	}
	streaming, ok := source.(*httpTransport)
	if !ok {
		t.Fatalf("transport = %T", source)
	}
	before, err := streaming.getLink(t.Context())
	if err != nil || before.Provider != "rd" || before.BillsRanges {
		t.Fatalf("link %+v, %v", before, err)
	}
	held.put(torrentItem("hash1", "Movie", "tb", "2"))
	if err = l.reload(t.Context(), map[string]bool{"hash1": true}); err != nil {
		t.Fatal(err)
	}
	after, err := streaming.getLink(t.Context())
	if err != nil || after.Provider != "tb" || !after.BillsRanges {
		t.Fatalf("link after the switch %+v, %v", after, err)
	}

	resized := torrentItem("hash1", "Movie", "tb", "3")
	resized.Files[0].SizeBytes = 11
	held.put(resized)
	if err = l.reload(t.Context(), map[string]bool{"hash1": true}); err != nil {
		t.Fatal(err)
	}
	if _, err = streaming.getLink(t.Context()); link.GetLinkError(err) == nil || !link.GetLinkError(err).IsPermanent() {
		t.Fatalf("a file of another size = %v, want the stream ended", err)
	}
}

func TestAMissingFileIsPermanent(t *testing.T) {
	t.Parallel()
	l := openLibrary(t, Config{Source: newShelf(torrentItem("hash1", "Movie", "rd", "1"))})
	entry, _ := l.Entry("hash1")
	_, err := l.OpenStreamUntracked(t.Context(), entry, "gone.mkv", 0)
	if typed, ok := errors.AsType[*customerror.Error](err); !ok || !typed.IsPermanent() {
		t.Fatalf("a missing file = %v, want a permanent typed error", err)
	}
}

func TestACancelledParentReleasesTheStreamOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := openLibrary(t, Config{
			Source: newShelf(
				torrentItem("hash1", "Movie", "rd", "1"),
			),
			Links:        linksOf(nil),
			StreamClient: &http.Client{},
		})
		entry, _ := l.Entry("hash1")
		parent, cancel := context.WithCancel(t.Context())
		first, err := l.OpenStream(parent, entry, testFile, 0, "test")
		if err != nil {
			t.Fatal(err)
		}
		second, err := l.OpenStream(t.Context(), entry, testFile, 0, "test")
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		synctest.Wait()
		if err = first.Close(); err != nil {
			t.Fatal(err)
		}
		if streams := l.ActiveStreams(); len(streams) != 1 || streams[0].EntryName != "Movie" {
			t.Fatalf("streams after the first ended = %+v, want the second reader's", streams)
		}
		if err = second.Close(); err != nil {
			t.Fatal(err)
		}
		if streams := l.ActiveStreams(); len(streams) != 0 {
			t.Fatalf("streams after both ended = %+v", streams)
		}
	})
}
