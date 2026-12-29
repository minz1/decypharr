package runtime

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func offered(tb testing.TB, files ...provider.File) string {
	tb.Helper()
	text, err := provider.EncodeFiles(files)
	if err != nil {
		tb.Fatal(err)
	}
	return text
}

func TestAReplacementMustHoldEveryFileOnce(t *testing.T) {
	t.Parallel()
	wanted := []store.LibraryFileSnapshot{
		{ID: "one", Name: "a.mkv", RelPath: "disc 1/a.mkv", SizeBytes: 5},
		{ID: "two", Name: "a.mkv", RelPath: "disc 2/a.mkv", SizeBytes: 5},
		{ID: "gone", Name: "b.mkv", RelPath: "b.mkv", SizeBytes: 5, Deleted: true},
	}
	file := func(path string, size int64) provider.File {
		return provider.File{Name: "a.mkv", Path: path, Size: size}
	}
	for name, tc := range map[string]struct {
		text string
		want bool
	}{
		"the same":         {offered(t, file("disc 1/a.mkv", 5), file("disc 2/a.mkv", 5)), true},
		"moved":            {offered(t, file("x/a.mkv", 5), file("y/a.mkv", 5)), true},
		"unknown sizes":    {offered(t, file("disc 1/a.mkv", 0), file("disc 2/a.mkv", 0)), true},
		"one for two":      {offered(t, file("disc 1/a.mkv", 5)), false},
		"one of each size": {offered(t, file("disc 1/a.mkv", 5), file("disc 2/a.mkv", 6)), false},
		"nothing":          {offered(t), false},
		"unreadable":       {"{", false},
		"empty":            {"", false},
	} {
		if got := covers(tc.text, wanted); got != tc.want {
			t.Errorf("%s = %v, want %v", name, got, tc.want)
		}
	}
	absent, err := lacking(offered(t, file("disc 2/a.mkv", 5)), wanted)
	if err != nil || len(absent) != 1 || !absent["one"] {
		t.Errorf("lacks %v, %v; the file at the same path should match first", absent, err)
	}
}

func TestAMountFolderIsFreeOnceItsLastHolderIsDone(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now)
	reserve := func(itemID string) (string, func()) {
		path, release, err := r.reserveMount(t.Context(), itemID, "Movie")
		if err != nil {
			t.Fatal(err)
		}
		return path, release
	}
	folder, first := reserve("one")
	again, second := reserve("one")
	if again != folder {
		t.Errorf("one item holds %q and %q", folder, again)
	}
	first()
	first()
	other, third := reserve("two")
	if other == folder {
		t.Error("a folder in use was given to another release")
	}
	second()
	if free, _ := reserve("three"); free != folder {
		t.Errorf("the free folder %q was not used, %q was", folder, free)
	}
	third()
}

func TestTwoItemsAreNotPublishedAtOnePath(t *testing.T) {
	t.Parallel()
	r := idle(t, time.Now)
	held := actingOn(t, r, profile.ActionNone)
	design, err := r.draft(t.Context(), held)
	if err != nil {
		t.Fatal(err)
	}
	r.publishLinked(t, "another")
	if _, err = r.publish(t.Context(), held, design); err == nil {
		t.Error("two items were published at one path")
	}
	design.free()
	if design, err = r.draft(t.Context(), held); err != nil {
		t.Fatal(err)
	}
	defer design.free()
	if done, publishErr := r.publish(t.Context(), held, design); publishErr != nil || done.Phase != grab.PhaseComplete {
		t.Errorf("the next try ended %s, %v", done.Phase, publishErr)
	}
}

func TestANewPublishKeepsThePathsPeopleUse(t *testing.T) {
	t.Parallel()
	held := []store.LibraryFileSnapshot{
		{ID: "id-a", Name: "a.mkv", RelPath: "x/a.mkv", SizeBytes: 1},
		{ID: "id-b", Name: "b.mkv", RelPath: "x/b.mkv", SizeBytes: 2},
	}
	got := identify("item", []plannedFile{
		{Name: "b.mkv", RelPath: "y/b.mkv", SizeBytes: 2, link: "b"},
		{Name: "renamed.mkv", RelPath: "x/a.mkv", SizeBytes: 1, link: "a"},
		{Name: "b.mkv", RelPath: "x/b.mkv", SizeBytes: 9, link: "c"},
	}, held)
	slices.SortFunc(got, func(a, b plannedFile) int { return int(a.link[0]) - int(b.link[0]) })
	if got[0].ID != "id-a" || got[0].Name != "a.mkv" || got[0].RelPath != "x/a.mkv" || got[0].SizeBytes != 1 {
		t.Errorf("a became %+v", got[0])
	}
	if got[1].ID != "id-b" || got[1].RelPath != "x/b.mkv" || got[1].SizeBytes != 2 {
		t.Errorf("b became %+v", got[1])
	}
	if got[2].ID == "id-a" || got[2].ID == "id-b" || got[2].Name == "b.mkv" || got[2].RelPath == "x/b.mkv" {
		t.Errorf("the new file took over a held one: %+v", got[2])
	}
}

type secondLook struct {
	looks  int
	before func()
}

func (l *secondLook) References(
	_ context.Context, items []store.LibraryItemSnapshot,
) (map[string]Reference, error) {
	if l.looks++; l.looks%2 == 0 && l.before != nil {
		l.before()
	}
	out := map[string]Reference{}
	for _, item := range items {
		out[item.ID] = Unreferenced
	}
	return out, nil
}

func TestPruneSparesAnItemAGrabHasJustAskedFor(t *testing.T) {
	t.Parallel()
	var (
		late  time.Duration
		armed func()
	)
	look := &secondLook{}
	r := idle(t, func() time.Time {
		if run := armed; run != nil {
			armed = nil
			run()
		}
		return time.Now().Add(late)
	}, func(c *Config) { c.References, c.Timing.PruneRetention = look, time.Hour })
	r.publishLinked(t, testHash)
	if report, err := r.Prune(t.Context()); err != nil || len(report.Marked) != 1 {
		t.Fatalf("Prune = %+v, %v", report, err)
	}
	late = 2 * time.Hour
	look.looks = 0
	added := false
	look.before = func() {
		armed = func() {
			admitted, err := r.commander.Add(t.Context(), api.AddRequest{
				Protocol: grab.ProtocolTorrent, Category: "manual", ReleaseName: "Movie", InfoHash: testHash,
			})
			added = err == nil && admitted.Status == api.AddAccepted
		}
	}
	report, err := r.Prune(t.Context())
	if err != nil || len(report.Retired) != 0 || !added {
		t.Errorf("Prune = %+v, %v; the grab was added: %v", report, err, added)
	}
	if _, found, getErr := r.store.GetLibraryItem(t.Context(), testHash); getErr != nil || !found {
		t.Errorf("the item under a new grab: found %v, %v", found, getErr)
	}
}
