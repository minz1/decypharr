package store

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func libraryKey(provider, torrentID string) grab.PlacementKey {
	return grab.PlacementKey{Provider: provider, AccountID: "main", ProviderTorrentID: torrentID}
}

func published(id string) PublishLibraryItemParams {
	return PublishLibraryItemParams{
		ID: id, Protocol: grab.ProtocolTorrent, Name: "Release", Category: "tv", MountPath: "/mnt/Release",
		Active: libraryKey("realdebrid", torrent),
		Files: []LibraryFile{
			{ID: id + "-b", Name: "b.mkv", RelPath: "b.mkv", SizeBytes: 2},
			{ID: id + "-a", Name: "a.mkv", RelPath: "Season 1/a.mkv", SizeBytes: 1, Deleted: true},
		},
		Placements: []LibraryPlacement{
			{Key: libraryKey("torbox", "T1"), DownloadedAt: clockAt(1)},
			{Key: libraryKey("realdebrid", torrent), FilesJSON: `["x"]`, DownloadedAt: clockAt(2)},
		},
		PublishedAt: clockAt(3),
	}
}

func publishedNZB(id string) PublishLibraryItemParams {
	params := published(id)
	params.Protocol, params.NZBMetaID = grab.ProtocolNZB, "meta"
	params.Active, params.Placements = grab.PlacementKey{}, nil
	return params
}

func publish(tb testing.TB, s *Store, params PublishLibraryItemParams) LibraryItemSnapshot {
	tb.Helper()
	item, err := s.PublishLibraryItem(tb.Context(), params)
	if err != nil {
		tb.Fatal(err)
	}
	return item
}

func fileIDs(item LibraryItemSnapshot) []string {
	out := make([]string, 0, len(item.Files))
	for _, file := range item.Files {
		out = append(out, file.ID)
	}
	return out
}

func placementKeys(item LibraryItemSnapshot) []grab.PlacementKey {
	out := make([]grab.PlacementKey, 0, len(item.Placements))
	for _, placement := range item.Placements {
		out = append(out, placement.Key)
	}
	return out
}

func TestPublishLibraryItem(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	item := publish(t, s, published("i"))
	if item.ID != "i" || item.Protocol != grab.ProtocolTorrent || item.Name != "Release" || item.Category != "tv" ||
		item.MountPath != "/mnt/Release" || item.Active != libraryKey("realdebrid", torrent) || item.Bad ||
		item.CreatedAt != clockAt(3) || item.UpdatedAt != clockAt(3) {
		t.Errorf("published %+v", item)
	}
	want := []LibraryFileSnapshot{
		{LibraryFile{ID: "i-a", Name: "a.mkv", RelPath: "Season 1/a.mkv", SizeBytes: 1, Deleted: true}, "i"},
		{LibraryFile{ID: "i-b", Name: "b.mkv", RelPath: "b.mkv", SizeBytes: 2}, "i"},
	}
	if !slices.Equal(item.Files, want) {
		t.Errorf("files = %+v, want %+v", item.Files, want)
	}
	held := []LibraryPlacementSnapshot{
		{LibraryPlacement{libraryKey("realdebrid", torrent), `["x"]`, clockAt(2)}, "i"},
		{LibraryPlacement{libraryKey("torbox", "T1"), "[]", clockAt(1)}, "i"},
	}
	if !slices.Equal(item.Placements, held) {
		t.Errorf("placements = %+v, want %+v", item.Placements, held)
	}
	if file, found, err := s.GetLibraryFile(t.Context(), "i-b"); err != nil || !found || file != want[1] {
		t.Errorf("GetLibraryFile = %+v, %v, %v", file, found, err)
	}
	nzb := publish(t, s, publishedNZB("n"))
	if nzb.Active != (grab.PlacementKey{}) || nzb.NZBMetaID != "meta" || len(nzb.Placements) != 0 {
		t.Errorf("published NZB %+v", nzb)
	}
	all, err := s.ListLibraryItems(t.Context())
	if err != nil || len(all) != 2 || all[0].ID != "i" || !slices.Equal(all[0].Files, want) || all[1].ID != "n" {
		t.Errorf("ListLibraryItems = %+v, %v", all, err)
	}
	all[0].Files[0].Name = "changed"
	if again, _, getErr := s.GetLibraryItem(t.Context(), "i"); getErr != nil || !slices.Equal(again.Files, want) {
		t.Errorf("a snapshot changed the store: %+v, %v", again.Files, getErr)
	}
}

