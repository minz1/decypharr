package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

func TestImportPreservesPreparationErrors(t *testing.T) {
	t.Parallel()
	svc, _ := testService(t, nil)
	unavailable := httptest.NewServer(http.NotFoundHandler())
	defer unavailable.Close()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("urls", "invalid://torrent"); err != nil {
		t.Fatal(err)
	}
	file, err := form.CreateFormFile("files", "broken.torrent")
	if err != nil {
		t.Fatal(err)
	}
	if _, writeStringErr := io.WriteString(file, "not a torrent"); writeStringErr != nil {
		t.Fatal(writeStringErr)
	}
	if writeFieldErr := form.WriteField("nzbURLs", unavailable.URL+"/missing.nzb"); writeFieldErr != nil {
		t.Fatal(writeFieldErr)
	}
	if closeErr := form.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/add", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	response := httptest.NewRecorder()
	testServer(t, svc).handleAddContent(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var results []addResult
	if unmarshalErr := json.Unmarshal(response.Body.Bytes(), &results); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	sources := []string{"invalid://torrent", "broken.torrent", "/missing.nzb"}
	if len(results) != len(sources) {
		t.Fatalf("results=%d, want %d", len(results), len(sources))
	}
	for i, source := range sources {
		if results[i].Error == "" || results[i].Phase != "" || !strings.Contains(results[i].Error, source) ||
			strings.Contains(results[i].Error, "<nil>") {
			t.Errorf("result %d lost the source error: %+v", i, results[i])
		}
	}
}

func addMagnet(t *testing.T, s *Server, magnet string) []map[string]any {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("urls", magnet); err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("arr", "sonarr"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/add", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	response := httptest.NewRecorder()
	s.handleAddContent(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var results []map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &results); err != nil {
		t.Fatal(err)
	}
	return results
}

func TestAddResultNamesTheGrab(t *testing.T) {
	t.Parallel()
	svc, _ := testService(t, nil)
	s := testServer(t, svc)
	results := addMagnet(t, s, "magnet:?xt=urn:btih:"+testHash+"&dn=Show")
	if len(results) != 1 {
		t.Fatalf("results = %v, want one", results)
	}
	got := results[0]
	id, _ := got["id"].(string)
	held, found, err := svc.Store.GetGrab(t.Context(), id)
	if err != nil || !found {
		t.Fatalf("the added torrent has no grab: %v, %v", got, err)
	}
	if st := held.State; got["name"] != "Show" || got["phase"] != "queued" || st.LookupKey != testHash ||
		!st.Admission.Manual || st.Admission.OwningArr != "" {
		t.Errorf("result = %v for %+v, want a queued manual grab of Show", got, st)
	}
	if _, has := got["error"]; has {
		t.Errorf("a queued add carries an error: %v", got)
	}

	bad := addMagnet(t, s, "invalid://torrent")
	if len(bad) != 1 || bad[0]["error"] == nil || bad[0]["phase"] != nil {
		t.Errorf("a bad magnet = %v, want an error and no phase", bad)
	}
}

func TestAddRefusesAnUnknownAction(t *testing.T) {
	t.Parallel()
	svc, _ := testService(t, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/add", nil)
	request.Form = url.Values{"action": {"teleport"}}
	if _, err := parseAddOptions(request); err == nil {
		t.Fatal("an unknown action was accepted")
	}
	request.Form = url.Values{"arr": {" sonarr "}, "action": {"strm"}, "downloadUncached": {"true"}}
	options, err := parseAddOptions(request)
	if err != nil {
		t.Fatal(err)
	}
	magnet, err := options.base.WithMagnet("magnet:?xt=urn:btih:"+testHash+"&dn=Show", false)
	if err != nil {
		t.Fatal(err)
	}
	added, err := svc.Runtime.Commander().Add(t.Context(), magnet)
	if err != nil {
		t.Fatal(err)
	}
	if got := added.Grab.State.Admission; got.DownloadAction != profile.ActionSTRM || !got.DownloadUncached {
		t.Fatalf("admission = %+v, want the chosen action and uncached downloads", got)
	}
}
