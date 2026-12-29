package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/sessions"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

const mediafixerToken = "mediafixer-token"

func mediafixerFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "mediafixer", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func decodeInto[T any](t *testing.T, data []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func reencode(t *testing.T, v any) map[string]any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return decodeInto[map[string]any](t, data)
}

func assertContractFields(t *testing.T, what string, want, got map[string]any, fields ...string) {
	t.Helper()
	for _, field := range fields {
		wantValue, ok := want[field]
		if !ok {
			t.Fatalf("%s: the fixture has no %q", what, field)
		}
		gotValue, ok := got[field]
		if !ok {
			t.Errorf("%s: field %q is gone", what, field)
			continue
		}
		if !reflect.DeepEqual(wantValue, gotValue) && !sameInstant(wantValue, gotValue) {
			t.Errorf("%s: %q = %v, want %v", what, field, gotValue, wantValue)
		}
	}
}

func sameInstant(want, got any) bool {
	wantText, wantOK := want.(string)
	gotText, gotOK := got.(string)
	if !wantOK || !gotOK {
		return false
	}
	wantTime, wantErr := time.Parse(time.RFC3339, wantText)
	gotTime, gotErr := time.Parse(time.RFC3339, gotText)
	return wantErr == nil && gotErr == nil && wantTime.Equal(gotTime)
}

func mediafixerStore(t *testing.T) *config.Store {
	t.Helper()
	downloads := t.TempDir()
	store := servicetest.Config(t, func(cfg *config.Config) {
		cfg.DownloadFolder = downloads
		cfg.Debrids = []config.Debrid{{Name: "torbox", Provider: "torbox", APIKey: "key"}}
	})
	if err := store.Get().SaveAuth(&config.Auth{APIToken: mediafixerToken, TokenOnly: true}); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestMediafixerContractRoutes(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, mediafixerStore(t))
	server.cookie = sessions.NewCookieStore([]byte("test-secret"))
	routes, ok := server.WebRoutes().(chi.Routes)
	if !ok {
		t.Fatal("WebRoutes is not a chi router")
	}
	registered := make(map[string]bool)
	if err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		registered[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{
		"GET /api/torrents",
		"POST /api/repair/run",
		"GET /api/repair/status",
		"GET /api/repair/health",
		"POST /api/repair/health/{name}/check",
		"POST /api/mount/cache/cleanup",
	} {
		if !registered[route] {
			t.Errorf("route %s is gone", route)
		}
	}
}

func mediafixerGet(t *testing.T, server *Server, target string) []byte {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, target, nil)
	request.Header.Set("Authorization", "Bearer "+mediafixerToken)
	response := httptest.NewRecorder()
	server.WebRoutes().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	return response.Body.Bytes()
}

func mediafixerServer(t *testing.T, store *config.Store) *Server {
	t.Helper()
	server := newTestServer(t, store)
	server.service = servicetest.On(t, store)
	server.cookie = sessions.NewCookieStore([]byte("test-secret"))
	return server
}

type mediafixerTorrent struct {
	InfoHash       string    `json:"info_hash"`
	Name           string    `json:"name"`
	Size           int64     `json:"size"`
	Category       string    `json:"category"`
	ActiveProvider string    `json:"active_provider"`
	AddedOn        time.Time `json:"added_on"`
}

func TestMediafixerContractTorrentsByHash(t *testing.T) {
	t.Parallel()
	fixture := decodeInto[struct {
		Torrents []map[string]any `json:"torrents"`
	}](t, mediafixerFixture(t, "torrents.json"))
	listing := decodeInto[struct {
		Torrents []mediafixerTorrent `json:"torrents"`
	}](t, mediafixerFixture(t, "torrents.json"))
	want := listing.Torrents[0]
	store := mediafixerStore(t)
	servicetest.SeedTorrent(t, store, grab.NewParams{
		ID: "one", LookupKey: want.InfoHash, Protocol: grab.ProtocolTorrent, ReleaseName: want.Name, At: want.AddedOn,
	}, want.ActiveProvider, fmt.Sprintf(`{"size":%d}`, want.Size))

	body := decodeInto[struct {
		Total    int              `json:"total"`
		Torrents []map[string]any `json:"torrents"`
	}](t, mediafixerGet(t, mediafixerServer(t, store),
		"/api/torrents?search="+want.InfoHash+"&state=&page=1&limit=100"))
	if body.Total != 1 || len(body.Torrents) != 1 {
		t.Fatalf("listing = %+v, want one torrent", body)
	}
	assertContractFields(t, "GET /api/torrents", fixture.Torrents[0], body.Torrents[0],
		"name", "info_hash", "category", "state", "size", "progress", "added_on", "bad", "active_provider",
		"original_filename")
}

