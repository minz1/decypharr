package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/manager"
	"github.com/sirrobot01/decypharr/pkg/manager/grab"
	"github.com/sirrobot01/decypharr/pkg/manager/managertest"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

func queueGrabAt(t *testing.T, mgr *manager.Manager, key string, st grab.State) {
	t.Helper()
	e := &storage.Entry{
		InfoHash: key, Name: key, Category: "sonarr", Protocol: config.ProtocolTorrent, Size: 100, Progress: 0.4,
	}
	switch st.Phase {
	case grab.PhaseProvider, grab.PhaseAwaitingLinks, grab.PhaseActing, grab.PhaseComplete:
		e.Providers = map[string]*storage.ProviderEntry{"realdebrid": {Provider: "realdebrid"}}
		e.SetActive("realdebrid", true)
	case grab.PhaseAbsent, grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting, grab.PhaseFailed,
		grab.PhaseDeleting:
	}
	st.Key = key
	switch st.Phase {
	case grab.PhaseFailed:
		if st.Failure.Reason == "" {
			st.Failure = grab.Failure{Reason: "refused", At: time.Now()}
		}
	case grab.PhaseDeleting:
		st.Cleanup = grab.Cleanup{DeleteFiles: true}
	case grab.PhaseAbsent, grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting, grab.PhaseProvider,
		grab.PhaseAwaitingLinks, grab.PhaseActing, grab.PhaseComplete:
	}
	if err := grab.Encode(grab.Grab{State: st, Entry: e}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Queue().Add(e); err != nil {
		t.Fatal(err)
	}
}

type dashboardItem struct {
	InfoHash string `json:"info_hash"`
	Phase    string `json:"phase"`
	Label    string `json:"label"`
}

func listDashboard(t *testing.T, s *Server, query string) []dashboardItem {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleGetTorrents(w, httptest.NewRequest(http.MethodGet, "/api/torrents"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var got struct {
		Torrents []dashboardItem `json:"torrents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got.Torrents
}

func TestTorrentsAPICarriesPhase(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) { cfg.UseAuth = false })
	s := &Server{manager: mgr, config: store}
	queueGrabAt(t, mgr, "busy", grab.State{Phase: grab.PhaseProvider})
	queueGrabAt(t, mgr, "done", grab.State{Phase: grab.PhaseComplete})
	queueGrabAt(t, mgr, "wait", grab.State{Phase: grab.PhaseThrottled})

	want := map[string][2]string{
		"busy": {"provider", "Downloading"}, "done": {"complete", "Completed"}, "wait": {"throttled", "Waiting"},
	}
	all := listDashboard(t, s, "")
	if len(all) != len(want) {
		t.Fatalf("listed %+v, want %d items", all, len(want))
	}
	for _, item := range all {
		if got := [2]string{item.Phase, item.Label}; got != want[item.InfoHash] {
			t.Errorf("%s lists %v, want %v", item.InfoHash, got, want[item.InfoHash])
		}
	}
	complete := listDashboard(t, s, "?state=complete")
	if len(complete) != 1 || complete[0].InfoHash != "done" {
		t.Fatalf("state=complete listed %+v, want only done", complete)
	}
}

func TestDeletingGrabOnDashboard(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) { cfg.UseAuth = false })
	s := &Server{manager: mgr, config: store}
	queueGrabAt(t, mgr, "going", grab.State{Phase: grab.PhaseDeleting})
	got := listDashboard(t, s, "")
	if len(got) != 1 || got[0].Phase != "deleting" || got[0].Label != "Deleting" {
		t.Fatalf("listed %+v, want the deleting grab with its label", got)
	}
}

func TestGetTorrentsFailureCauseOnlyWhileFailed(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) { cfg.UseAuth = false })
	s := &Server{manager: mgr, config: store}
	failure := grab.Failure{Reason: "r", Cause: grab.CauseSegmentsMissing, At: time.Now()}
	queueGrabAt(t, mgr, "dead", grab.State{Phase: grab.PhaseFailed, Failure: failure})
	queueGrabAt(t, mgr, "done", grab.State{Phase: grab.PhaseComplete, Failure: failure})

	w := httptest.NewRecorder()
	s.handleGetTorrents(w, httptest.NewRequest(http.MethodGet, "/api/torrents", nil))
	var got struct {
		Torrents []map[string]any `json:"torrents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	causes := map[string]any{}
	for _, item := range got.Torrents {
		causes[item["info_hash"].(string)] = item["failure_cause"]
	}
	if len(causes) != 2 || causes["dead"] != grab.CauseSegmentsMissing || causes["done"] != nil {
		t.Fatalf("failure_cause by torrent = %v, want only dead to carry it", causes)
	}
}

func TestGetTorrentsSaysWhyANZBWaitsToBeRetried(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) { cfg.UseAuth = false })
	s := &Server{manager: mgr, config: store}
	const reason = "usenet parse failed: connection reset"
	st := grab.State{Key: "wait", Phase: grab.PhaseSubmitting, NZB: true}
	st, _, err := grab.Transition(st, grab.Event{
		Kind: grab.EvParseResult, Outcome: grab.OutcomeThrottled, Reason: reason, At: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	e := &storage.Entry{InfoHash: "wait", Name: "wait", Protocol: config.ProtocolNZB, LastError: reason}
	if err = grab.Encode(grab.Grab{State: st, Entry: e}); err != nil {
		t.Fatal(err)
	}
	if err = mgr.Queue().Add(e); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	s.handleGetTorrents(w, httptest.NewRequest(http.MethodGet, "/api/torrents", nil))
	var got struct {
		Torrents []map[string]any `json:"torrents"`
	}
	if err = json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Torrents) != 1 || got.Torrents[0]["phase"] != "throttled" || got.Torrents[0]["last_error"] != reason {
		t.Fatalf("listed %v, want the waiting NZB with its reason", got.Torrents)
	}
}

func TestGetTorrentsArrFailOnlyWhileTold(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) { cfg.UseAuth = false })
	s := &Server{manager: mgr, config: store}
	failure := grab.Failure{Reason: "r", At: time.Now()}
	queueGrabAt(t, mgr, "told", grab.State{
		Phase: grab.PhaseFailed, Failure: failure, ArrFail: grab.ArrFail{State: grab.ArrFailSkipped, Arr: "sonarr"},
	})
	queueGrabAt(t, mgr, "plain", grab.State{Phase: grab.PhaseFailed, Failure: failure})

	w := httptest.NewRecorder()
	s.handleGetTorrents(w, httptest.NewRequest(http.MethodGet, "/api/torrents", nil))
	var got struct {
		Torrents []map[string]any `json:"torrents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	byHash := map[string]map[string]any{}
	for _, item := range got.Torrents {
		byHash[item["info_hash"].(string)] = item
	}
	fail, ok := byHash["told"]["arr_fail"].(map[string]any)
	if !ok || fail["state"] != "skipped" || fail["arr"] != "sonarr" {
		t.Fatalf("told arr_fail = %v, want skipped for sonarr", byHash["told"]["arr_fail"])
	}
	if _, present := byHash["plain"]["arr_fail"]; present {
		t.Fatalf("plain carries arr_fail: %v", byHash["plain"])
	}
}

func TestTheDeadlineViewNamesWhatTheGrabWaitsFor(t *testing.T) {
	t.Parallel()
	due := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		g    *grab.Gated
		want string
	}{
		{"none", nil, "null"},
		{
			"plain",
			&grab.Gated{Event: grab.Event{Kind: grab.EvPendingDeadline}, Due: due},
			`{"event":"` + grab.EvPendingDeadline.String() + `","due":"2026-11-20T10:00:00Z"}`,
		},
		{
			"links",
			&grab.Gated{Event: grab.Event{Kind: grab.EvLinkWaitExpired}, Due: due, WaitingForLinks: true},
			`{"event":"` + grab.EvLinkWaitExpired.String() + `","due":"2026-11-20T10:00:00Z","waiting_for":"links"}`,
		},
	}
	for _, c := range cases {
		got, err := json.Marshal(newDeadlineView(c.g))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestGetTorrentsOmitsTheDeadlineWhenTheGrabHasNone(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) { cfg.UseAuth = false })
	s := &Server{manager: mgr, config: store}
	queueGrabAt(t, mgr, "done", grab.State{Phase: grab.PhaseComplete})
	w := httptest.NewRecorder()
	s.handleGetTorrents(w, httptest.NewRequest(http.MethodGet, "/api/torrents", nil))
	var got struct {
		Torrents []map[string]any `json:"torrents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if _, present := got.Torrents[0]["deadline"]; present || len(got.Torrents) != 1 {
		t.Fatalf("listed %v, want one item with no deadline", got.Torrents)
	}
}