func TestPublishingAgainKeepsTheItemAndItsBackups(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	first := publish(t, s, published("i"))
	if _, err := s.MarkLibraryItemBad(t.Context(), "i", true, first.UpdatedAt, clockAt(4)); err != nil {
		t.Fatal(err)
	}
	again := published("i")
	again.MountPath, again.PublishedAt = "/mnt/New", clockAt(9)
	again.Active = libraryKey("realdebrid", "NEW")
	again.Placements = []LibraryPlacement{{Key: again.Active, DownloadedAt: clockAt(8)}}
	again.Files = []LibraryFile{
		{ID: "i-a", Name: "b.mkv", RelPath: "b.mkv", SizeBytes: 1}, {ID: "i-c", Name: "a.mkv", RelPath: "a.mkv"},
	}
	item := publish(t, s, again)
	if item.CreatedAt != clockAt(3) || item.UpdatedAt != clockAt(9) || item.Bad || item.MountPath != "/mnt/New" ||
		item.Active != again.Active {
		t.Errorf("published again as %+v", item)
	}
	if got := fileIDs(item); !slices.Equal(got, []string{"i-c", "i-a"}) {
		t.Errorf("files = %q", got)
	}
	want := []grab.PlacementKey{libraryKey("realdebrid", "NEW"), libraryKey("torbox", "T1")}
	if got := placementKeys(item); !slices.Equal(got, want) {
		t.Errorf("placements = %+v, want %+v", got, want)
	}
	if _, err := s.PublishLibraryItem(t.Context(), publishedNZB("i")); err == nil {
		t.Error("a torrent item was published over as an NZB")
	}
}

func TestPublishIsAllOrNothing(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	before := publish(t, s, published("i"))
	for name, tc := range map[string]struct {
		from func(string) PublishLibraryItemParams
		edit func(*PublishLibraryItemParams)
	}{
		"no time":              {published, func(p *PublishLibraryItemParams) { p.PublishedAt = time.Time{} }},
		"no mount path":        {published, func(p *PublishLibraryItemParams) { p.MountPath = "" }},
		"no active placement":  {published, func(p *PublishLibraryItemParams) { p.Active = grab.PlacementKey{} }},
		"unpublished active":   {published, func(p *PublishLibraryItemParams) { p.Active.ProviderTorrentID = "X" }},
		"no placement":         {published, func(p *PublishLibraryItemParams) { p.Placements = nil }},
		"an unnamed placement": {published, func(p *PublishLibraryItemParams) { p.Placements[0].Key.ProviderTorrentID = "0" }},
		"broken files":         {published, func(p *PublishLibraryItemParams) { p.Placements[1].FilesJSON = "[" }},
		"another item's file":  {published, func(p *PublishLibraryItemParams) { p.Files[1].ID = "other-a" }},
		"two at one account":   {published, func(p *PublishLibraryItemParams) { p.Placements[0].Key = libraryKey("realdebrid", "T9") }},
		"a repeated name":      {published, func(p *PublishLibraryItemParams) { p.Files[1].Name = "b.mkv" }},
		"a negative size":      {published, func(p *PublishLibraryItemParams) { p.Files[1].SizeBytes = -1 }},
		"no manifest":          {publishedNZB, func(p *PublishLibraryItemParams) { p.NZBMetaID = "" }},
		"no protocol":          {published, func(p *PublishLibraryItemParams) { p.Protocol = "" }},
		"NZB with a placement": {publishedNZB, func(p *PublishLibraryItemParams) { p.Placements = published("").Placements }},
		"NZB with an active":   {publishedNZB, func(p *PublishLibraryItemParams) { p.Active = libraryKey("torbox", "T1") }},
	} {
		if _, found, err := s.GetLibraryItem(t.Context(), "other"); err != nil {
			t.Fatal(err)
		} else if !found {
			publish(t, s, published("other"))
		}
		for _, id := range []string{"i", "fresh"} {
			params := tc.from(id)
			tc.edit(&params)
			if item, err := s.PublishLibraryItem(t.Context(), params); err == nil {
				t.Errorf("%s was published: %+v", name, item)
			}
		}
	}
	after, _, err := s.GetLibraryItem(t.Context(), "i")
	if err != nil || !slices.Equal(after.Files, before.Files) || !slices.Equal(after.Placements, before.Placements) {
		t.Errorf("refused publishes left %+v, %v", after, err)
	}
	if _, found, getErr := s.GetLibraryItem(t.Context(), "fresh"); getErr != nil || found {
		t.Errorf("a refused publish left an item, %v", getErr)
	}
}