func TestMediafixerContractFolderLayout(t *testing.T) {
	t.Parallel()
	const release = "Show.Name.S01E06.1080p.WEB.h264-GROUP"
	held := librarytest.New(t, librarytest.Item(testHash, release, librarytest.File(release+".mkv", 1)))
	_, infos := held.GetEntryChildren(library.EntryAllFolder)
	if len(infos) != 1 || infos[0].Name() != release {
		t.Fatalf("%s lists %+v, want the release folder", library.EntryAllFolder, infos)
	}
}

func TestMediafixerContractRepairRun(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{"auto_repair": true, "unrestrict_link": true}`, `{"auto_repair": true}`} {
		decoder := json.NewDecoder(bytes.NewBufferString(body))
		decoder.DisallowUnknownFields()
		var request repairRunRequest
		if err := decoder.Decode(&request); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if request.AutoRepair == nil || !*request.AutoRepair {
			t.Fatalf("%s: auto_repair not read", body)
		}
		if want := strings.Contains(body, "unrestrict_link"); request.UnrestrictLink != want {
			t.Fatalf("%s: unrestrict_link = %v", body, request.UnrestrictLink)
		}
	}
	fixture := decodeInto[map[string]any](t, mediafixerFixture(t, "repair_run.json"))
	response := decodeInto[repairRunResponse](t, mediafixerFixture(t, "repair_run.json"))
	assertContractFields(t, "POST /api/repair/run", fixture, reencode(t, response), "run_id")
}

func TestMediafixerContractRepairStatus(t *testing.T) {
	t.Parallel()
	fixture := decodeInto[struct {
		ActiveRun map[string]any `json:"active_run"`
	}](t, mediafixerFixture(t, "repair_status_running.json"))
	status := decodeInto[service.RepairStatus](t, mediafixerFixture(t, "repair_status_running.json"))
	activeRun, ok := reencode(t, status)["active_run"].(map[string]any)
	if !ok {
		t.Fatalf("active_run = %+v", status.ActiveRun)
	}
	assertContractFields(t, "GET /api/repair/status active_run", fixture.ActiveRun, activeRun, "stage")

	idle := decodeInto[map[string]any](t,
		mediafixerGet(t, mediafixerServer(t, mediafixerStore(t)), "/api/repair/status"))
	if run, listed := idle["active_run"]; !listed || run != nil {
		t.Fatalf("an idle status reads as running: active_run = %v, listed %t", run, listed)
	}
}

func TestMediafixerContractRepairHealth(t *testing.T) {
	t.Parallel()
	fixture := decodeInto[[]map[string]any](t, mediafixerFixture(t, "repair_health.json"))
	release, ok := fixture[0]["entry_name"].(string)
	if !ok {
		t.Fatal("repair_health.json has no entry_name")
	}
	store := mediafixerStore(t)
	servicetest.Seed(t, store, librarytest.NZB("one", release, librarytest.File("a.mkv", 1)))
	servicetest.MarkBroken(t, store, "one", "sonarr", "torrent_not_found")
	health := decodeInto[[]map[string]any](t,
		mediafixerGet(t, mediafixerServer(t, store), "/api/repair/health?status=broken"))
	if len(health) != 1 {
		t.Fatalf("broken entries = %+v, want one", health)
	}
	assertContractFields(t, "GET /api/repair/health", fixture[0], health[0],
		"entry_name", "status", "file_count", "broken_count", "failure_reason")
}
