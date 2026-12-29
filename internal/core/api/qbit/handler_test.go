package qbit_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/apitest"
	"github.com/sirrobot01/decypharr/internal/core/api/qbit"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

type client struct {
	rig     apitest.Rig
	handler http.Handler
	header  http.Header
}

type listed struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	State       string  `json:"state"`
	Progress    float64 `json:"progress"`
	Size        int64   `json:"size"`
	Category    string  `json:"category"`
	SavePath    string  `json:"save_path"`
	ContentPath string  `json:"content_path"`
	MagnetURI   string  `json:"magnet_uri"`
}

func basic(username, password string) http.Header {
	return http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))}}
}

func newClient(t *testing.T, config func(*qbit.Config)) client {
	t.Helper()
	rig := apitest.NewRig(t)
	sessions, err := api.NewSessions([]byte("secret"), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	options := qbit.Config{
		Reader: rig.Store, Commander: rig.Commander, Profiles: rig.Profiles, Sessions: sessions,
		Gate: apitest.Gate(t, apitest.Verifier()), DownloadRoot: apitest.Root, MaxActiveDownloads: 7,
	}
	if config != nil {
		config(&options)
	}
	handler, err := qbit.New(options)
	if err != nil {
		t.Fatal(err)
	}
	return client{rig: rig, handler: handler, header: basic(apitest.Username, apitest.Password)}
}

func (c client) do(t *testing.T, request apitest.Request) *httptest.ResponseRecorder {
	t.Helper()
	if request.Header == nil {
		request.Header = c.header
	}
	request.Target = "/api/v2/" + request.Target
	return apitest.Do(t, c.handler, request)
}

func (c client) post(t *testing.T, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return c.do(t, apitest.Request{Method: http.MethodPost, Target: target, Form: form})
}

func (c client) add(t *testing.T, category, link string) {
	t.Helper()
	got := c.post(t, "torrents/add", url.Values{"urls": {link}, "category": {category}})
	if got.Code != http.StatusOK {
		t.Fatalf("add: %d %s", got.Code, got.Body)
	}
}

func (c client) info(t *testing.T, query string) []listed {
	t.Helper()
	got := c.do(t, apitest.Request{Target: "torrents/info" + query})
	if got.Code != http.StatusOK {
		t.Fatalf("info: %d %s", got.Code, got.Body)
	}
	var out []listed
	if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil {
		t.Fatalf("info: %v in %s", err, got.Body)
	}
	return out
}

func magnet(hash string) string { return "magnet:?xt=urn:btih:" + hash + "&dn=Show." + hash[:4] }

const otherHash = "89abcdef0123456789abcdef0123456789abcdef"

func TestAuthentication(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	stale := http.Header{"Cookie": {"SID=nonsense"}}
	tests := []struct {
		name   string
		header http.Header
		want   int
	}{
		{name: "global basic", header: basic(apitest.Username, apitest.Password), want: http.StatusOK},
		{name: "bearer token", header: http.Header{"Authorization": {"Bearer " + apitest.Token}}, want: http.StatusOK},
		{name: "arr credentials", header: basic(apitest.SonarrHost, apitest.SonarrKey), want: http.StatusOK},
		{name: "wrong password", header: basic(apitest.Username, "nope"), want: http.StatusUnauthorized},
		{name: "nothing", header: http.Header{}, want: http.StatusUnauthorized},
		{name: "rejected cookie", header: stale, want: http.StatusForbidden},
		{name: "not basic", header: http.Header{"Authorization": {"Digest abc"}}, want: http.StatusUnauthorized},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			for _, target := range []string{"torrents/info", "app/preferences"} {
				got := c.do(t, apitest.Request{Target: target, Header: test.header})
				if got.Code != test.want {
					t.Errorf("%s: %d %s", target, got.Code, got.Body)
				}
			}
		})
	}
}

