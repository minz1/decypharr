package api_test

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/apitest"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

func noVerdict() outcome.ReleaseVerdict { return outcome.ReleaseVerdict{} }

func TestCategoriesAreSortedAndUniqueWhateverTheCase(t *testing.T) {
	t.Parallel()
	in := []string{"tv", "*", "Movies", "TV", "", "books", "movies"}
	if got := api.Categories(in); !slices.Equal(got, []string{"books", "Movies", "tv"}) {
		t.Errorf("categories %q", got)
	}
	if !slices.Equal(in, []string{"tv", "*", "Movies", "TV", "", "books", "movies"}) {
		t.Errorf("the input was changed to %q", in)
	}
}

func TestProgressStaysAFractionInEveryPhase(t *testing.T) {
	t.Parallel()
	for _, phase := range grab.Phases() {
		for _, reported := range []float64{-1, 0, 0.5, 1, 7} {
			if got := api.Progress(phase, reported); got < 0 || got > 1 {
				t.Errorf("%s at %v: progress %v", phase, reported, got)
			}
		}
	}
	if api.Progress(grab.PhaseActing, 0.4) != 0.4 || api.Progress(grab.PhaseActing, 0) != 1 {
		t.Error("acting progress")
	}
	if api.Progress(grab.PhaseProvider, 0.4) != 0.4 || api.Progress(grab.PhaseQueued, 0.4) != 0 {
		t.Error("provider and queued progress")
	}
	if api.Progress(grab.PhaseComplete, 0) != 1 || api.Progress(grab.PhaseAwaitingLinks, 0) != 1 {
		t.Error("finished progress")
	}
}

func TestStaticVerifierNeverMatchesAnUnsetSecret(t *testing.T) {
	t.Parallel()
	var unset api.StaticVerifier
	if !unset.Required() || unset.VerifyToken("") || unset.VerifyLogin("", "") {
		t.Error("an unset verifier lets an empty credential in")
	}
	set := apitest.Verifier()
	if !set.VerifyLogin(apitest.Username, apitest.Password) || !set.VerifyToken(apitest.Token) {
		t.Error("the right credentials are refused")
	}
	if set.VerifyLogin(apitest.Username, "x") || set.VerifyLogin("x", apitest.Password) || set.VerifyToken("x") {
		t.Error("wrong credentials are accepted")
	}
}

func TestGateScopesArrCredentialsToTheirCategories(t *testing.T) {
	t.Parallel()
	gate := apitest.Gate(t, apitest.Verifier())
	global := gate.Check("", apitest.Username, apitest.Password)
	if !global.Allowed || !global.Global || global.Scope != nil {
		t.Errorf("global login: %+v", global)
	}
	if byToken := gate.Check("tv", "", apitest.Token); !byToken.Global {
		t.Errorf("global token: %+v", byToken)
	}
	sonarr := gate.Check("TV", apitest.SonarrHost, apitest.SonarrKey)
	if !sonarr.Allowed || sonarr.Global || !slices.Equal(sonarr.Scope, []string{"tv"}) {
		t.Errorf("sonarr: %+v", sonarr)
	}
	for name, grant := range map[string]api.Grant{
		"another category": gate.Check("Movies", apitest.SonarrHost, apitest.SonarrKey),
		"another host":     gate.Check("tv", apitest.RadarrHost, apitest.SonarrKey),
		"wrong key":        gate.Check("", apitest.SonarrHost, "nope"),
		"nothing":          gate.Check("", "", ""),
		"zero gate":        (api.Gate{}).Check("", apitest.Username, apitest.Password),
	} {
		if grant.Allowed {
			t.Errorf("%s was allowed: %+v", name, grant)
		}
	}
	if !(api.Gate{}).Required() || (api.Gate{}).Token(apitest.Token) {
		t.Error("the zero gate is open")
	}
	open := apitest.Gate(t, api.StaticVerifier{Disabled: true})
	if open.Required() || !open.Check("", "", "").Allowed {
		t.Error("disabled auth still refuses")
	}
}