func TestSwitchLibraryPlacement(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	publish(t, s, published("i"))
	publish(t, s, publishedNZB("n"))
	item, err := s.SwitchLibraryPlacement(t.Context(), "i", "torbox", "main", "T1", clockAt(3), clockAt(9))
	if err != nil || item.Active != libraryKey("torbox", "T1") || item.UpdatedAt != clockAt(9) {
		t.Errorf("switched to %+v, %v", item, err)
	}
	for _, target := range [][4]string{
		{"i", "torbox", "main", "T2"}, {"i", "torbox", "spare", "T1"}, {"i", "", "", ""}, {"n", "torbox", "main", "T1"},
	} {
		current, _, getErr := s.GetLibraryItem(t.Context(), target[0])
		if getErr != nil {
			t.Fatal(getErr)
		}
		_, err = s.SwitchLibraryPlacement(t.Context(), target[0], target[1], target[2], target[3],
			current.UpdatedAt, clockAt(10))
		wantConflict(t, err, "a switch to a placement the item does not have")
	}
	_, err = s.SwitchLibraryPlacement(t.Context(), "missing", "torbox", "main", "T1", clockAt(9), clockAt(10))
	wantMissing(t, err, "a switch of an unknown item")
	if _, err = s.SwitchLibraryPlacement(
		t.Context(),
		"i",
		"torbox",
		"main",
		"T1",
		clockAt(9),
		time.Time{},
	); err == nil {
		t.Error("switched without a time")
	}
}

func TestRemoveLibraryPlacement(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	first := publish(t, s, published("i"))
	spare, active := libraryKey("torbox", "T1"), libraryKey("realdebrid", torrent)
	remove := func(itemID string, key grab.PlacementKey, expected, at time.Time) (LibraryItemSnapshot, error) {
		return s.RemoveLibraryPlacement(t.Context(), itemID, key, why, expected, at)
	}
	for name, attempt := range map[string]struct {
		key          grab.PlacementKey
		expected, at time.Time
	}{
		"removing the active placement":   {active, first.UpdatedAt, clockAt(9)},
		"removing another torrent":        {libraryKey("torbox", "T2"), first.UpdatedAt, clockAt(9)},
		"removing from an older version":  {spare, clockAt(1), clockAt(9)},
		"removing without a version":      {spare, time.Time{}, clockAt(9)},
		"removing before the last update": {spare, first.UpdatedAt, clockAt(1)},
	} {
		_, err := remove("i", attempt.key, attempt.expected, attempt.at)
		wantConflict(t, err, name)
	}
	_, err := remove("missing", spare, first.UpdatedAt, clockAt(9))
	wantMissing(t, err, "removing from an unknown item")
	if _, err = remove("i", spare, first.UpdatedAt, time.Time{}); err == nil {
		t.Error("removed without a time")
	}
	if item, _, getErr := s.GetLibraryItem(t.Context(), "i"); getErr != nil || !reflect.DeepEqual(item, first) {
		t.Errorf("refused removals left %+v, %v; want %+v", item, getErr, first)
	}
	if owed := listed(t, s, OutboxFilter{}); len(owed) != 0 {
		t.Errorf("refused removals owe %q", summary(owed))
	}
	item, err := remove("i", spare, first.UpdatedAt, clockAt(9))
	if err != nil || !slices.Equal(placementKeys(item), []grab.PlacementKey{active}) ||
		item.Active != active || item.UpdatedAt != clockAt(9) || len(item.Files) != len(first.Files) {
		t.Errorf("removed to %+v, %v", item, err)
	}
	owed := listed(t, s, OutboxFilter{ItemID: "i"})
	if len(owed) != 1 || owed[0].Intent.Target() != spare || owed[0].Intent.Reason != why {
		t.Errorf("the removal owes %+v", owed)
	}
	if left := references(t, s, spare); left != 0 {
		t.Errorf("%d references to the removed placement are left", left)
	}
}