func TestLoginIssuesACookieThatIsVerifiedAgain(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	refused := c.do(t, apitest.Request{
		Method: http.MethodPost, Target: "auth/login", Header: http.Header{},
		Form: url.Values{"username": {apitest.Username}, "password": {"nope"}},
	})
	if refused.Code != http.StatusUnauthorized || len(refused.Result().Cookies()) != 0 {
		t.Errorf("wrong password: %d %v", refused.Code, refused.Result().Cookies())
	}
	got := c.do(t, apitest.Request{
		Method: http.MethodPost, Target: "auth/login", Header: http.Header{},
		Form: url.Values{"username": {apitest.Username}, "password": {apitest.Password}},
	})
	if got.Code != http.StatusOK || got.Body.String() != "Ok." {
		t.Fatalf("login: %d %q", got.Code, got.Body)
	}
	cookies := got.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "SID" || !cookies[0].HttpOnly || cookies[0].Secure {
		t.Fatalf("cookies %+v", cookies)
	}
	if strings.Contains(cookies[0].Value, apitest.Password) {
		t.Error("the cookie shows the password")
	}
	header := http.Header{"Cookie": {"SID=" + cookies[0].Value}}
	if reply := c.do(t, apitest.Request{Target: "torrents/info", Header: header}); reply.Code != http.StatusOK {
		t.Errorf("cookie: %d", reply.Code)
	}
}

func TestLoginCookieIsSecureBehindAPrivateTLSProxy(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	got := c.do(t, apitest.Request{
		Method: http.MethodPost, Target: "auth/login",
		Header: http.Header{"X-Forwarded-Proto": {"http, HTTPS"}},
		Form:   url.Values{"username": {apitest.Username}, "password": {apitest.Password}},
	})
	cookies := got.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Secure {
		t.Errorf("a public peer set the scheme: %+v", cookies)
	}
}

func TestStaticRoutes(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	for target, want := range map[string]string{
		"app/version": "v4.3.2", "app/webapiVersion": "2.7", "app/buildInfo": `"libtorrent":"1.2.11.0"`,
		"app/preferences": `"max_active_downloads":7`, "app/shutdown": "",
		"torrents/tags": "[]", "torrents/categories": `"tv":{"name":"tv","savePath":"/data/downloads/tv"}`,
	} {
		got := c.do(t, apitest.Request{Target: target})
		if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), want) {
			t.Errorf("%s: %d %s", target, got.Code, got.Body)
		}
	}
	preferences := c.do(t, apitest.Request{Target: "app/preferences"}).Body.String()
	if !strings.Contains(preferences, `"save_path":"/data/downloads"`) {
		t.Errorf("preferences %s", preferences)
	}
	if got := c.do(t, apitest.Request{Target: "sync/maindata"}); got.Code != http.StatusNotFound {
		t.Errorf("unknown route: %d", got.Code)
	}
}

func TestAddedMagnetIsProjectedWithItsOwnDirectory(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	c.add(t, "tv", apitest.Magnet)
	got := c.info(t, "?category=tv")
	want := listed{
		Hash: apitest.Hash, Name: "Show.S01E01", State: "queuedDL", Category: "tv",
		SavePath: "/data/downloads/tv", ContentPath: "/data/downloads/tv/grab-1", MagnetURI: apitest.Magnet,
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("info %+v", got)
	}
	if c.rig.Woken.Load() != 1 {
		t.Errorf("woken %d times", c.rig.Woken.Load())
	}
	for query, count := range map[string]int{
		"?category=books": 0, "?hashes=" + strings.ToUpper(apitest.Hash): 1, "?hashes=" + otherHash: 0,
		"?filter=completed": 0, "?filter=downloading": 1,
	} {
		if entries := c.info(t, query); len(entries) != count {
			t.Errorf("%s: %d entries", query, len(entries))
		}
	}
	properties := c.do(t, apitest.Request{Target: "torrents/properties?hash=" + apitest.Hash})
	if !strings.Contains(properties.Body.String(), `"save_path":"/data/downloads/tv"`) {
		t.Errorf("properties %s", properties.Body)
	}
	if files := c.do(t, apitest.Request{Target: "torrents/files?hash=" + apitest.Hash}); files.Body.String() != "[]\n" {
		t.Errorf("files %q", files.Body)
	}
	for _, target := range []string{"torrents/properties?hash=nope", "torrents/files?hash="} {
		if reply := c.do(t, apitest.Request{Target: target}); reply.Code != http.StatusNotFound {
			t.Errorf("%s: %d", target, reply.Code)
		}
	}
}

func torrentFile(t *testing.T) ([]byte, string) {
	t.Helper()
	info, err := bencode.Marshal(metainfo.Info{
		Name: "Movie.2024", PieceLength: 1 << 14, Pieces: make([]byte, 20), Length: 1234,
	})
	if err != nil {
		t.Fatal(err)
	}
	meta := metainfo.MetaInfo{InfoBytes: info, Announce: "udp://tracker.example:80"}
	var out bytes.Buffer
	if err = meta.Write(&out); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), meta.HashInfoBytes().HexString()
}

