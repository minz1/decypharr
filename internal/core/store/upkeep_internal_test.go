package store

import (
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

func acting(tb testing.TB, s *Store) grab.State {
	tb.Helper()
	st := placed(tb, s, "g")
	return commit(
		tb,
		s,
		st,
		grab.ProviderObserved{Placement: st.Active, Observation: outcome.Ready(seen()), At: clockAt(3)},
	)
}

func completing(st grab.State, second int) CompleteGrabParams {
	item := published(st.LookupKey)
	item.Active = st.Active.Key()
	item.Placements = []LibraryPlacement{{Key: item.Active, DownloadedAt: clockAt(3)}}
	item.MountPath, item.PublishedAt = "/mnt/"+st.ID, clockAt(second)
	return CompleteGrabParams{From: st, Item: item, At: clockAt(second)}
}

func untouched(tb testing.TB, s *Store, st grab.State, itemID string) {
	tb.Helper()
	if held := stored(tb, s, st.ID); held.State != st {
		tb.Errorf("a refused completion left the grab %+v, want %+v", held.State, st)
	}
	if _, found, err := s.GetLibraryItem(tb.Context(), itemID); err != nil || found {
		tb.Errorf("a refused completion published the item: %v", err)
	}
}

func TestACompletedGrabIsPublishedInOneStep(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := acting(t, s)
	first, err := s.CompleteGrabAndPublish(t.Context(), completing(st, 9))
	if err != nil || first.Grab.State.Phase != grab.PhaseComplete || first.Item.Active != st.Active.Key() {
		t.Fatalf("completed %+v, %v", first, err)
	}
	if _, err = s.MarkUnreferenced(t.Context(), st.LookupKey, clockAt(10)); err != nil {
		t.Fatal(err)
	}
	second := admitted(t, "again", grab.ProtocolTorrent, 0)
	second.LookupKey = st.LookupKey
	if _, err = s.CreateGrab(t.Context(), second, ""); err != nil {
		t.Fatal(err)
	}
	second = commit(t, s, second, grab.SubmitStarted{At: clockAt(1)})
	second = attached(t, s, second, torrent, 2).Grab.State
	second = commit(t, s, second, grab.ProviderObserved{
		Placement: second.Active, Observation: outcome.Ready(seen()), At: clockAt(3),
	})
	params := completing(second, 11)
	_, err = s.CompleteGrabAndPublish(t.Context(), params)
	wantConflict(t, err, "completing over an item it did not expect")
	params.Item.ExpectedUpdatedAt = first.Item.UpdatedAt
	if _, err = s.CompleteGrabAndPublish(t.Context(), params); err != nil {
		t.Fatal(err)
	}
	if ledger, listErr := s.ListPruneLedger(t.Context()); listErr != nil || len(ledger) != 0 {
		t.Errorf("the ledger still holds %+v, %v", ledger, listErr)
	}
}

func TestADeletedGrabIsNeverPublished(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := acting(t, s)
	params := completing(st, 9)
	gone := commit(t, s, st, grab.DeleteRequested{At: clockAt(8)})
	_, err := s.CompleteGrabAndPublish(t.Context(), params)
	wantConflict(t, err, "completing a deleted grab")
	params.From = gone
	_, err = s.CompleteGrabAndPublish(t.Context(), params)
	wantConflict(t, err, "completing a deleting grab")
	untouched(t, s, gone, st.LookupKey)
}

func TestACompletionThatCannotPublishChangesNothing(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := acting(t, s)
	for name, edit := range map[string]func(*PublishLibraryItemParams){
		"another item":     func(p *PublishLibraryItemParams) { p.ID = "other" },
		"another protocol": func(p *PublishLibraryItemParams) { p.Protocol = grab.ProtocolNZB },
		"another manifest": func(p *PublishLibraryItemParams) { p.NZBMetaID = "meta" },
		"another placement": func(p *PublishLibraryItemParams) {
			p.Active = libraryKey("realdebrid", "OTHER")
			p.Placements = []LibraryPlacement{{Key: p.Active}}
		},
		"a repeated name": func(p *PublishLibraryItemParams) { p.Files[1].Name = p.Files[0].Name },
	} {
		params := completing(st, 9)
		edit(&params.Item)
		if _, err := s.CompleteGrabAndPublish(t.Context(), params); err == nil {
			t.Errorf("%s was published", name)
		}
		untouched(t, s, st, st.LookupKey)
	}
}

func TestCompletionsAndDeletesRaceSafely(t *testing.T) {
	t.Parallel()
	s := openFile(t, filepath.Join(t.TempDir(), "decypharr.db"))
	for round := range 10 {
		id := string(rune('a' + round))
		st := commit(t, s, created(t, s, id, grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
		st = attached(t, s, st, "T"+id, 2).Grab.State
		st = commit(t, s, st, grab.ProviderObserved{
			Placement:   st.Active,
			Observation: outcome.Ready(outcome.PlacementContext{Provider: "realdebrid"}),
			At:          clockAt(3),
		})
		next, owed, err := grab.Transition(st, grab.DeleteRequested{At: clockAt(4)})
		if err != nil {
			t.Fatal(err)
		}
		var both sync.WaitGroup
		var completeErr, deleteErr error
		both.Go(func() { _, completeErr = s.CompleteGrabAndPublish(t.Context(), completing(st, 9)) })
		both.Go(func() {
			_, deleteErr = s.CommitTransition(t.Context(), CommitTransitionParams{From: st, Next: next, Intents: owed})
		})
		both.Wait()
		if (completeErr == nil) == (deleteErr == nil) {
			t.Fatalf("complete = %v and delete = %v; want one to win", completeErr, deleteErr)
		}
		_, found, err := s.GetLibraryItem(t.Context(), st.LookupKey)
		if err != nil || found != (completeErr == nil) {
			t.Errorf("published %v after complete = %v, %v", found, completeErr, err)
		}
	}
}

func TestAMountPathIsNotSharedByANewItem(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	other := published("other")
	other.MountPath = "/mnt/g"
	publish(t, s, other)
	st := acting(t, s)
	params := completing(st, 9)
	_, err := s.CompleteGrabAndPublish(t.Context(), params)
	wantConflict(t, err, "publishing at the path of another item")
	untouched(t, s, st, st.LookupKey)

	legacy := completing(st, 5).Item
	first := publish(t, s, legacy)
	params.Item.ExpectedUpdatedAt = first.UpdatedAt
	if _, err = s.CompleteGrabAndPublish(t.Context(), params); err != nil {
		t.Errorf("an item that already shares its path was refused: %v", err)
	}
}

func TestSwitchLibraryItem(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	params := published("i")
	params.Placements = append(params.Placements, LibraryPlacement{Key: libraryKey("premiumize", "P1")})
	first := publish(t, s, params)
	first, err := s.MarkLibraryItemBad(t.Context(), "i", true, first.UpdatedAt, clockAt(5), reacquire("i-b", 5))
	if err != nil {
		t.Fatal(err)
	}
	to := LibraryPlacement{Key: libraryKey("torbox", "T2"), FilesJSON: `["new"]`, DownloadedAt: clockAt(8)}
	retire := []grab.PlacementKey{libraryKey("realdebrid", torrent), libraryKey("torbox", "T1")}
	switched := func(edit func(*SwitchLibraryItemParams)) (LibraryItemSnapshot, error) {
		wanted := SwitchLibraryItemParams{
			ItemID: "i", Placement: to, Retire: retire, Reason: why, ExpectedUpdatedAt: first.UpdatedAt,
			UpdatedAt: clockAt(9),
		}
		edit(&wanted)
		return s.SwitchLibraryItem(t.Context(), wanted)
	}
	for name, edit := range map[string]func(*SwitchLibraryItemParams){
		"from another version":    func(p *SwitchLibraryItemParams) { p.ExpectedUpdatedAt = clockAt(1) },
		"before the last update":  func(p *SwitchLibraryItemParams) { p.UpdatedAt = clockAt(4) },
		"retiring a stranger":     func(p *SwitchLibraryItemParams) { p.Retire = []grab.PlacementKey{libraryKey("x", "X")} },
		"retiring the new active": func(p *SwitchLibraryItemParams) { p.Retire = []grab.PlacementKey{to.Key} },
	} {
		_, err = switched(edit)
		wantConflict(t, err, "a switch "+name)
	}
	if item, _, getErr := s.GetLibraryItem(t.Context(), "i"); getErr != nil || !reflect.DeepEqual(item, first) {
		t.Errorf("refused switches left %+v, %v; want %+v", item, getErr, first)
	}
	item, err := switched(func(*SwitchLibraryItemParams) {})
	kept := []grab.PlacementKey{libraryKey("premiumize", "P1"), to.Key}
	if err != nil || item.Active != to.Key || item.Bad || !slices.Equal(placementKeys(item), kept) ||
		len(item.Files) != len(first.Files) {
		t.Fatalf("switched to %+v, %v", item, err)
	}
	for _, file := range item.Files {
		if file.Broken || file.BrokenReason != "" || !file.ReacquireRequestedAt.IsZero() {
			t.Errorf("switched file %q still marked broken: %+v", file.ID, file)
		}
	}
	var deleted []grab.PlacementKey
	for _, owed := range listed(t, s, OutboxFilter{ItemID: "i"}) {
		if owed.Intent.Kind == grab.IntentArrReacquire {
			if !owed.Intent.Recovered {
				t.Error("a file of the switched item is still to be reacquired")
			}
			continue
		}
		deleted = append(deleted, owed.Intent.Target())
	}
	if want := []grab.PlacementKey{libraryKey("torbox", "T1"), libraryKey("realdebrid", torrent)}; !slices.Equal(
		deleted, want) {
		t.Errorf("the switch deletes %+v, want %+v", deleted, want)
	}
	publish(t, s, publishedNZB("n"))
	_, err = switched(func(p *SwitchLibraryItemParams) { p.ItemID, p.ExpectedUpdatedAt = "n", clockAt(3) })
	wantConflict(t, err, "a switch of an NZB")
}

func TestRecordLibraryHealthTracksPerFileBrokenState(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	params := published("i")
	for idx := range params.Files {
		params.Files[idx].Deleted = false
	}
	first := publish(t, s, params)

	broken, err := s.RecordLibraryHealth(t.Context(), LibraryHealth{
		ItemID:            "i",
		Bad:               true,
		Broken:            []BrokenLibraryFile{{FileID: "i-a", Reason: "manual missing"}},
		ExpectedUpdatedAt: first.UpdatedAt,
		UpdatedAt:         clockAt(5),
		Owed:              []OutboxIntent{reacquire("i-b", 5)},
	})
	if err != nil {
		t.Fatal(err)
	}
	fileByID := func(item LibraryItemSnapshot, id string) LibraryFileSnapshot {
		for _, f := range item.Files {
			if f.ID == id {
				return f
			}
		}
		t.Fatalf("file %q not found in %+v", id, item.Files)
		return LibraryFileSnapshot{}
	}
	fa, fb := fileByID(broken, "i-a"), fileByID(broken, "i-b")
	if !fa.Broken || fa.BrokenReason != "manual missing" || !fa.ReacquireRequestedAt.IsZero() {
		t.Errorf("i-a = %+v, want broken with reason and zero reacquire time", fa)
	}
	if !fb.Broken || fb.BrokenReason != why || !fb.ReacquireRequestedAt.Equal(clockAt(5)) {
		t.Errorf("i-b = %+v, want broken with reason %q and reacquire at %v", fb, why, clockAt(5))
	}

	partial, err := s.RecordLibraryHealth(t.Context(), LibraryHealth{
		ItemID:            "i",
		Bad:               true,
		Healthy:           []string{"i-a"},
		ExpectedUpdatedAt: broken.UpdatedAt,
		UpdatedAt:         clockAt(10),
	})
	if err != nil {
		t.Fatal(err)
	}
	fa, fb = fileByID(partial, "i-a"), fileByID(partial, "i-b")
	if fa.Broken || fa.BrokenReason != "" || !fa.ReacquireRequestedAt.IsZero() {
		t.Errorf("recovered i-a = %+v, want cleared", fa)
	}
	if !fb.Broken || fb.BrokenReason != why || !fb.ReacquireRequestedAt.Equal(clockAt(5)) {
		t.Errorf("still-broken i-b = %+v, want preserved", fb)
	}

	recovered, err := s.RecordLibraryHealth(t.Context(), LibraryHealth{
		ItemID:            "i",
		Bad:               false,
		ExpectedUpdatedAt: partial.UpdatedAt,
		UpdatedAt:         clockAt(15),
	})
	if err != nil {
		t.Fatal(err)
	}
	fb = fileByID(recovered, "i-b")
	if recovered.Bad || fb.Broken || fb.BrokenReason != "" || !fb.ReacquireRequestedAt.IsZero() {
		t.Errorf("recovered item/file = %v / %+v, want healthy and cleared", recovered.Bad, fb)
	}
}

func checkRecovered(tb testing.TB, held []OutboxIntent, want []bool) {
	tb.Helper()
	for i, owed := range held {
		due := clockAt(500)
		if want[i] {
			due = clockAt(20)
		}
		if owed.Intent.Recovered != want[i] || owed.NextAttemptAt != due {
			tb.Errorf("%s: recovered %v and due %v, want %v and %v", owed.Intent.FileID, owed.Intent.Recovered,
				owed.NextAttemptAt, want[i], due)
		}
	}
}

func TestARecoveredFileIsNoLongerReacquired(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		recover func(s *Store, item LibraryItemSnapshot) error
		want    []bool
	}{
		"the item recovers": {func(s *Store, item LibraryItemSnapshot) error {
			_, err := s.MarkLibraryItemBad(t.Context(), "i", false, item.UpdatedAt, clockAt(20))
			return err
		}, []bool{true, true}},
		"one file recovers": {func(s *Store, item LibraryItemSnapshot) error {
			_, err := s.RecordLibraryHealth(t.Context(), LibraryHealth{
				ItemID: "i", Bad: true, Healthy: []string{"i-a"}, ExpectedUpdatedAt: item.UpdatedAt, UpdatedAt: clockAt(20),
			})
			return err
		}, []bool{true, false}},
		"nothing recovers": {func(s *Store, item LibraryItemSnapshot) error {
			_, err := s.RecordLibraryHealth(t.Context(), LibraryHealth{
				ItemID: "i", Bad: true, ExpectedUpdatedAt: item.UpdatedAt, UpdatedAt: clockAt(20),
			})
			return err
		}, []bool{false, false}},
		"it is published again": {func(s *Store, _ LibraryItemSnapshot) error {
			params := published("i")
			params.PublishedAt = clockAt(20)
			_, err := s.PublishLibraryItem(t.Context(), params)
			return err
		}, []bool{true, true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			first := publish(t, s, published("i"))
			later := []OutboxIntent{reacquire("i-a", 5), reacquire("i-b", 5)}
			for i := range later {
				later[i].NextAttemptAt = clockAt(500)
			}
			item, err := s.MarkLibraryItemBad(t.Context(), "i", true, first.UpdatedAt, clockAt(5), later...)
			if err != nil {
				t.Fatal(err)
			}
			if err = tc.recover(s, item); err != nil {
				t.Fatal(err)
			}
			checkRecovered(t, listed(t, s, OutboxFilter{ItemID: "i"}), tc.want)
		})
	}
}

func checkPruned(tb testing.TB, s *Store, item LibraryItemSnapshot, pruned bool) {
	tb.Helper()
	_, found, err := s.GetLibraryItem(tb.Context(), item.ID)
	if err != nil || found == pruned {
		tb.Errorf("the item is there: %v, %v", found, err)
	}
	want := 0
	if pruned {
		want = len(item.Placements)
	}
	if owed := listed(tb, s, OutboxFilter{ItemID: item.ID}); len(owed) != want {
		tb.Errorf("the prune owes %q, want %d deletes", summary(owed), want)
	}
}

func TestPruneLibraryItem(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		setup  func(t *testing.T, s *Store)
		edit   func(p *PruneLibraryItemParams)
		pruned bool
	}{
		"expired": {pruned: true},
		"a failed grab": {setup: func(t *testing.T, s *Store) {
			t.Helper()
			commit(t, s, created(t, s, "i", grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)}, grab.SubmitObserved{
				Observation: rejection(), At: clockAt(2),
			})
		}, pruned: true},
		"a new grab": {setup: func(t *testing.T, s *Store) { t.Helper(); created(t, s, "i", grab.ProtocolTorrent, 0) }},
		"seen again": {setup: func(t *testing.T, s *Store) {
			t.Helper()
			if _, err := s.ClearUnreferenced(t.Context(), "hash-i"); err != nil {
				t.Fatal(err)
			}
		}},
		"within the retention": {edit: func(p *PruneLibraryItemParams) { p.UnreferencedBefore = clockAt(3) }},
		"another version":      {edit: func(p *PruneLibraryItemParams) { p.ExpectedUpdatedAt = clockAt(1) }},
		"unknown":              {edit: func(p *PruneLibraryItemParams) { p.ItemID = "missing" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			item := publish(t, s, published("hash-i"))
			if _, err := s.MarkUnreferenced(t.Context(), item.ID, clockAt(4)); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(t, s)
			}
			params := PruneLibraryItemParams{
				ItemID: item.ID, ExpectedUpdatedAt: item.UpdatedAt, UnreferencedBefore: clockAt(4), Reason: why,
				At: clockAt(9),
			}
			if tc.edit != nil {
				tc.edit(&params)
			}
			if pruned, err := s.PruneLibraryItem(t.Context(), params); err != nil || pruned != tc.pruned {
				t.Fatalf("pruned %v, %v; want %v", pruned, err, tc.pruned)
			}
			checkPruned(t, s, item, tc.pruned)
		})
	}
}

