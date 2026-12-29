package store

import (
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func TestCreateGrabRoundTrips(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	for _, protocol := range []grab.Protocol{grab.ProtocolTorrent, grab.ProtocolNZB} {
		st := admitted(t, string(protocol), protocol, 0)
		made, err := s.CreateGrab(t.Context(), st, `{"magnet":"m"}`)
		if err != nil {
			t.Fatal(err)
		}
		held := stored(t, s, st.ID)
		if made.State != st || held.State != st || held.PayloadJSON != `{"magnet":"m"}` || len(held.Placements) != 0 {
			t.Errorf("created %+v and read %+v, want %+v", made, held, st)
		}
	}
	created(t, s, "plain", grab.ProtocolTorrent, 0)
	if payload := stored(t, s, "plain").PayloadJSON; payload != "{}" {
		t.Errorf("an empty payload became %q", payload)
	}
	if _, found, err := s.GetGrab(t.Context(), "missing"); found || err != nil {
		t.Errorf("GetGrab(missing) = %v, %v", found, err)
	}
}

func TestCreateGrabTakesOnlyAFreshAdmission(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	created(t, s, "g", grab.ProtocolTorrent, 0)
	_, err := s.CreateGrab(t.Context(), admitted(t, "g", grab.ProtocolTorrent, 5), "")
	wantConflict(t, err, "a second grab with the id")
	for name, edit := range map[string]func(*grab.State){
		"another phase":    func(st *grab.State) { st.Phase = grab.PhaseActing },
		"a failure":        func(st *grab.State) { st.FailureSeq = 1 },
		"no lookup key":    func(st *grab.State) { st.LookupKey = "" },
		"shared directory": func(st *grab.State) { st.Admission.DownloadDir = "/downloads/tv/g" },
	} {
		st := admitted(t, "h", grab.ProtocolTorrent, 0)
		edit(&st)
		if made, createErr := s.CreateGrab(t.Context(), st, ""); createErr == nil {
			t.Errorf("%s was created: %+v", name, made)
		}
	}
	if _, err = s.CreateGrab(t.Context(), admitted(t, "h", grab.ProtocolTorrent, 0), "{"); err == nil {
		t.Error("a broken payload was stored")
	}
	if got := column(t, s.db, "SELECT id FROM grabs"); !slices.Equal(got, []string{"g"}) {
		t.Errorf("grabs = %q, want only g", got)
	}
}

func ids(grabs []GrabSnapshot) []string {
	out := make([]string, 0, len(grabs))
	for _, held := range grabs {
		out = append(out, held.State.ID)
	}
	return out
}

func TestListGrabs(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	created(t, s, "c", grab.ProtocolNZB, 1)
	created(t, s, "b", grab.ProtocolTorrent, 2)
	created(t, s, "a", grab.ProtocolTorrent, 2)
	placed(t, s, "p")
	for name, tc := range map[string]struct {
		filter GrabFilter
		want   []string
	}{
		"all, oldest first": {GrabFilter{}, []string{"p", "c", "a", "b"}},
		"by phase":          {GrabFilter{Phases: []grab.Phase{grab.PhaseQueued}}, []string{"c", "a", "b"}},
		"by phases":         {GrabFilter{Phases: grab.Phases()}, []string{"p", "c", "a", "b"}},
		"by protocol":       {GrabFilter{Protocol: grab.ProtocolNZB}, []string{"c"}},
		"by profile":        {GrabFilter{ProfileName: "radarr"}, []string{}},
		"by category":       {GrabFilter{Category: "tv", Protocol: grab.ProtocolNZB}, []string{"c"}},
		"other category":    {GrabFilter{Category: "movies"}, []string{}},
	} {
		got, err := s.ListGrabs(t.Context(), tc.filter)
		if err != nil || !slices.Equal(ids(got), tc.want) {
			t.Errorf("%s = %q, %v; want %q", name, ids(got), err, tc.want)
		}
	}
}

func TestFindGrabsByLookupKey(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	for i, given := range []struct {
		id, key  string
		protocol grab.Protocol
	}{
		{"g1", "ABCDEF", grab.ProtocolTorrent}, {"g2", "abcdef", grab.ProtocolTorrent},
		{"n1", "NzbId", grab.ProtocolNZB}, {"n2", "nzbid", grab.ProtocolNZB},
	} {
		fresh := admitted(t, given.id, given.protocol, i)
		st, err := grab.New(grab.NewParams{
			ID: given.id, LookupKey: given.key, Protocol: given.protocol, ReleaseName: "Release",
			Admission: fresh.Admission, At: clockAt(i),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.CreateGrab(t.Context(), st, ""); err != nil {
			t.Fatal(err)
		}
	}
	for key, want := range map[string][]string{
		"ABCDEF": {"g1", "g2"}, "abcdef": {"g1", "g2"}, "NzbId": {"n1"}, "nzbid": {"n2"}, "NZBID": {}, "": {},
	} {
		got, err := s.FindGrabsByLookupKey(t.Context(), key)
		if err != nil || !slices.Equal(ids(got), want) {
			t.Errorf("grabs of %q = %q, %v; want %q", key, ids(got), err, want)
		}
	}
}

func TestSnapshotsShareNoMemory(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	placed(t, s, "g")
	held := stored(t, s, "g")
	held.Placements[0].Status = PlacementDropped
	if again := stored(t, s, "g"); again.Placements[0].Status != PlacementQueued {
		t.Errorf("a snapshot changed the store: %+v", again.Placements)
	}
}

func TestDeleteGrabOnlyAfterItsCleanupIsOwed(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := placed(t, s, "g")
	_, err := s.DeleteGrab(t.Context(), "g")
	wantConflict(t, err, "deleting a grab that owes its cleanup")
	commit(t, s, st, grab.DeleteRequested{At: clockAt(9)})
	for _, want := range []bool{true, false} {
		if deleted, deleteErr := s.DeleteGrab(t.Context(), "g"); deleteErr != nil || deleted != want {
			t.Errorf("DeleteGrab = %v, %v; want %v", deleted, deleteErr, want)
		}
	}
	if left := column(t, s.db, "SELECT count(*) FROM placements"); left[0] != "0" {
		t.Errorf("%s placements outlive their grab", left[0])
	}
	want := []string{"dir_cleanup:g pending", "provider_delete:g:1 pending"}
	if got := summary(listed(t, s, OutboxFilter{})); !slices.Equal(got, want) {
		t.Errorf("the outbox holds %q, want %q", got, want)
	}
}

func TestPlacementReferenceCount(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	want := func(count int, what string) {
		t.Helper()
		if got, err := s.PlacementReferenceCount(
			t.Context(),
			"realdebrid",
			"main",
			torrent,
		); err != nil ||
			got != count {
			t.Errorf("%s: %d references, %v; want %d", what, got, err, count)
		}
	}
	want(0, "an empty store")
	first := placed(t, s, "a")
	placed(t, s, "b")
	want(2, "two grabs")
	if _, err := s.PublishLibraryItem(t.Context(), published("i")); err != nil {
		t.Fatal(err)
	}
	want(3, "two grabs and an item")
	rejected(t, s, "c")
	want(3, "a rejected grab more")
	commit(t, s, first, grab.DeleteRequested{At: clockAt(9)})
	want(2, "one grab and an item")
	for _, other := range [][3]string{
		{"torbox", "main", torrent}, {"realdebrid", "spare", torrent}, {"realdebrid", "main", "abc"},
	} {
		if got, err := s.PlacementReferenceCount(t.Context(), other[0], other[1], other[2]); err != nil || got != 0 {
			t.Errorf("%q has %d references, %v", other, got, err)
		}
	}
}

func TestACorruptGrabIsReported(t *testing.T) {
	t.Parallel()
	s := filledStore(t)
	if _, found, err := s.GetGrab(t.Context(), "g"); err != nil || !found {
		t.Fatalf("GetGrab = %v, %v", found, err)
	}
	if err := update(t, s, "grabs.phase", "queued"); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"PRAGMA ignore_check_constraints = ON", "UPDATE grabs SET phase = 'invalid'",
	} {
		if _, err := s.db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	if got, _, err := s.GetGrab(t.Context(), "g"); err == nil {
		t.Errorf("an unknown phase was read as %+v", got)
	}
}