func TestSessionsRefuseForeignAndAlteredTokens(t *testing.T) {
	t.Parallel()
	sessions, err := api.NewSessions([]byte("secret"), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := sessions.Seal("user", "pa|ss")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(token, "user") {
		t.Error("the token shows its contents")
	}
	if user, pass, ok := sessions.Open(token); !ok || user != "user" || pass != "pa|ss" {
		t.Errorf("open: %q %q %v", user, pass, ok)
	}
	other, err := api.NewSessions(nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	altered := "A" + token[1:]
	if altered == token {
		altered = "B" + token[1:]
	}
	for name, attempt := range map[string]func() (string, string, bool){
		"another key": func() (string, string, bool) { return other.Open(token) },
		"altered":     func() (string, string, bool) { return sessions.Open(altered) },
		"not base64":  func() (string, string, bool) { return sessions.Open("!!") },
		"zero value":  func() (string, string, bool) { return (api.Sessions{}).Open(token) },
	} {
		if _, _, ok := attempt(); ok {
			t.Errorf("%s was opened", name)
		}
	}
}

func multipartRequest(t *testing.T, file []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("cat", "tv"); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("name", "a.nzb")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(file); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api?mode=addfile", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestReadFormBoundsTheUpload(t *testing.T) {
	t.Parallel()
	file := bytes.Repeat([]byte("x"), 100)
	form, failure := api.ReadForm(httptest.NewRecorder(), multipartRequest(t, file),
		api.Limits{Body: 4096, File: 100})
	if failure != nil {
		t.Fatalf("read: %v", failure)
	}
	uploads := form.Files("name")
	if len(uploads) != 1 || uploads[0].Filename != "a.nzb" || !bytes.Equal(uploads[0].Content, file) {
		t.Errorf("uploads %+v", uploads)
	}
	if form.Value("cat") != "tv" || form.Value("mode") != "addfile" || len(form.Files("other")) != 0 {
		t.Errorf("values %v", form.Values)
	}
	for name, limits := range map[string]api.Limits{
		"file": {Body: 4096, File: 99},
		"body": {Body: 150, File: 100},
	} {
		_, failure = api.ReadForm(httptest.NewRecorder(), multipartRequest(t, file), limits)
		if failure == nil || failure.Status != http.StatusRequestEntityTooLarge {
			t.Errorf("over the %s limit: %+v", name, failure)
		}
	}
}

func TestReadFormBoundsAnEncodedBody(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/",
		strings.NewReader("urls="+strings.Repeat("x", 100)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	_, failure := api.ReadForm(httptest.NewRecorder(), req, api.Limits{Body: 50, File: 50})
	if failure == nil || failure.Status != http.StatusRequestEntityTooLarge {
		t.Errorf("failure %+v", failure)
	}
}

func TestFetcher(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/magnet":
			http.Redirect(w, r, apitest.Magnet, http.StatusFound)
		case "/moved":
			http.Redirect(w, r, "/files/a.torrent", http.StatusFound)
		case "/files/a.torrent":
			_, _ = io.WriteString(w, r.UserAgent())
		case "/named":
			w.Header().Set("Content-Disposition", `attachment; filename="../Release.nzb"`)
			_, _ = io.WriteString(w, "nzb")
		case "/empty":
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	fetcher := wireTo(server).fetcher
	ctx := context.Background()
	if got, err := fetcher.Get(ctx, "http://indexer.test"+"/magnet", 100); err != nil || got.Magnet != apitest.Magnet {
		t.Errorf("magnet redirect: %+v, %v", got, err)
	}
	got, err := fetcher.Get(ctx, "http://indexer.test"+"/moved", 7)
	if err != nil || string(got.Content) != "agent/1" || got.Name != "moved" && got.Name != "a.torrent" {
		t.Errorf("redirect: %+v, %v", got, err)
	}
	if got, err = fetcher.Get(ctx, "http://indexer.test"+"/named", 100); err != nil || got.Name != "Release.nzb" {
		t.Errorf("named: %q, %v", got.Name, err)
	}
	for name, target := range map[string]string{
		"too big": server.URL + "/moved?apikey=s3cret", "empty": server.URL + "/empty",
		"missing": server.URL + "/nope?apikey=s3cret", "file scheme": "file:///etc/passwd", "no host": "http:///x",
	} {
		if _, err = fetcher.Get(ctx, target, 3); err == nil {
			t.Errorf("%s was fetched", name)
		} else if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s leaks the query: %v", name, err)
		}
	}
}

func TestSessionsExpire(t *testing.T) {
	t.Parallel()
	start := time.Unix(1_700_000_000, 0)
	elapsed := new(atomic.Int64)
	sessions, err := api.NewSessions(nil, time.Hour, func() time.Time {
		return start.Add(time.Duration(elapsed.Load()))
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := sessions.Seal("user", "pass")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		at    time.Duration
		valid bool
	}{{0, true}, {time.Hour - time.Second, true}, {time.Hour, false}} {
		elapsed.Store(int64(step.at))
		if _, _, ok := sessions.Open(token); ok != step.valid {
			t.Errorf("after %v: valid %v", step.at, ok)
		}
	}
	defaults, err := api.NewSessions(nil, 0, nil)
	if err != nil || defaults.TTL() != 24*time.Hour {
		t.Errorf("default lifetime %v, %v", defaults.TTL(), err)
	}
}