func TestMarkLibraryItemBad(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	first := publish(t, s, published("i"))
	item, err := s.MarkLibraryItemBad(t.Context(), "i", true, first.UpdatedAt, clockAt(9), reacquire("i-a", 9))
	if err != nil || !item.Bad || item.UpdatedAt != clockAt(9) {
		t.Errorf("marked %+v, %v", item, err)
	}
	if got := summary(
		listed(t, s, OutboxFilter{}),
	); !slices.Equal(
		got,
		[]string{"arr_reacquire:i:i-a:repair-1 pending"},
	) {
		t.Errorf("the outbox holds %q", got)
	}
	again := reacquire("i-a", 10)
	again.Intent.Reason = "another reason"
	if item, err = s.MarkLibraryItemBad(t.Context(), "i", true, item.UpdatedAt, clockAt(10), again); err != nil {
		t.Error(err)
	}
	if held := listed(t, s, OutboxFilter{}); len(held) != 1 || held[0].Intent != reacquire("i-a", 9).Intent {
		t.Errorf("owing the same again left %+v", held)
	}
	if item, err = s.MarkLibraryItemBad(t.Context(), "i", false, item.UpdatedAt, clockAt(10)); err != nil || item.Bad {
		t.Errorf("cleared %+v, %v", item, err)
	}
	_, err = s.MarkLibraryItemBad(t.Context(), "missing", true, item.UpdatedAt, clockAt(10))
	wantMissing(t, err, "marking an unknown item")
	if _, err = s.MarkLibraryItemBad(t.Context(), "i", true, item.UpdatedAt, time.Time{}); err == nil {
		t.Error("marked without a time")
	}
	foreign := reacquire("f", 9)
	foreign.Intent.ItemID = "other"
	if _, err = s.MarkLibraryItemBad(t.Context(), "i", true, item.UpdatedAt, clockAt(11), foreign); err == nil {
		t.Error("an intent of another item was stored")
	}
	if item, _, err = s.GetLibraryItem(t.Context(), "i"); err != nil || item.Bad {
		t.Errorf("a refused mark left %+v, %v", item, err)
	}
}

