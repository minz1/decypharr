package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/gorilla/sessions"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func pruneRequest(t *testing.T, handler http.HandlerFunc, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	handler(response, httptest.NewRequest(method, target, nil))
	return response
}

func decodeReport(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", response.Body.String(), err)
	}
	return body
}

func pruneServer(t *testing.T, root string, items ...store.LibraryItemSnapshot) (*Server, string) {
	t.Helper()
	mount := filepath.Join(t.TempDir(), "mnt")
	svc, cfg := testService(t, func(cfg *config.Config) {
		cfg.Mount.MountPath = mount
		cfg.Prune = config.Prune{
			Enabled: true, Mode: config.PruneModeReport, Interval: "1h", Grace: "168h", Roots: []string{root},
		}
	}, items...)
	return &Server{service: svc, config: cfg}, mount
}

func TestPruneStatusReturnsLastReport(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	s, mount := pruneServer(t, root,
		librarytest.Item(testHash, "Show", librarytest.File("a.mkv", 1)),
		librarytest.NZB("unused", "Unused", librarytest.File("b.mkv", 7)))
	if err := os.Symlink(filepath.Join(mount, "__all__", "Show", "a.mkv"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	run := decodeReport(t, pruneRequest(t, s.handlePruneRun, http.MethodPost, "/api/prune/run"))

	body := decodeReport(t, pruneRequest(t, s.handlePruneStatus, http.MethodGet, "/api/prune/status"))

	if !reflect.DeepEqual(run, body) || body["ran_at"] == nil || body["mode"] != "report" ||
		body["referenced"] != float64(1) || body["links"] != float64(1) {
		t.Fatalf("run %v, status %v", run, body)
	}
	candidates, _ := body["candidates"].([]any)
	if len(candidates) != 1 || candidates[0].(map[string]any)["name"] != "Unused" {
		t.Fatalf("candidates = %v, want the unused item", candidates)
	}
}

func TestPruneRunPassesAcceptBaseline(t *testing.T) {
	t.Parallel()
	for target, refused := range map[string]bool{
		"/api/prune/run":                       true,
		"/api/prune/run?accept_baseline=true":  false,
		"/api/prune/run?accept_baseline=false": true,
	} {
		root := t.TempDir()
		var items []store.LibraryItemSnapshot
		for i := range 10 {
			name := fmt.Sprintf("Show %d", i)
			items = append(items, librarytest.NZB(name, name, librarytest.File(name+".mkv", 1)))
		}
		s, mount := pruneServer(t, root, items...)
		links := make([]string, len(items))
		for i, item := range items {
			links[i] = filepath.Join(root, item.Name)
			if err := os.Symlink(filepath.Join(mount, "__all__", item.Name, item.Name+".mkv"), links[i]); err != nil {
				t.Fatal(err)
			}
		}
		pruneRequest(t, s.handlePruneRun, http.MethodPost, "/api/prune/run")
		for _, link := range links[1:] {
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
		}

		body := decodeReport(t, pruneRequest(t, s.handlePruneRun, http.MethodPost, target))

		if aborted, _ := body["aborted"].(string); (aborted != "") != refused {
			t.Fatalf("%s: body=%v, want refused %t", target, body, refused)
		}
	}
}

func TestPruneRunDisabledIsConflict(t *testing.T) {
	t.Parallel()
	svc, cfg := testService(t, nil)
	s := &Server{service: svc, config: cfg}
	response := pruneRequest(t, s.handlePruneRun, http.MethodPost, "/api/prune/run")
	if response.Code != http.StatusConflict || decodeReport(t, response)["error"] == nil {
		t.Fatalf("code=%d body=%s", response.Code, response.Body.String())
	}
}

func TestPruneRoutesRequireAuthentication(t *testing.T) {
	t.Parallel()
	downloads := t.TempDir()
	store := servicetest.Config(t, func(cfg *config.Config) {
		cfg.DownloadFolder = downloads
		cfg.Debrids = []config.Debrid{{Name: "realdebrid", APIKey: "key"}}
	})
	if err := store.Get().SaveAuth(&config.Auth{APIToken: "token", TokenOnly: true}); err != nil {
		t.Fatal(err)
	}
	server := newTestServer(t, store)
	server.cookie = sessions.NewCookieStore([]byte("test-secret"))
	handler := server.WebRoutes()
	for _, test := range []struct{ method, path string }{
		{http.MethodGet, "/api/prune/status"},
		{http.MethodPost, "/api/prune/run"},
		{http.MethodPost, "/api/prune/run?accept_baseline=true"},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(test.method, test.path, nil))
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s: status = %d", test.method, test.path, response.Code)
		}
	}
}
