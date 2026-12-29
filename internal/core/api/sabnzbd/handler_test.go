package sabnzbd_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/apitest"
	"github.com/sirrobot01/decypharr/internal/core/api/sabnzbd"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

type client struct {
	rig     apitest.Rig
	handler http.Handler
}

type slot struct {
	Status      string `json:"status"`
	Name        string `json:"name"`
	Filename    string `json:"filename"`
	NzoID       string `json:"nzo_id"`
	Category    string `json:"category"`
	Cat         string `json:"cat"`
	FailMessage string `json:"fail_message"`
	Storage     string `json:"storage"`
	Bytes       int64  `json:"bytes"`
	MB          string `json:"mb"`
	Size        string `json:"size"`
	Percentage  string `json:"percentage"`
}

type added struct {
	Status bool     `json:"status"`
	NzoIDs []string `json:"nzo_ids"`
	Error  string   `json:"error"`
}

func newClient(t *testing.T, config func(*sabnzbd.Config)) client {
	t.Helper()
	rig := apitest.NewRig(t)
	options := sabnzbd.Config{
		Reader: rig.Store, Commander: rig.Commander, Profiles: rig.Profiles,
		Gate: apitest.Gate(t, apitest.Verifier()), DownloadRoot: apitest.Root,
	}
	if config != nil {
		config(&options)
	}
	handler, err := sabnzbd.New(options)
	if err != nil {
		t.Fatal(err)
	}
	return client{rig: rig, handler: handler}
}

func (c client) get(t *testing.T, query string) *httptest.ResponseRecorder {
	t.Helper()
	return apitest.Do(t, c.handler, apitest.Request{Target: "/api?apikey=" + apitest.Token + "&" + query})
}

func (c client) upload(t *testing.T, form url.Values, files ...api.Upload) added {
	t.Helper()
	got := apitest.Do(t, c.handler, apitest.Request{
		Target: "/api?mode=addfile&apikey=" + apitest.Token, Form: form, Files: files,
	})
	return reply(t, got)
}

func reply(t *testing.T, got *httptest.ResponseRecorder) added {
	t.Helper()
	var out added
	if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil || got.Code != http.StatusOK {
		t.Fatalf("add: %d %s", got.Code, got.Body)
	}
	return out
}

func nzb(filename string) api.Upload {
	return api.Upload{Field: "name", Filename: filename, Content: []byte(apitest.NZB)}
}

func (c client) add(t *testing.T, category string) string {
	t.Helper()
	got := c.upload(t, url.Values{"cat": {category}}, nzb("Show.S01E01.nzb"))
	if !got.Status || len(got.NzoIDs) != 1 {
		t.Fatalf("add: %+v", got)
	}
	return got.NzoIDs[0]
}

func (c client) queue(t *testing.T, query string) []slot {
	t.Helper()
	var out struct {
		Queue struct {
			Slots []slot `json:"slots"`
		} `json:"queue"`
	}
	got := c.get(t, "mode=queue&"+query)
	if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil || got.Code != http.StatusOK {
		t.Fatalf("queue: %d %s", got.Code, got.Body)
	}
	return out.Queue.Slots
}

func (c client) history(t *testing.T, query string) []slot {
	t.Helper()
	var out struct {
		History struct {
			Slots []slot `json:"slots"`
		} `json:"history"`
	}
	got := c.get(t, "mode=history&"+query)
	if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil || got.Code != http.StatusOK {
		t.Fatalf("history: %d %s", got.Code, got.Body)
	}
	return out.History.Slots
}

func TestCategoriesShape(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	want := `{"categories":["*","books","Movies","tv"]}` + "\n"
	if got := c.get(t, "mode=get_cats"); got.Body.String() != want {
		t.Errorf("get_cats %s", got.Body)
	}
}

