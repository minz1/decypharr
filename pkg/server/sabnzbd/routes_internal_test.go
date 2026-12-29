package sabnzbd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/arr"
	"github.com/sirrobot01/decypharr/pkg/manager"
	"github.com/sirrobot01/decypharr/pkg/manager/grab"
	"github.com/sirrobot01/decypharr/pkg/manager/managertest"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

// newContractRouter starts a manager with token-only auth ("test-token").
func newContractRouter(t *testing.T) (*SABnzbd, http.Handler, *manager.Manager) {
	t.Helper()
	return newContractRouterLogged(t, zerolog.Nop())
}

func newContractRouterLogged(t *testing.T, log zerolog.Logger) (*SABnzbd, http.Handler, *manager.Manager) {
	t.Helper()
	downloads := t.TempDir()
	mgr, store := managertest.New(t, func(c *config.Config) {
		c.UseAuth = true
		c.Auth = &config.Auth{APIToken: "test-token", TokenOnly: true}
		c.DownloadFolder = downloads
	})
	sab := New(mgr, store, log)
	return sab, sab.Routes(), mgr
}

// sabRequest sends values in the query (GET) or as a form body (POST).
func sabRequest(method string, values url.Values) *http.Request {
	if method == http.MethodPost {
		req := httptest.NewRequest(method, "/api/", strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req
	}
	return httptest.NewRequest(method, "/api/?"+values.Encode(), nil)
}

func addQueueFixtures(t *testing.T, mgr *manager.Manager) {
	t.Helper()
	for i, tc := range []struct {
		category string
		protocol config.Protocol
		phase    grab.Phase
	}{
		{"tv", config.ProtocolNZB, grab.PhaseProvider},
		{"movies", config.ProtocolNZB, grab.PhaseProvider},
		{"tv", config.ProtocolTorrent, grab.PhaseProvider},
		{"tv", config.ProtocolNZB, grab.PhaseComplete},
	} {
		entry := &storage.Entry{
			InfoHash: fmt.Sprintf("entry-%d", i),
			Name:     fmt.Sprintf("Release%d.nzb", i),
			Category: tc.category,
			Protocol: tc.protocol,
			Size:     4 << 20,
			Progress: 0.25,
			SavePath: t.TempDir(),
		}
		queueGrab(t, mgr, entry, tc.phase)
	}
}

func checkQueueSlot(t *testing.T, body []byte) {
	t.Helper()
	var got QueueResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Status || got.Version != Version || len(got.Queue.Slots) != 1 {
		t.Fatalf("queue = %#v", got)
	}
	slot := got.Queue.Slots[0]
	if slot.NzoID != "entry-0" || slot.Cat != "tv" || slot.Filename != "Release0.nzb" || slot.Mb != "4.00" ||
		slot.MBLeft != "3.00" || slot.Percentage != "25" || slot.Status != StatusDownloading || slot.Labels == nil {
		t.Fatalf("slot = %#v", slot)
	}
}

func TestRouterQueueContracts(t *testing.T) {
	t.Parallel()
	_, router, mgr := newContractRouter(t)
	addQueueFixtures(t, mgr)
	for _, tc := range []struct {
		name, method, key, token string
		wantStatus               int
	}{
		{"query", http.MethodGet, "category", "test-token", 200},
		{"form", http.MethodPost, "category", "test-token", 200},
		{"category alias", http.MethodGet, "cat", "test-token", 200},
		{"form category alias", http.MethodPost, "cat", "test-token", 200},
		{"wrong token", http.MethodGet, "category", "wrong", 401},
		{"missing token", http.MethodGet, "category", "", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			values := url.Values{"mode": {"queue"}, tc.key: {"tv"}, "ma_password": {tc.token}}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, sabRequest(tc.method, values))
			if response.Code != tc.wantStatus {
				t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
			}
			if tc.wantStatus == 200 {
				checkQueueSlot(t, response.Body.Bytes())
			}
		})
	}
}

func TestRouterUnknownMode(t *testing.T) {
	t.Parallel()
	_, router, _ := newContractRouter(t)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/?mode=unknown&ma_password=test-token", nil))
	if response.Code != 404 {
		t.Fatalf("status = %d", response.Code)
	}
}

