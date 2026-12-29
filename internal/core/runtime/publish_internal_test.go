package runtime

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const testHash = "0123456789abcdef0123456789abcdef01234567"

func idle(tb testing.TB, now func() time.Time) *Runtime {
	tb.Helper()
	held, err := store.Open(tb.Context(), filepath.Join(tb.TempDir(), "core.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = held.Close() })
	registry, err := profile.NewRegistry([]profile.Profile{
		{Name: "personal", Category: "manual", DownloadAction: profile.ActionNone},
	})
	if err != nil {
		tb.Fatal(err)
	}
	built, err := New(Config{
		Store: held, Profiles: registry, DownloadRoot: filepath.Join(tb.TempDir(), "downloads"), MountRoot: "/mnt",
		Stager: api.NewFileStager(tb.TempDir()), Now: now,
		StreamURL: func(string, store.LibraryFile) string { return "" },
	})
	if err != nil {
		tb.Fatal(err)
	}
	return built
}

func acting(tb testing.TB, r *Runtime) store.GrabSnapshot {
	tb.Helper()
	added, err := r.commander.Add(tb.Context(), api.AddRequest{
		Protocol: grab.ProtocolTorrent, Category: "manual", ReleaseName: "Movie", InfoHash: testHash,
	})
	if err != nil || added.Status != api.AddAccepted {
		tb.Fatalf("Add = %+v, %v", added, err)
	}
	attached, err := r.store.AttachPlacement(tb.Context(), store.AttachPlacementParams{
		From: added.Grab.State, Provider: "realdebrid", AccountID: "main", ProviderTorrentID: "R1",
		AddedAt: r.now(), At: r.now(), FilesJSON: `[{"name":"Movie.mkv","path":"Movie.mkv","size":1}]`,
	})
	if err != nil {
		tb.Fatal(err)
	}
	ref := attached.Placement
	seen := outcome.Ready(outcome.PlacementContext{
		Provider: ref.Provider(), AccountID: ref.AccountID(), ProviderTorrentID: ref.ProviderTorrentID(),
	})
	if _, err = r.commit(tb.Context(), added.Grab.State.ID, func(store.GrabSnapshot) change {
		return change{event: grab.ProviderObserved{Placement: ref, Observation: seen, At: r.now()}}
	}); err != nil {
		tb.Fatal(err)
	}
	held, _, err := r.store.GetGrab(tb.Context(), added.Grab.State.ID)
	if err != nil || held.State.Phase != grab.PhaseActing {
		tb.Fatalf("the grab is %s, %v", held.State.Phase, err)
	}
	return held
}

func TestAnItemPublishedAsItsGrabIsDeletedIsWithdrawn(t *testing.T) {
	t.Parallel()
	var hook func()
	r := idle(t, func() time.Time {
		if run := hook; run != nil {
			hook = nil
			run()
		}
		return time.Now()
	})
	held := acting(t, r)
	design, err := r.draft(t.Context(), held)
	if err != nil {
		t.Fatal(err)
	}
	hook = func() {
		if deleteErr := r.commander.Delete(
			t.Context(), held.State.ID, api.DeleteOptions{DeleteFiles: true}); deleteErr != nil {
			t.Error(deleteErr)
		}
	}
	if err = r.publish(t.Context(), held, design); err != nil {
		t.Fatal(err)
	}
	if _, found, getErr := r.store.GetLibraryItem(t.Context(), testHash); getErr != nil || found {
		t.Errorf("the item is published: %v, %v", found, getErr)
	}
	owed, err := r.store.ListIntents(t.Context(), store.OutboxFilter{ItemID: testHash})
	if err != nil || len(owed) != 1 || owed[0].Intent.Target().ProviderTorrentID != "R1" {
		t.Errorf("the withdrawal owes %+v, %v", owed, err)
	}
	if err = r.publish(t.Context(), held, design); err == nil {
		t.Error("published for a grab that is being deleted")
	}
}

func TestAPublishRefusesAnItemThatChangedMeanwhile(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now)
	held := acting(t, r)
	stale, err := r.draft(t.Context(), held)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.publish(t.Context(), held, stale); err != nil {
		t.Fatal(err)
	}
	if err = r.publish(t.Context(), held, stale); err == nil {
		t.Error("a stale plan was published")
	}
	fresh, err := r.draft(t.Context(), held)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.files[0].ID != stale.files[0].ID || fresh.mountPath != stale.mountPath {
		t.Errorf("planned %+v, then %+v", stale, fresh)
	}
	if err = r.publish(t.Context(), held, fresh); err != nil {
		t.Error(err)
	}
}

func TestNoDirectoryIsMadeForAGrabThatMovedOn(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now)
	held := acting(t, r)
	if err := r.commander.Delete(t.Context(), held.State.ID, api.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	if out, err := r.openOutput(t.Context(), held.State); err == nil {
		t.Errorf("opened %+v", out)
	}
	if found, err := filepath.Glob(held.State.Admission.DownloadDir); err != nil || len(found) != 0 {
		t.Errorf("left %q, %v", found, err)
	}
}

func TestLibraryChangesAreMergedForASlowListener(t *testing.T) {
	t.Parallel()
	news := changes{listeners: map[int]chan LibraryChange{}}
	listener, cancel := news.subscribe()
	news.announce(LibraryChange{Changed: []string{"b"}})
	news.announce(LibraryChange{Changed: []string{"a", "b"}, Removed: []string{"c"}})
	news.announce(LibraryChange{Removed: []string{"b"}})
	got := <-listener
	if !slices.Equal(got.Changed, []string{"a"}) || !slices.Equal(got.Removed, []string{"b", "c"}) {
		t.Errorf("heard %+v", got)
	}
	cancel()
	cancel()
	news.announce(LibraryChange{Changed: []string{"a"}})
	if _, open := <-listener; open {
		t.Error("a cancelled subscription still hears")
	}
}

func TestFileIDsFollowTheirFiles(t *testing.T) {
	t.Parallel()
	held := []store.LibraryFileSnapshot{
		{ID: "id-a", Name: "a.mkv", RelPath: "x/a.mkv"},
		{ID: "id-b", Name: "b.mkv", RelPath: "x/b.mkv"},
	}
	planned := []plannedFile{
		{
			Name:    "b.mkv",
			RelPath: "y/b.mkv",
		},
		{Name: "renamed.mkv", RelPath: "x/a.mkv"},
		{Name: "c.mkv", RelPath: "c.mkv"},
		{Name: "c.mkv", RelPath: "d/c.mkv"},
	}
	got := identify("item", planned, held)
	if got[0].ID != "id-b" || got[1].ID != "id-a" || len(got[2].ID) != 16 || got[3].Name != "c (2).mkv" {
		t.Errorf("identified %+v", got)
	}
	if again := identify("item", slices.Clone(planned), held); !slices.Equal(again, got) {
		t.Errorf("identified %+v, then %+v", got, again)
	}
	if other := identify("other", []plannedFile{{Name: "c.mkv", RelPath: "c.mkv"}}, nil); other[0].ID == got[2].ID {
		t.Error("two items share a file id")
	}
}

func TestBackoffGrowsToItsCeiling(t *testing.T) {
	t.Parallel()
	for tries, want := range []string{"1s", "1s", "2s", "4s", "5s", "5s"} {
		if got := backoff(time.Second, 5*time.Second, tries); got.String() != want {
			t.Errorf("after %d tries it waits %v, want %s", tries, got, want)
		}
	}
}