func TestConfigShape(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	item := func(name, order string) string {
		return `{"name":"` + name + `","order":` + order + `,"pp":"3","script":"None",` +
			`"dir":"/data/downloads/` + name + `","newzbin":"","priority":"0"}`
	}
	want := `{"config":{"misc":{"complete_dir":"/data/downloads","download_dir":"/data/downloads",` +
		`"language":"en","refresh_rate":"1","queue_complete":"0","config_lock":"0","pre_check":false,` +
		`"history_retention":"","history_retention_option":"all","history_retention_number":0,` +
		`"tv_categories":[],"enable_tv_sorting":false,"movie_categories":[],"enable_movie_sorting":false,` +
		`"date_categories":[],"enable_date_sorting":false},"categories":[` +
		item("books", "1") + "," + item("Movies", "2") + "," + item("tv", "3") +
		`],"servers":[],"sorters":[]}}` + "\n"
	for _, mode := range []string{"get_config", "config"} {
		if got := c.get(t, "mode="+mode); got.Body.String() != want {
			t.Errorf("%s %s", mode, got.Body)
		}
	}
}

func TestSmallModes(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	for query, want := range map[string]string{
		"mode=version":     `{"version":"4.5.0"}`,
		"mode=get_scripts": `["None"]`,
		"mode=status":      `"completed_dir":"/data/downloads"`,
		"mode=fullstatus":  `"completedir":"/data/downloads"`,
		"mode=pause":       `{"status":true}`,
		"mode=resume":      `{"status":true}`,
	} {
		got := c.get(t, query)
		if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), want) {
			t.Errorf("%s: %d %s", query, got.Code, got.Body)
		}
	}
	for query, code := range map[string]int{
		"mode=shutdown": http.StatusNotFound, "": http.StatusNotFound,
		"mode=queue&name=purge": http.StatusBadRequest, "mode=history&name=purge": http.StatusBadRequest,
		"mode=history&limit=x": http.StatusBadRequest, "mode=queue&name=delete": http.StatusBadRequest,
		"mode=addfile": http.StatusMethodNotAllowed, "mode=addurl&name=x": http.StatusMethodNotAllowed,
	} {
		if got := c.get(t, query); got.Code != code {
			t.Errorf("%s: %d %s", query, got.Code, got.Body)
		}
	}
}

func TestAuthentication(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	arr := "&ma_username=" + url.QueryEscape(apitest.SonarrHost) + "&ma_password=" + apitest.SonarrKey
	tests := []struct {
		name   string
		query  string
		header http.Header
		want   int
	}{
		{name: "api key", query: "&apikey=" + apitest.Token, want: http.StatusOK},
		{name: "key header", header: http.Header{"X-Api-Key": {apitest.Token}}, want: http.StatusOK},
		{name: "bearer", header: http.Header{"Authorization": {"Bearer " + apitest.Token}}, want: http.StatusOK},
		{name: "login", query: "&ma_username=admin&ma_password=hunter2", want: http.StatusOK},
		{name: "arr", query: arr + "&cat=tv", want: http.StatusOK},
		{name: "arr elsewhere", query: arr + "&cat=books", want: http.StatusUnauthorized},
		{name: "arr without host", query: "&ma_password=" + apitest.SonarrKey, want: http.StatusUnauthorized},
		{name: "wrong key", query: "&apikey=nope", want: http.StatusUnauthorized},
		{name: "nothing", want: http.StatusUnauthorized},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := apitest.Do(t, c.handler, apitest.Request{
				Target: "/api?mode=version" + test.query, Header: test.header,
			})
			if got.Code != test.want {
				t.Errorf("%d %s", got.Code, got.Body)
			}
		})
	}
}