func TestRouterAuthenticatedArrSurvivesModeParsing(t *testing.T) {
	t.Parallel()
	sab, _, mgr := newContractRouter(t)
	uncached := true
	mgr.Arr().AddOrUpdate(arr.Arr{
		Name: "tv", Host: "https://arr.example.test", Token: "arr-token",
		Source: arr.SourceManual, DownloadUncached: &uncached,
	})
	reached := false
	handler := sab.categoryContext(
		sab.authContext(sab.modeContext(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			reached = true
			a := getArrFromContext(r.Context())
			if a.Name != "tv" || a.Host != "https://arr.example.test" || a.Source != arr.SourceManual ||
				a.DownloadUncached == nil || !*a.DownloadUncached {
				t.Errorf("Arr = %#v", a)
			}
		}))),
	)
	response := httptest.NewRecorder()
	handler.ServeHTTP(
		response,
		httptest.NewRequest(http.MethodGet, "/api/?mode=queue&category=tv&ma_password=test-token", nil),
	)
	if !reached {
		t.Fatalf("handler rejected request: %d", response.Code)
	}
}

// addDeleteFixtures queues four failed-or-active entries named after the
// case; entry 0 is the delete target (with a directory instead of a staged
// file when its cleanup must fail).
func addDeleteFixtures(t *testing.T, mgr *manager.Manager, name string) []*storage.Entry {
	t.Helper()
	entries := make([]*storage.Entry, 4)
	for i := range entries {
		category := "delete-tv"
		if i == 1 {
			category = "delete-movies"
		}
		entries[i] = &storage.Entry{
			InfoHash: fmt.Sprintf("%s-%d", name, i),
			Name:     "Release.nzb",
			Category: category,
			Protocol: config.ProtocolNZB,
			SavePath: t.TempDir(),
			Magnet:   filepath.Join(t.TempDir(), "staged.nzb"),
		}
		if i == 2 {
			entries[i].Protocol = config.ProtocolTorrent
		}
		phase := grab.PhaseFailed
		if i == 3 {
			phase = grab.PhaseProvider
		}
		stageDeleteFiles(t, entries[i], name == "cleanup failure" && i == 0)
		queueGrab(t, mgr, entries[i], phase)
	}
	return entries
}

func stageDeleteFiles(t *testing.T, entry *storage.Entry, blockRemoval bool) {
	t.Helper()
	if blockRemoval {
		mustMkdir(t, entry.Magnet)
		mustWrite(t, filepath.Join(entry.Magnet, "block-removal"), "keep")
	} else {
		mustWrite(t, entry.Magnet, "staged")
	}
	if err := os.MkdirAll(entry.DownloadPath(""), 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(entry.DownloadPath(""), "movie.mkv"), "movie")
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkDeleted(t *testing.T, mgr *manager.Manager, entries []*storage.Entry, wantDeleted bool) {
	t.Helper()
	for i, entry := range entries {
		deleted := i == 0 && wantDeleted
		if deleted {
			if err := mgr.AwaitGone(t.Context(), entry.InfoHash); err != nil {
				t.Fatal(err)
			}
		}
		_, err := mgr.Queue().GetTorrent(entry.InfoHash)
		if deleted && err == nil || !deleted && err != nil {
			t.Errorf("entry %s, deleted=%v, error=%v", entry.InfoHash, deleted, err)
		}
		for _, path := range []string{entry.Magnet, entry.DownloadPath("")} {
			_, statErr := os.Stat(path)
			if deleted && !errors.Is(statErr, os.ErrNotExist) || !deleted && statErr != nil {
				t.Errorf("path %s, deleted=%v, error=%v", path, deleted, statErr)
			}
		}
	}
}

func TestRouterQueueDelete(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, value, method string
		wantStatus          int
		wantDeleted         bool
	}{
		{"one", "target", http.MethodGet, 200, true},
		{"form deletion", "target", http.MethodPost, 200, true},
		{"partial", "target,missing", http.MethodGet, 200, true},
		{"all missing", "missing", http.MethodGet, 200, false},
		{"empty", "", http.MethodGet, 400, false},
		{"cleanup failure", "target", http.MethodGet, 200, false},
		{"failed category", "failed", http.MethodGet, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Each case gets its own queue: "failed" deletes every failed
			// entry, including another case's fixtures.
			_, router, mgr := newContractRouter(t)
			entries := addDeleteFixtures(t, mgr, tc.name)
			values := url.Values{
				"mode":        {"queue"},
				"name":        {"delete"},
				"value":       {strings.ReplaceAll(tc.value, "target", entries[0].InfoHash)},
				"category":    {"delete-tv"},
				"ma_password": {"test-token"},
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, sabRequest(tc.method, values))
			if response.Code != tc.wantStatus {
				t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
			}
			var got StatusResponse
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Status != (tc.wantStatus == 200) {
				t.Fatalf("response = %#v", got)
			}
			checkDeleted(t, mgr, entries, tc.wantDeleted)
		})
	}
}