func TestDeleteLibraryItem(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	publish(t, s, published("i"))
	if _, err := s.MarkUnreferenced(t.Context(), "i", clockAt(4)); err != nil {
		t.Fatal(err)
	}
	release := OutboxIntent{
		Intent: grab.DeleteLibraryPlacement("i", "scan-1", libraryKey("torbox", "T1"), why), CreatedAt: clockAt(9),
	}
	broken := release
	broken.CreatedAt = time.Time{}
	if deleted, err := s.DeleteLibraryItem(t.Context(), "i", broken); err == nil || deleted {
		t.Errorf("a delete that cannot store what it owes = %v, %v", deleted, err)
	}
	for _, want := range []bool{true, false} {
		if deleted, err := s.DeleteLibraryItem(t.Context(), "i", release); err != nil || deleted != want {
			t.Errorf("DeleteLibraryItem = %v, %v; want %v", deleted, err, want)
		}
	}
	for _, table := range []string{"library_files", "library_placements", "prune_ledger"} {
		if left := column(t, s.db, "SELECT count(*) FROM "+table); left[0] != "0" {
			t.Errorf("%s rows are left in %s", left[0], table)
		}
	}
	owed := listed(t, s, OutboxFilter{ItemID: "i"})
	if len(owed) != 1 || owed[0].Intent.Target() != libraryKey("torbox", "T1") {
		t.Errorf("the outbox holds %q", summary(owed))
	}
	if _, found, err := s.GetLibraryFile(t.Context(), "i-a"); err != nil || found {
		t.Errorf("GetLibraryFile = %v, %v", found, err)
	}
}

func TestAnItemKeepsItsProtocol(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	before := publish(t, s, published("i"))
	_, err := s.PublishLibraryItem(t.Context(), publishedNZB("i"))
	wantConflict(t, err, "publishing a torrent again as an NZB")
	if item, _, getErr := s.GetLibraryItem(t.Context(), "i"); getErr != nil || !reflect.DeepEqual(item, before) {
		t.Errorf("a refused publish left %+v, %v", item, getErr)
	}
}