func TestAPruneAndANewGrabNeverBothWin(t *testing.T) {
	t.Parallel()
	s := openFile(t, filepath.Join(t.TempDir(), "decypharr.db"))
	for round := range 10 {
		id := string(rune('a' + round))
		wanted := published("hash-" + id)
		wanted.Active = libraryKey("realdebrid", "T"+id)
		wanted.Placements = []LibraryPlacement{{Key: wanted.Active}}
		item := publish(t, s, wanted)
		if _, err := s.MarkUnreferenced(t.Context(), item.ID, clockAt(4)); err != nil {
			t.Fatal(err)
		}
		st := admitted(t, id, grab.ProtocolTorrent, 0)
		st.LookupKey = item.ID
		var (
			both   sync.WaitGroup
			pruned bool
			errs   [2]error
		)
		both.Go(func() {
			pruned, errs[0] = s.PruneLibraryItem(t.Context(), PruneLibraryItemParams{
				ItemID: item.ID, ExpectedUpdatedAt: item.UpdatedAt, UnreferencedBefore: clockAt(4), Reason: why,
				At: clockAt(9),
			})
		})
		both.Go(func() { _, errs[1] = s.CreateGrab(t.Context(), st, "") })
		both.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatal(errs)
		}
		again, err := s.PruneLibraryItem(t.Context(), PruneLibraryItemParams{
			ItemID: item.ID, ExpectedUpdatedAt: item.UpdatedAt, UnreferencedBefore: clockAt(4), Reason: why,
			At: clockAt(10),
		})
		_, found, getErr := s.GetLibraryItem(t.Context(), item.ID)
		if err != nil || getErr != nil || again || found == pruned {
			t.Errorf("pruned %v, then again %v with the item there %v: %v, %v", pruned, again, found, err, getErr)
		}
	}
}