// An NZB fetched by URL is requested with the configured nzb_user_agent;
// indexers often refuse Go's default.
func TestAddNZBURLSendsConfiguredUserAgent(t *testing.T) {
	t.Parallel()
	gotAgent := make(chan string, 1)
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAgent <- r.UserAgent()
		http.Error(w, "gone", http.StatusNotFound)
	}))
	t.Cleanup(indexer.Close)

	mgr, store := managertest.New(t, func(c *config.Config) {
		c.NZBUserAgent = "decypharr-test/1.0"
		c.DownloadFolder = t.TempDir()
	})
	sab := New(mgr, store, zerolog.Nop())
	if _, err := sab.addNZBURL(t.Context(), indexer.URL+"/get.nzb", arr.Arr{Name: "sonarr"}, "", ""); err == nil {
		t.Fatal("a 404 NZB was accepted")
	}
	if agent := <-gotAgent; agent != "decypharr-test/1.0" {
		t.Fatalf("User-Agent = %q, want the configured nzb_user_agent", agent)
	}
}

// A SAB delete of a failed NZB removes its staged NZB and its download files.
func TestDeleteFailedNZBRemovesItsStagedNZBAndFiles(t *testing.T) {
	t.Parallel()
	_, router, mgr := newContractRouter(t)
	staged := filepath.Join(t.TempDir(), "job.queued")
	if err := os.WriteFile(staged, []byte("<nzb/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	failedAt := time.Now().Add(-time.Hour)
	entry := &storage.Entry{
		InfoHash: "failed-nzb", Name: "Release.nzb", Category: "tv", Protocol: config.ProtocolNZB,
		LastError: "missing segments", LastErrorTime: &failedAt, ErrorCount: 1,
		Magnet: staged, SavePath: filepath.Join(t.TempDir(), "downloads"),
	}
	downloaded := entry.DownloadPath("")
	if err := os.MkdirAll(downloaded, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(downloaded, "video.mkv"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	queueGrab(t, mgr, entry, grab.PhaseFailed)

	values := url.Values{
		"mode": {"queue"}, "name": {"delete"}, "value": {entry.InfoHash}, "category": {"tv"},
		"ma_password": {"test-token"},
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, sabRequest(http.MethodGet, values))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if err := mgr.AwaitGone(t.Context(), entry.InfoHash); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{staged, downloaded} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s still on disk after the delete: %v", path, err)
		}
	}
}

func TestSABDeleteLogsEachIDAndDelFiles(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	_, router, _ := newContractRouterLogged(t, zerolog.New(&buf))
	send := func(values url.Values) {
		t.Helper()
		values.Set("mode", "queue")
		values.Set("name", "delete")
		values.Set("category", "delete-tv")
		values.Set("ma_password", "test-token")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, sabRequest(http.MethodGet, values))
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
		}
	}
	send(url.Values{"value": {"a,b"}, "del_files": {"0"}})
	send(url.Values{"value": {"failed"}, "del_files": {"true"}})

	byID, bulk := sabDeleteRecords(t, &buf)
	for _, id := range []string{"a", "b"} {
		rec := byID[id]
		if rec == nil || rec["del_files"] != "0" || rec["category"] != "delete-tv" {
			t.Fatalf("record for %s = %v", id, rec)
		}
	}
	if len(byID) != 2 {
		t.Fatalf("per-id records = %v, want exactly a and b", byID)
	}
	if len(bulk) != 1 || bulk[0]["category"] != "delete-tv" || bulk[0]["del_files"] != "true" {
		t.Fatalf("bulk records = %v", bulk)
	}
}

func sabDeleteRecords(t *testing.T, buf *bytes.Buffer) (map[string]map[string]any, []map[string]any) {
	t.Helper()
	byID := map[string]map[string]any{}
	var bulk []map[string]any
	for line := range bytes.SplitSeq(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		rec := map[string]any{}
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec["level"] != "info" {
			continue
		}
		switch rec["message"] {
		case "SAB delete":
			id := fmt.Sprint(rec["nzo_id"])
			if byID[id] != nil {
				t.Fatalf("more than one SAB delete record for %s", id)
			}
			byID[id] = rec
		case "SAB delete of failed NZBs":
			bulk = append(bulk, rec)
		}
	}
	return byID, bulk
}

func TestAddURLFailureReturnsStatusFalseNot5xx(t *testing.T) {
	t.Parallel()
	_, router, _ := newContractRouter(t)
	nzbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<nzb></nzb>`))
	}))
	defer nzbServer.Close()

	values := url.Values{
		"mode":        {"addurl"},
		"name":        {nzbServer.URL + "/broken.nzb"},
		"cat":         {"tv"},
		"ma_password": {"test-token"},
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, sabRequest(http.MethodPost, values))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", response.Code, response.Body.String())
	}
	var got struct {
		Status bool   `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status || got.Error == "" {
		t.Fatalf("response = %#v, want status=false with error", got)
	}
}