func TestCredentialsInAnEncodedBody(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	got := apitest.Do(t, c.handler, apitest.Request{
		Target: "/api", Form: url.Values{"mode": {"get_cats"}, "apikey": {apitest.Token}},
	})
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"categories"`) {
		t.Errorf("%d %s", got.Code, got.Body)
	}
}

type counted struct {
	source io.Reader
	read   int
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.source.Read(p)
	c.read += n
	return n, err
}

func TestNothingLargeIsReadBeforeTheCredentialsAreChecked(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	validUpload := "--b\r\nContent-Disposition: form-data; name=\"apikey\"\r\n\r\n" + apitest.Token +
		"\r\n--b\r\nContent-Disposition: form-data; name=\"name\"; filename=\"a.nzb\"\r\n\r\n" +
		"<nzb/>" + "\r\n--b--\r\n"
	unauthUpload := "--b\r\nContent-Disposition: form-data; name=\"name\"; filename=\"a.nzb\"\r\n\r\n" +
		strings.Repeat("x", 2<<20) + "\r\n--b\r\nContent-Disposition: form-data; name=\"apikey\"\r\n\r\n" +
		apitest.Token + "\r\n--b--\r\n"
	wrongKeyUpload := "--b\r\nContent-Disposition: form-data; name=\"apikey\"\r\n\r\nnope" +
		"\r\n--b\r\nContent-Disposition: form-data; name=\"name\"; filename=\"a.nzb\"\r\n\r\n" +
		strings.Repeat("x", 2<<20) + "\r\n--b--\r\n"
	encoded := "mode=get_cats&padding=" + strings.Repeat("x", 2<<20)
	for name, test := range map[string]struct {
		target, contentType, body string
		status, atMost            int
	}{
		"leading key upload": {"/api?mode=addfile&cat=tv", "multipart/form-data; boundary=b", validUpload, 200, 1 << 10},
		"file before key":    {"/api?mode=addfile&cat=tv", "multipart/form-data; boundary=b", unauthUpload, 401, 8 << 10},
		"wrong key upload":   {"/api?mode=addfile&cat=tv", "multipart/form-data; boundary=b", wrongKeyUpload, 401, 8 << 10},
		"encoded":            {"/api", "application/x-www-form-urlencoded", encoded, 413, 128 << 10},
	} {
		body := &counted{source: strings.NewReader(test.body)}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, test.target, body)
		req.Header.Set("Content-Type", test.contentType)
		got := httptest.NewRecorder()
		c.handler.ServeHTTP(got, req)
		if got.Code != test.status || body.read > test.atMost {
			t.Errorf("%s: %d after reading %d bytes", name, got.Code, body.read)
		}
	}
}

func TestCredentialFallbackNeverRaisesConfiguredBodyLimit(t *testing.T) {
	t.Parallel()
	c := newClient(t, func(config *sabnzbd.Config) { config.Limits = api.Limits{Body: 128, File: 128} })
	body := "mode=get_cats&apikey=" + apitest.Token + "&padding=" + strings.Repeat("x", 256)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	got := httptest.NewRecorder()
	c.handler.ServeHTTP(got, req)
	if got.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", got.Code)
	}
}

func TestOversizedUploadsAreRefused(t *testing.T) {
	t.Parallel()
	c := newClient(t, func(config *sabnzbd.Config) { config.Limits = api.Limits{Body: 1 << 20, File: 64} })
	got := apitest.Do(t, c.handler, apitest.Request{
		Target: "/api?mode=addfile&cat=tv&apikey=" + apitest.Token, Files: []api.Upload{nzb("a.nzb")},
	})
	if got.Code != http.StatusRequestEntityTooLarge || len(c.queue(t, "")) != 0 {
		t.Errorf("%d %s", got.Code, got.Body)
	}
}

func TestAddFile(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	got := c.upload(t, url.Values{"cat": {"TV"}, "action": {"download"}}, nzb("Show {{secret}}.nzb"))
	if !got.Status || len(got.NzoIDs) != 1 || got.NzoIDs[0] != "grab-1" || got.Error != "" {
		t.Fatalf("%+v", got)
	}
	snapshot := c.rig.Snapshot(t, "grab-1")
	if snapshot.State.Admission.DownloadAction != profile.ActionDownload || snapshot.State.ReleaseName != "Show" {
		t.Errorf("state %+v", snapshot.State)
	}
	if payload := api.DecodePayload(snapshot); payload.ArchivePassword != "secret" || payload.Size != 2<<20 {
		t.Errorf("payload %+v", payload)
	}
	slots := c.queue(t, "cat=tv")
	want := slot{
		Status: "Queued", Filename: "Show", NzoID: "grab-1", Cat: "tv", MB: "2.00", Size: "2.00 M",
		Percentage: "0",
	}
	if len(slots) != 1 || slots[0] != want {
		t.Errorf("queue %+v", slots)
	}
	c.upload(t, url.Values{"cat": {"tv"}, "password": {" p&w "}}, nzb("Other {{ignored}}.nzb"))
	if payload := api.DecodePayload(c.rig.Snapshot(t, "grab-2")); payload.ArchivePassword != " p&w " {
		t.Errorf("password %q", payload.ArchivePassword)
	}
	for query, count := range map[string]int{
		"cat=books": 0, "category=*": 2, "nzo_ids=grab-2": 1, "nzo_ids=grab-2,grab-1": 2,
	} {
		if entries := c.queue(t, query); len(entries) != count {
			t.Errorf("%s: %d", query, len(entries))
		}
	}
}

func TestSameReleaseNameGetsSeparateDirectories(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	first, second := c.add(t, "books"), c.add(t, "tv")
	c.rig.CompleteNZB(t, first)
	c.rig.CompleteNZB(t, second)
	slots := c.history(t, "")
	slices.Reverse(slots)
	if len(slots) != 2 || slots[0].Storage == slots[1].Storage {
		t.Fatalf("history %+v", slots)
	}
	if slots[0].Status != "Completed" || slots[0].Storage != "/data/downloads/books/grab-1" ||
		slots[0].FailMessage != "" || slots[0].Bytes != 2<<20 {
		t.Errorf("slot %+v", slots[0])
	}
	if c.rig.Snapshot(t, first).State.Admission.DownloadAction != profile.ActionDownload ||
		c.rig.Snapshot(t, second).State.Admission.DownloadAction != profile.ActionSymlink {
		t.Error("the actions are not the profiles'")
	}
	if books := c.history(t, "cat=books"); len(books) != 1 || books[0].NzoID != first {
		t.Errorf("books history %+v", books)
	}
}

func TestAddRefusals(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	for _, category := range []string{"", "*", "../tv", "music"} {
		got := c.upload(t, url.Values{"cat": {category}}, nzb("a.nzb"))
		if got.Status || got.Error == "" || len(got.NzoIDs) != 0 {
			t.Errorf("%q: %+v", category, got)
		}
	}
	bad := api.Upload{Field: "name", Filename: "bad.nzb", Content: []byte("<nzb></nzb>")}
	got := c.upload(t, url.Values{"cat": {"tv"}}, bad, nzb("good.nzb"))
	if !got.Status || len(got.NzoIDs) != 1 || !strings.HasPrefix(got.Error, "Partial success: bad.nzb") {
		t.Errorf("%+v", got)
	}
	empty := apitest.Do(t, c.handler, apitest.Request{
		Target: "/api?mode=addfile&cat=tv&apikey=" + apitest.Token, Method: http.MethodPost,
	})
	if empty.Code != http.StatusBadRequest {
		t.Errorf("no files: %d", empty.Code)
	}
}

func TestAddURL(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/magnet":
			http.Redirect(w, r, apitest.Magnet, http.StatusFound)
		case "/get":
			w.Header().Set("Content-Disposition", `attachment; filename="From.URL.nzb"`)
			_, _ = io.WriteString(w, apitest.NZB)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	c := newClient(t, func(config *sabnzbd.Config) { config.Fetcher = fetcherTo(server) })
	send := func(links string) *httptest.ResponseRecorder {
		return apitest.Do(t, c.handler, apitest.Request{
			Target: "/api?mode=addurl&cat=tv&apikey=" + apitest.Token, Form: url.Values{"name": {links}},
		})
	}
	got := reply(t, send("http://indexer.test/get\nhttp://indexer.test/magnet\nhttp://indexer.test/gone"))
	if !got.Status || len(got.NzoIDs) != 1 || !strings.Contains(got.Error, "magnet") {
		t.Errorf("%+v", got)
	}
	if name := c.rig.Snapshot(t, "grab-1").State.ReleaseName; name != "From.URL" {
		t.Errorf("name %q", name)
	}
	if none := send(" \n "); none.Code != http.StatusBadRequest {
		t.Errorf("no url: %d", none.Code)
	}
}

func TestFailedGrabsStayInHistoryUntilDeleted(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	missing, broken := c.add(t, "tv"), c.add(t, "tv")
	c.rig.FailNZB(t, missing, outcome.ArticlesMissing(answertest.Missing(t)), "all servers said 430")
	c.rig.FailNZB(t, broken, outcome.ReleaseVerdict{}, "missing articles 430, provider down")
	for range 2 {
		slots := c.history(t, "")
		slices.Reverse(slots)
		if len(slots) != 2 || slots[0].Status != "Failed" || slots[1].Status != "Failed" {
			t.Fatalf("history %+v", slots)
		}
		if slots[0].FailMessage != "Download failed - Not on your server(s) - all servers said 430" {
			t.Errorf("missing: %q", slots[0].FailMessage)
		}
		if slots[1].FailMessage != "missing articles 430, provider down" {
			t.Errorf("unexplained: %q", slots[1].FailMessage)
		}
		if len(c.queue(t, "")) != 0 {
			t.Error("a failed grab is still queued")
		}
	}
	c.get(t, "mode=history&name=delete&value="+missing+"&del_files=1")
	if slots := c.history(t, ""); len(slots) != 1 || slots[0].NzoID != broken {
		t.Errorf("history %+v", slots)
	}
}

func TestDeleteFailedKeepsOtherGrabs(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	tv, books, queued := c.add(t, "tv"), c.add(t, "books"), c.add(t, "tv")
	c.rig.FailNZB(t, tv, outcome.ReleaseVerdict{}, "x")
	c.rig.FailNZB(t, books, outcome.ReleaseVerdict{}, "x")
	arr := "&ma_username=" + url.QueryEscape(apitest.SonarrHost) + "&ma_password=" + apitest.SonarrKey
	apitest.Do(t, c.handler, apitest.Request{Target: "/api?mode=history&name=delete&value=failed" + arr})
	if slots := c.history(t, ""); len(slots) != 1 || slots[0].NzoID != books {
		t.Errorf("after the arr: %+v", slots)
	}
	c.get(t, "mode=history&name=delete&value=failed&cat=tv")
	if slots := c.history(t, ""); len(slots) != 1 {
		t.Errorf("another category's failures: %+v", slots)
	}
	c.get(t, "mode=history&name=delete&value=failed")
	if len(c.history(t, "")) != 0 {
		t.Errorf("history %+v", c.history(t, ""))
	}
	if slots := c.queue(t, ""); len(slots) != 1 || slots[0].NzoID != queued {
		t.Errorf("queue %+v", slots)
	}
	got := c.get(t, "mode=queue&name=delete&value=unknown,"+queued)
	if got.Body.String() != `{"status":true}`+"\n" || len(c.queue(t, "")) != 0 {
		t.Errorf("queue delete: %s", got.Body)
	}
}

func TestDeleteOwesACleanupOnlyWhenAskedToDeleteFiles(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		flag string
		want []string
	}{
		"unsaid": {"", []string{}},
		"kept":   {"&del_files=0", []string{}},
		"wiped":  {"&del_files=1", []string{"grab-1"}},
	} {
		for _, mode := range []string{"queue", "history"} {
			c := newClient(t, nil)
			id := c.add(t, "tv")
			if mode == "history" {
				c.rig.FailNZB(t, id, outcome.ReleaseVerdict{}, "x")
			}
			c.get(t, "mode="+mode+"&name=delete&value="+id+test.flag)
			if phase := c.rig.Snapshot(t, id).State.Phase; phase != grab.PhaseDeleting {
				t.Errorf("%s from %s: phase %s", name, mode, phase)
			}
			if owed := c.rig.CleanupsOwed(t); !slices.Equal(owed, test.want) {
				t.Errorf("%s from %s: cleanups %q, want %q", name, mode, owed, test.want)
			}
		}
	}
}

func TestRetryAndQueueCommands(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	id := c.add(t, "tv")
	if got := c.get(t, "mode=retry&value="+id); !strings.Contains(got.Body.String(), `"status":false`) {
		t.Errorf("retry of a queued grab: %s", got.Body)
	}
	c.rig.FailNZB(t, id, outcome.ReleaseVerdict{}, "x")
	want := `{"status":true,"nzo_id":"` + id + `"}` + "\n"
	if got := c.get(t, "mode=retry&value="+id); got.Body.String() != want {
		t.Errorf("retry: %s", got.Body)
	}
	if phase := c.rig.Snapshot(t, id).State.Phase; phase != grab.PhaseQueued {
		t.Errorf("phase %s", phase)
	}
	for _, action := range []string{"pause", "resume"} {
		if got := c.get(t, "mode=queue&name="+action+"&value="+id); got.Body.String() != `{"status":true}`+"\n" {
			t.Errorf("%s: %s", action, got.Body)
		}
	}
}

func TestNewNeedsItsParts(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	for name, config := range map[string]sabnzbd.Config{
		"no reader":     {Commander: rig.Commander, DownloadRoot: apitest.Root},
		"no commander":  {Reader: rig.Store, DownloadRoot: apitest.Root},
		"relative root": {Reader: rig.Store, Commander: rig.Commander, DownloadRoot: "x"},
	} {
		if _, err := sabnzbd.New(config); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

type retryFirst struct{ api.Commander }

func (c retryFirst) Delete(ctx context.Context, grabID string, options api.DeleteOptions) error {
	if _, err := c.Retry(ctx, grabID); err != nil {
		return err
	}
	return c.Commander.Delete(ctx, grabID, options)
}

func TestDeleteFailedSparesAGrabRetriedMeanwhile(t *testing.T) {
	t.Parallel()
	c := newClient(t, func(config *sabnzbd.Config) { config.Commander = retryFirst{config.Commander} })
	id := c.add(t, "tv")
	c.rig.FailNZB(t, id, outcome.ReleaseVerdict{}, "x")
	c.get(t, "mode=history&name=delete&value=failed&del_files=1")
	if phase := c.rig.Snapshot(t, id).State.Phase; phase != grab.PhaseQueued {
		t.Errorf("phase %s", phase)
	}
}

func fetcherTo(server *httptest.Server) api.Fetcher {
	var dialer net.Dialer
	return api.NewFetcher("",
		api.WithResolver(func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
		}),
		api.WithDialer(func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, server.Listener.Addr().String())
		}),
	)
}

func TestAddURLRefusesLocalAddresses(t *testing.T) {
	t.Parallel()
	hits := new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(server.Close)
	c := newClient(t, nil)
	got := reply(t, apitest.Do(t, c.handler, apitest.Request{
		Target: "/api?mode=addurl&cat=tv&apikey=" + apitest.Token,
		Form:   url.Values{"name": {server.URL + "/a.nzb"}},
	}))
	if got.Status || !strings.Contains(got.Error, "not public") || hits.Load() != 0 {
		t.Errorf("%+v after %d hits", got, hits.Load())
	}
}

func (c client) page(t *testing.T, mode, query string) (string, int) {
	t.Helper()
	var out map[string]struct {
		Total int    `json:"noofslots"`
		Slots []slot `json:"slots"`
	}
	got := c.get(t, "mode="+mode+"&"+query)
	_ = json.Unmarshal(got.Body.Bytes(), &out)
	ids := make([]string, 0, len(out[mode].Slots))
	for _, entry := range out[mode].Slots {
		ids = append(ids, entry.NzoID)
	}
	return strings.Join(ids, " "), out[mode].Total
}

func TestQueueAndHistoryPage(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	for range 6 {
		c.add(t, "tv")
	}
	later := time.Unix(1_800_000_000, 0)
	for index, id := range []string{"grab-5", "grab-6", "grab-4"} {
		c.rig.Apply(t, id, grab.UsenetFailed{Reason: "x", At: later.Add(time.Duration(index) * time.Minute)})
	}
	for _, test := range []struct{ mode, query, ids string }{
		{"queue", "", "grab-1 grab-2 grab-3"},
		{"queue", "start=0&limit=0", "grab-1 grab-2 grab-3"},
		{"queue", "limit=2", "grab-1 grab-2"},
		{"queue", "start=1&limit=1", "grab-2"},
		{"queue", "start=-4", "grab-1 grab-2 grab-3"},
		{"queue", "start=9", ""},
		{"history", "", "grab-4 grab-6 grab-5"},
		{"history", "limit=1", "grab-4"},
		{"history", "start=1&limit=1", "grab-6"},
		{"history", "start=2", "grab-5"},
	} {
		if ids, total := c.page(t, test.mode, test.query); ids != test.ids || total != 3 {
			t.Errorf("%s %q: %q of %d, want %q of 3", test.mode, test.query, ids, total, test.ids)
		}
	}
	got := c.get(t, "mode=queue&start=1&limit=1")
	if !strings.Contains(got.Body.String(), `"index":1,`) {
		t.Errorf("the index is not the queue position: %s", got.Body)
	}
	for _, query := range []string{"mode=queue&limit=x", "mode=queue&start=x", "mode=history&start=x"} {
		if reply := c.get(t, query); reply.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", query, reply.Code)
		}
	}
}
