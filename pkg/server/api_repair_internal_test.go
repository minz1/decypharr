package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func repairServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	store := servicetest.Config(t, nil)
	servicetest.Seed(t, store,
		librarytest.NZB("one", "Show", librarytest.File("show.mkv", 5)),
		librarytest.NZB("two", "Movie", librarytest.File("movie.mkv", 7)))
	servicetest.MarkBroken(t, store, "one", "sonarr", "articles are missing")
	s := &Server{service: servicetest.On(t, store), config: store, logger: zerolog.Nop()}
	router := chi.NewRouter()
	router.Get("/status", s.handleRepairStatus)
	router.Post("/run", s.handleRunRepair)
	router.Post("/stop", s.handleStopRepair)
	router.Get("/runs", s.handleListRepairRuns)
	router.Get("/health", s.handleListEntryHealth)
	router.Get("/health/{name}", s.handleGetEntryHealth)
	return s, router
}

func ask(t *testing.T, router http.Handler, method, target, body string, want int) []byte {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(method, target, strings.NewReader(body)))
	if response.Code != want {
		t.Fatalf(
			"%s %s %s: status = %d, want %d: %s",
			method,
			target,
			body,
			response.Code,
			want,
			response.Body.String(),
		)
	}
	return response.Body.Bytes()
}

func TestRepairHealthNamesTheBrokenFiles(t *testing.T) {
	t.Parallel()
	_, router := repairServer(t)
	status := decodeInto[service.RepairStatus](t, ask(t, router, http.MethodGet, "/status", "", http.StatusOK))
	if status.HealthCounts[service.HealthBroken] != 1 || status.HealthCounts[service.HealthHealthy] != 1 {
		t.Fatalf("health counts = %v, want one broken and one healthy", status.HealthCounts)
	}
	broken := decodeInto[[]service.ItemHealth](t,
		ask(t, router, http.MethodGet, "/health?status=broken", "", http.StatusOK))
	if len(broken) != 1 || broken[0].EntryName != "Show" || len(broken[0].BrokenFiles) != 1 {
		t.Fatalf("broken = %+v, want the one show", broken)
	}
	if file := broken[0].BrokenFiles[0]; file.FileName != "show.mkv" || file.Arr != "sonarr" ||
		file.Reason != "articles are missing" {
		t.Fatalf("broken file = %+v", file)
	}
	whole := decodeInto[service.ItemHealth](t, ask(t, router, http.MethodGet, "/health/Movie", "", http.StatusOK))
	if whole.Status != service.HealthHealthy || whole.ItemID != "two" {
		t.Fatalf("health of the movie = %+v", whole)
	}
	ask(t, router, http.MethodGet, "/health/None", "", http.StatusNotFound)
}

func TestRepairRunRefusals(t *testing.T) {
	t.Parallel()
	_, router := repairServer(t)
	for body, want := range map[string]int{
		`{"auto_repair":false}`:  http.StatusBadRequest,
		`{"protocol":"ftp"}`:     http.StatusBadRequest,
		`{"names":["None"]}`:     http.StatusBadRequest,
		`{"protocol":"torrent"}`: http.StatusNotFound,
		`{"names":`:              http.StatusBadRequest,
	} {
		ask(t, router, http.MethodPost, "/run", body, want)
	}
	ask(t, router, http.MethodPost, "/stop", "", http.StatusConflict)
	if runs := decodeInto[[]service.RepairRun](t,
		ask(t, router, http.MethodGet, "/runs", "", http.StatusOK)); runs == nil || len(runs) != 0 {
		t.Fatalf("runs = %v, want an empty list", runs)
	}
}

func TestRepairRunIsRecorded(t *testing.T) {
	t.Parallel()
	s, router := repairServer(t)
	started := decodeInto[repairRunResponse](t,
		ask(t, router, http.MethodPost, "/run", `{"names":["Movie"]}`, http.StatusOK))
	if started.RunID == "" {
		t.Fatal("the run has no id")
	}
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for s.service.RepairStatus().LastRun == nil {
		select {
		case <-poll.C:
		case <-t.Context().Done():
			t.Fatal("the run never ended")
		}
	}
	runs := decodeInto[[]service.RepairRun](t, ask(t, router, http.MethodGet, "/runs", "", http.StatusOK))
	if len(runs) != 1 || runs[0].ID != started.RunID || runs[0].Trigger != "manual" || runs[0].Stats.Checked != 1 {
		t.Fatalf("runs = %+v, want the one manual run of one item", runs)
	}
}