func TestARepublishDeletesTheTorrentItDisplaces(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	publish(t, s, published("i"))
	for i, step := range []struct {
		torrentID string
		displaced []string
	}{{torrent, nil}, {"NEW", []string{torrent}}, {torrent, []string{"NEW"}}, {"NEW", []string{torrent}}} {
		params := published("i")
		params.Active = libraryKey("realdebrid", step.torrentID)
		params.Placements = []LibraryPlacement{{Key: params.Active}}
		params.PublishedAt = clockAt(9 + i)
		item := publish(t, s, params)
		if want := []grab.PlacementKey{params.Active, libraryKey("torbox", "T1")}; !slices.Equal(
			placementKeys(item), want) {
			t.Errorf("published %s with the placements %+v, want %+v", step.torrentID, placementKeys(item), want)
		}
		want := make([]grab.Intent, 0, len(step.displaced))
		for _, displaced := range step.displaced {
			want = append(want, grab.DeleteLibraryPlacement("i", fmt.Sprintf("republish:%d", nanos(clockAt(9+i))),
				libraryKey("realdebrid", displaced), "displaced by a newer library placement"))
		}
		got := make([]grab.Intent, 0, len(want))
		for _, leased := range lease(t, s, 9+i, 9) {
			got = append(got, leased.Intent)
			if _, moved, err := s.AckIntent(t.Context(), leased.ID, clockAt(9+i)); err != nil || !moved {
				t.Fatal(err)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("publishing %s owes %+v, want %+v", step.torrentID, got, want)
		}
	}
}

func TestAStaleLibraryWriterChangesNothing(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	first := publish(t, s, published("i"))
	second, err := s.SwitchLibraryPlacement(t.Context(), "i", "torbox", "main", "T1", first.UpdatedAt, clockAt(9))
	if err != nil {
		t.Fatal(err)
	}
	publishing := func(at, expected time.Time) error {
		params := published("i")
		params.Active = libraryKey("realdebrid", "OLD")
		params.Placements[1].Key = params.Active
		params.PublishedAt, params.ExpectedUpdatedAt = at, expected
		_, publishErr := s.PublishLibraryItem(t.Context(), params)
		return publishErr
	}
	switching := func(expected, at time.Time) error {
		_, switchErr := s.SwitchLibraryPlacement(t.Context(), "i", "realdebrid", "main", torrent, expected, at)
		return switchErr
	}
	marking := func(expected, at time.Time) error {
		_, markErr := s.MarkLibraryItemBad(t.Context(), "i", true, expected, at, reacquire("i-a", 10))
		return markErr
	}
	for name, staleErr := range map[string]error{
		"a replayed publish":            publishing(clockAt(3), time.Time{}),
		"a publish of another version":  publishing(clockAt(10), first.UpdatedAt),
		"an expected but older publish": publishing(clockAt(8), second.UpdatedAt),
		"a switch of another version":   switching(first.UpdatedAt, clockAt(10)),
		"a switch without a version":    switching(time.Time{}, clockAt(10)),
		"an older switch":               switching(second.UpdatedAt, clockAt(8)),
		"a mark of another version":     marking(first.UpdatedAt, clockAt(10)),
		"a mark without a version":      marking(time.Time{}, clockAt(10)),
		"an older mark":                 marking(second.UpdatedAt, clockAt(8)),
	} {
		wantConflict(t, staleErr, name)
	}
	if item, _, getErr := s.GetLibraryItem(t.Context(), "i"); getErr != nil || !reflect.DeepEqual(item, second) {
		t.Errorf("stale writers left %+v, %v; want %+v", item, getErr, second)
	}
	if owed := listed(t, s, OutboxFilter{}); len(owed) != 0 {
		t.Errorf("stale writers left %q", summary(owed))
	}
	if deleted, delErr := s.DeleteLibraryItem(t.Context(), "i"); delErr != nil || !deleted {
		t.Fatalf("DeleteLibraryItem = %v, %v", deleted, delErr)
	}
	wantConflict(t, publishing(clockAt(11), second.UpdatedAt), "a publish after delete")
	if _, found, getErr := s.GetLibraryItem(t.Context(), "i"); getErr != nil || found {
		t.Errorf("stale publish resurrected deleted item: %v, %v", found, getErr)
	}
}

func TestAWriteAtTheSameTimeStillMovesTheVersion(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	first := publish(t, s, published("i"))
	for name, write := range map[string]func(at time.Time) (LibraryItemSnapshot, error){
		"publish": func(at time.Time) (LibraryItemSnapshot, error) {
			params := published("i")
			params.PublishedAt, params.ExpectedUpdatedAt = at, at
			return s.PublishLibraryItem(t.Context(), params)
		},
		"switch": func(at time.Time) (LibraryItemSnapshot, error) {
			return s.SwitchLibraryPlacement(t.Context(), "i", "torbox", "main", "T1", at, at)
		},
		"mark": func(at time.Time) (LibraryItemSnapshot, error) {
			return s.MarkLibraryItemBad(t.Context(), "i", true, at, at)
		},
	} {
		next, err := write(first.UpdatedAt)
		if err != nil || next.UpdatedAt != first.UpdatedAt.Add(time.Nanosecond) {
			t.Errorf("%s at the same time = %+v, %v; want it one nanosecond later", name, next, err)
		}
		_, err = write(first.UpdatedAt)
		wantConflict(t, err, "a second "+name+" from the same version")
		first = next
	}
}

func TestARepublishKeepsTheTorrentOfAnotherAccount(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	publish(t, s, published("i"))
	params := published("i")
	params.Active.AccountID = "second"
	params.Placements = []LibraryPlacement{{Key: params.Active}}
	params.PublishedAt = clockAt(9)
	item := publish(t, s, params)
	if len(item.Placements) != 3 {
		t.Errorf("a second account left the placements %+v", placementKeys(item))
	}
	if owed := listed(t, s, OutboxFilter{}); len(owed) != 0 {
		t.Errorf("a second account displaced %q", summary(owed))
	}
}

func TestAWriteAfterTheLastTimeIsRefused(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	params := published("i")
	params.PublishedAt = time.Unix(0, math.MaxInt64).UTC()
	last := publish(t, s, params)
	if _, err := s.PublishLibraryItem(t.Context(), params); err == nil || !strings.Contains(err.Error(), "too late") {
		t.Errorf("a write after the last time = %v", err)
	}
	if item, _, err := s.GetLibraryItem(t.Context(), "i"); err != nil || !reflect.DeepEqual(item, last) {
		t.Errorf("a refused write left %+v, %v", item, err)
	}
}
