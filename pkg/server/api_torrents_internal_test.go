package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

const (
	testHash   = "0123456789abcdef0123456789abcdef01234567"
	parseError = "the archive is encrypted"
)

func nzbParams(id string) grab.NewParams {
	return grab.NewParams{ID: id, LookupKey: id, Protocol: grab.ProtocolNZB, ReleaseName: "Release " + id}
}

func failedNZB(at time.Time) []grab.Event {
	return []grab.Event{grab.SubmitStarted{At: at}, grab.UsenetFailed{Reason: parseError, At: at}}
}

func finishedNZB(at time.Time) []grab.Event {
	return []grab.Event{
		grab.SubmitStarted{At: at}, grab.UsenetReady{NZBMetaID: "manifest", At: at}, grab.ActionCompleted{At: at},
	}
}

func dashboardServer(t *testing.T, store *config.Store) *Server {
	t.Helper()
	return &Server{service: servicetest.On(t, store), config: store, logger: zerolog.Nop()}
}

func listDashboard(t *testing.T, s *Server, query string) []torrentView {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleGetTorrents(w, httptest.NewRequest(http.MethodGet, "/api/torrents"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var got struct {
		Torrents []torrentView `json:"torrents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got.Torrents
}

func TestTorrentsAPIListsGrabsWithTheirPhase(t *testing.T) {
	t.Parallel()
	store := servicetest.Config(t, nil)
	now := time.Now()
	servicetest.SeedGrab(t, store, nzbParams("done"), finishedNZB(now)...)
	servicetest.SeedGrab(t, store, nzbParams("dead"), failedNZB(now)...)
	s := dashboardServer(t, store)

	want := map[string][3]string{
		"done": {"complete", "Completed", ""}, "dead": {"failed", "Failed", parseError},
	}
	all := listDashboard(t, s, "")
	if len(all) != len(want) {
		t.Fatalf("listed %+v, want %d items", all, len(want))
	}
	for _, item := range all {
		if got := [3]string{item.Phase, item.Label, item.FailureReason}; got != want[item.ID] {
			t.Errorf("%s lists %v, want %v", item.ID, got, want[item.ID])
		}
	}
	for query, id := range map[string]string{
		"?state=complete": "done", "?search=RELEASE+dead": "dead", "?state=failed&category=sonarr": "dead",
	} {
		if got := listDashboard(t, s, query); len(got) != 1 || got[0].ID != id {
			t.Errorf("%s listed %+v, want only %s", query, got, id)
		}
	}
	if got := listDashboard(t, s, "?category=radarr"); len(got) != 0 {
		t.Errorf("another category listed %+v", got)
	}
}

func TestEveryPhaseHasALabel(t *testing.T) {
	t.Parallel()
	seen := map[string]grab.Phase{}
	for _, phase := range grab.Phases() {
		label := phaseLabel(phase)
		if other, taken := seen[label]; taken || label == phaseLabel(grab.PhaseInvalid) {
			t.Errorf("phase %s has the label %q, like %s", phase, label, other)
		}
		seen[label] = phase
	}
}

func TestTorrentViewSaysHowTheArrWasTold(t *testing.T) {
	t.Parallel()
	due := time.Now().Add(time.Minute)
	failed := store.GrabSnapshot{State: grab.State{ID: "g", Phase: grab.PhaseFailed, FailureSeq: 2}}
	owed := store.OutboxIntent{
		Intent: grab.Intent{GrabID: "g", Arr: "sonarr", FailureSeq: 2}, State: store.IntentPending,
		Attempts: 3, LastError: "refused", NextAttemptAt: due,
	}
	view := newTorrentView(failed, nil, map[string]store.OutboxIntent{"g": owed})
	want := arrFailView{Arr: "sonarr", State: store.IntentPending, Attempts: 3, LastError: "refused", NextRetry: due}
	if view.ArrFail == nil || *view.ArrFail != want {
		t.Fatalf("arr_fail = %+v, want %+v", view.ArrFail, want)
	}
	owed.Intent.FailureSeq = 1
	if view = newTorrentView(failed, nil, map[string]store.OutboxIntent{"g": owed}); view.ArrFail != nil {
		t.Fatalf("an earlier failure is still shown: %+v", view.ArrFail)
	}
	view = newTorrentView(failed, &library.Entry{Bad: true}, nil)
	if !view.Bad || view.ArrFail != nil {
		t.Fatalf("view = %+v, want a bad item nobody was told about", view)
	}
}

func deleteRouter(s *Server) http.Handler {
	router := chi.NewRouter()
	router.Delete("/torrents/{id}", s.handleDeleteTorrent)
	router.Delete("/torrents", s.handleDeleteTorrents)
	return router
}

func TestDashboardDelete(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		path     string
		code     int
		keepItem bool
	}{
		"grab only":          {path: "/torrents/one", code: http.StatusOK, keepItem: true},
		"grab and item":      {path: "/torrents/one?removeFromLibrary=true", code: http.StatusOK},
		"several":            {path: "/torrents?ids=one&removeFromLibrary=true", code: http.StatusOK},
		"unknown":            {path: "/torrents/none", code: http.StatusNotFound, keepItem: true},
		"no selection":       {path: "/torrents", code: http.StatusBadRequest, keepItem: true},
		"one of two unknown": {path: "/torrents?ids=one,none", code: http.StatusNotFound, keepItem: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := servicetest.Config(t, nil)
			servicetest.Seed(t, store, librarytest.NZB("one", "Release one", librarytest.File("book.epub", 5)))
			servicetest.SeedGrab(t, store, nzbParams("one"), finishedNZB(time.Now())...)
			s := dashboardServer(t, store)
			w := httptest.NewRecorder()
			deleteRouter(s).ServeHTTP(w, httptest.NewRequest(http.MethodDelete, tc.path, nil))
			if w.Code != tc.code {
				t.Fatalf("delete status = %d: %s", w.Code, w.Body.String())
			}
			items, err := s.service.Store.ListLibraryItems(t.Context())
			if err != nil || (len(items) == 1) != tc.keepItem {
				t.Fatalf("library after the delete = %+v, %v; want the item kept: %t", items, err, tc.keepItem)
			}
		})
	}
}

func queued(t *testing.T, svc *service.Service, release string) grab.State {
	t.Helper()
	added, err := svc.Runtime.Commander().Add(t.Context(), api.AddRequest{
		Protocol: grab.ProtocolTorrent, Category: "sonarr", ReleaseName: release, InfoHash: testHash,
		Magnet: "magnet:?xt=urn:btih:" + testHash + "&dn=" + release,
	})
	if err != nil || added.Status != api.AddAccepted {
		t.Fatalf("Add = %+v, %v", added, err)
	}
	return added.Grab.State
}

func TestTorrentsSearchFindsAnInfoHash(t *testing.T) {
	t.Parallel()
	s := dashboardServer(t, servicetest.Config(t, nil))
	st := queued(t, s.service, "Show")
	got := listDashboard(t, s, "?search="+strings.ToUpper(testHash))
	if len(got) != 1 || got[0].ID != st.ID || got[0].InfoHash != testHash || got[0].Category != "sonarr" {
		t.Fatalf("search by hash = %+v", got)
	}
}