func TestAddTorrentFile(t *testing.T) {
	t.Parallel()
	content, hash := torrentFile(t)
	for name, strip := range map[string]string{"keeps trackers": "false", "strips trackers": "true"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newClient(t, nil)
			got := c.do(t, apitest.Request{
				Target: "torrents/add",
				Form:   url.Values{"category": {"books"}, "firstLastPiecePrio": {strip}, "debrid": {"torbox"}},
				Files:  []api.Upload{{Field: "torrents", Filename: "Movie.Release.torrent", Content: content}},
			})
			if got.Code != http.StatusOK {
				t.Fatalf("add: %d %s", got.Code, got.Body)
			}
			entries := c.info(t, "")
			if len(entries) != 1 || entries[0].Hash != hash || entries[0].Name != "Movie.Release" {
				t.Fatalf("info %+v", entries)
			}
			if entries[0].Size != 1234 {
				t.Errorf("size %d", entries[0].Size)
			}
			has := strings.Contains(entries[0].MagnetURI, "tracker.example")
			if has == (strip == "true") {
				t.Errorf("magnet %s", entries[0].MagnetURI)
			}
			payload := api.DecodePayload(c.rig.Snapshot(t, "grab-1"))
			if payload.Provider != "torbox" || !strings.HasSuffix(payload.SourceFile, "grab-1.torrent") {
				t.Errorf("payload %+v", payload)
			}
		})
	}
}

func TestSequentialDownloadOverridesTheProfileAction(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	got := c.post(t, "torrents/add", url.Values{
		"urls": {apitest.Magnet}, "category": {"tv"}, "sequentialDownload": {"true"},
	})
	if got.Code != http.StatusOK {
		t.Fatalf("add: %d %s", got.Code, got.Body)
	}
	admission := c.rig.Snapshot(t, "grab-1").State.Admission
	if admission.DownloadAction != profile.ActionDownload || admission.OwningArr != "sonarr" {
		t.Errorf("admission %+v", admission)
	}
}

func TestAddRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		form url.Values
		want int
		body string
	}{
		{name: "no source", form: url.Values{"category": {"tv"}}, want: 400, body: "No valid URLs"},
		{
			name: "traversal", form: url.Values{"urls": {apitest.Magnet}, "category": {"../../etc"}},
			want: 400, body: `"code":"invalid_category"`,
		},
		{name: "no category", form: url.Values{"urls": {apitest.Magnet}}, want: 400, body: `"permanent":true`},
		{
			name: "bad magnet", form: url.Values{"urls": {"magnet:?dn=x"}, "category": {"tv"}},
			want: 400, body: `"code":"invalid_torrent"`,
		},
		{
			name: "local path", form: url.Values{"urls": {"/etc/passwd"}, "category": {"tv"}},
			want: 400, body: `"code":"invalid_torrent"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := newClient(t, nil)
			got := c.post(t, "torrents/add", test.form)
			if got.Code != test.want || !strings.Contains(got.Body.String(), test.body) {
				t.Errorf("%d %s", got.Code, got.Body)
			}
			if entries := c.info(t, ""); len(entries) != 0 {
				t.Errorf("admitted %+v", entries)
			}
		})
	}
}

func TestAddInAnotherCategoryConflicts(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	c.add(t, "tv", apitest.Magnet)
	c.add(t, "tv", apitest.Magnet)
	got := c.post(t, "torrents/add", url.Values{"urls": {apitest.Magnet}, "category": {"books"}})
	if got.Code != http.StatusConflict || len(c.info(t, "")) != 1 {
		t.Errorf("%d %s", got.Code, got.Body)
	}
}

func TestOversizedUploadsAreRefused(t *testing.T) {
	t.Parallel()
	c := newClient(t, func(config *qbit.Config) { config.Limits = api.Limits{Body: 1 << 20, File: 64} })
	got := c.do(t, apitest.Request{
		Target: "torrents/add", Form: url.Values{"category": {"tv"}},
		Files: []api.Upload{{Field: "torrents", Filename: "a.torrent", Content: make([]byte, 65)}},
	})
	if got.Code != http.StatusRequestEntityTooLarge || len(c.info(t, "")) != 0 {
		t.Errorf("%d %s", got.Code, got.Body)
	}
}

func TestArrOwnedFailedGrabStaysListedUntilDeleted(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	c.add(t, "tv", apitest.Magnet)
	c.rig.RejectTorrent(t, "grab-1", "infringing file")
	for range 2 {
		got := c.info(t, "?category=tv")
		if len(got) != 1 || got[0].State != "error" {
			t.Fatalf("info %+v", got)
		}
	}
	got := c.post(t, "torrents/delete", url.Values{"hashes": {apitest.Hash}, "deleteFiles": {"true"}})
	if got.Code != http.StatusOK || len(c.info(t, "")) != 0 {
		t.Errorf("delete: %d, then %+v", got.Code, c.info(t, ""))
	}
}

func TestBulkDeleteStaysInTheArrsCategory(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	c.add(t, "tv", magnet(apitest.Hash))
	c.add(t, "books", magnet(otherHash))
	sonarr := basic(apitest.SonarrHost, apitest.SonarrKey)
	got := c.do(t, apitest.Request{Target: "torrents/delete", Header: sonarr, Form: url.Values{"hashes": {"all"}}})
	left := c.info(t, "")
	if got.Code != http.StatusOK || len(left) != 1 || left[0].Category != "books" {
		t.Errorf("%d, left %+v", got.Code, left)
	}
	other := c.do(t, apitest.Request{Target: "torrents/info?category=books", Header: sonarr})
	if other.Code != http.StatusUnauthorized {
		t.Errorf("an arr read another category: %d", other.Code)
	}
}

func TestDeleteNamesSeveralHashes(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	c.add(t, "tv", magnet(apitest.Hash))
	c.add(t, "books", magnet(otherHash))
	if got := c.post(t, "torrents/delete", url.Values{}); got.Code != http.StatusBadRequest {
		t.Errorf("no hashes: %d", got.Code)
	}
	if got := c.post(t, "torrents/delete", url.Values{"hashes": {"unknown"}}); got.Code != http.StatusOK {
		t.Errorf("unknown hash: %d", got.Code)
	}
	c.post(t, "torrents/delete", url.Values{"hashes": {apitest.Hash + " | " + otherHash}})
	if left := c.info(t, ""); len(left) != 0 {
		t.Errorf("left %+v", left)
	}
}

func TestDeleteOwesACleanupOnlyWhenAskedToDeleteFiles(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		form url.Values
		want []string
	}{
		"unsaid": {url.Values{}, []string{}},
		"kept":   {url.Values{"deleteFiles": {"false"}}, []string{}},
		"wiped":  {url.Values{"deleteFiles": {"true"}}, []string{"grab-1"}},
	} {
		c := newClient(t, nil)
		c.add(t, "tv", apitest.Magnet)
		test.form.Set("hashes", apitest.Hash)
		got := c.post(t, "torrents/delete", test.form)
		if got.Code != http.StatusOK || len(c.info(t, "")) != 0 {
			t.Errorf("%s: %d, then %+v", name, got.Code, c.info(t, ""))
		}
		if owed := c.rig.CleanupsOwed(t); !slices.Equal(owed, test.want) {
			t.Errorf("%s: cleanups %q, want %q", name, owed, test.want)
		}
	}
}

func TestCategoriesAreFixedByProfiles(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	c.add(t, "tv", apitest.Magnet)
	for name, test := range map[string]struct {
		target string
		form   url.Values
		want   int
	}{
		"known":     {"torrents/createCategory", url.Values{"category": {"TV"}}, http.StatusOK},
		"unknown":   {"torrents/createCategory", url.Values{"category": {"new"}}, http.StatusConflict},
		"unnamed":   {"torrents/createCategory", url.Values{}, http.StatusBadRequest},
		"unchanged": {"torrents/setCategory", url.Values{"hashes": {apitest.Hash}, "category": {"tv"}}, http.StatusOK},
		"moved": {
			"torrents/setCategory", url.Values{"hashes": {apitest.Hash}, "category": {"books"}}, http.StatusConflict,
		},
		"no hashes": {"torrents/setCategory", url.Values{"category": {"tv"}}, http.StatusBadRequest},
		"tags":      {"torrents/addTags", url.Values{"tags": {"a"}}, http.StatusOK},
		"pause":     {"torrents/pause", url.Values{"hashes": {apitest.Hash}}, http.StatusOK},
		"stop":      {"torrents/stop", url.Values{"hashes": {"all"}}, http.StatusOK},
		"resume":    {"torrents/resume", url.Values{"hashes": {apitest.Hash}}, http.StatusOK},
		"start":     {"torrents/start", url.Values{"hashes": {apitest.Hash}}, http.StatusOK},
		"recheck":   {"torrents/recheck", url.Values{"hashes": {apitest.Hash}}, http.StatusOK},
	} {
		if got := c.post(t, test.target, test.form); got.Code != test.want {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
	if phase := c.rig.Snapshot(t, "grab-1").State.Phase; phase != grab.PhaseQueued {
		t.Errorf("phase %s", phase)
	}
}

func TestCompletedPathsDifferSoImportsCanRun(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	c.add(t, "tv", apitest.Magnet)
	got := c.info(t, "")[0]
	if got.ContentPath == got.SavePath || filepath.Dir(got.ContentPath) != got.SavePath {
		t.Errorf("save %q content %q", got.SavePath, got.ContentPath)
	}
}

func TestNewNeedsItsParts(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	sessions, err := api.NewSessions(nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, config := range map[string]qbit.Config{
		"no reader":     {Commander: rig.Commander, Sessions: sessions, DownloadRoot: apitest.Root},
		"no commander":  {Reader: rig.Store, Sessions: sessions, DownloadRoot: apitest.Root},
		"no sessions":   {Reader: rig.Store, Commander: rig.Commander, DownloadRoot: apitest.Root},
		"relative root": {Reader: rig.Store, Commander: rig.Commander, Sessions: sessions, DownloadRoot: "x"},
	} {
		if _, err = qbit.New(config); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestTrackersAreStrippedFromMagnets(t *testing.T) {
	t.Parallel()
	c := newClient(t, func(config *qbit.Config) { config.RemoveTrackers = true })
	c.add(t, "tv", apitest.Magnet)
	got := c.info(t, "")
	if len(got) != 1 || strings.Contains(got[0].MagnetURI, "tracker.example") || got[0].Hash != apitest.Hash {
		t.Errorf("info %+v", got)
	}
}

func TestAReAddOfAnUnseenFailureIsRefused(t *testing.T) {
	t.Parallel()
	c := newClient(t, nil)
	c.add(t, "tv", apitest.Magnet)
	c.rig.RejectTorrent(t, "grab-1", "infringing file")
	got := c.post(t, "torrents/add", url.Values{"urls": {apitest.Magnet}, "category": {"tv"}})
	if got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), `"code":"failed_torrent_pending"`) {
		t.Errorf("%d %s", got.Code, got.Body)
	}
	if entries := c.info(t, ""); len(entries) != 1 || entries[0].State != "error" {
		t.Errorf("info %+v", entries)
	}
}

func TestAddByURLRefusesLocalAddresses(t *testing.T) {
	t.Parallel()
	hits := new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(server.Close)
	c := newClient(t, nil)
	got := c.post(t, "torrents/add", url.Values{"urls": {server.URL + "/a.torrent"}, "category": {"tv"}})
	if got.Code != http.StatusBadGateway || !strings.Contains(got.Body.String(), "not public") || hits.Load() != 0 {
		t.Errorf("%d %s after %d hits", got.Code, got.Body, hits.Load())
	}
}

func TestAnExpiredSessionCookieIsRefused(t *testing.T) {
	t.Parallel()
	start := time.Unix(1_700_000_000, 0)
	elapsed := new(atomic.Int64)
	sessions, err := api.NewSessions(nil, time.Hour, func() time.Time {
		return start.Add(time.Duration(elapsed.Load()))
	})
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(t, func(config *qbit.Config) { config.Sessions = sessions })
	login := c.do(t, apitest.Request{
		Method: http.MethodPost, Target: "auth/login", Header: http.Header{},
		Form: url.Values{"username": {apitest.Username}, "password": {apitest.Password}},
	})
	cookies := login.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge != 3600 || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookies %+v", cookies)
	}
	header := http.Header{"Cookie": {"SID=" + cookies[0].Value}}
	for _, step := range []struct {
		at   time.Duration
		want int
	}{{time.Hour - time.Second, http.StatusOK}, {time.Hour + time.Second, http.StatusForbidden}} {
		elapsed.Store(int64(step.at))
		got := c.do(t, apitest.Request{Target: "torrents/info", Header: header})
		if got.Code != step.want {
			t.Errorf("after %v: %d", step.at, got.Code)
		}
	}
}
