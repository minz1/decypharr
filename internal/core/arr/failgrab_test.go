package arr_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
	"github.com/sirrobot01/decypharr/internal/request"
)

const hash = "c0ffee0000000000000000000000000000000001"

func itoa(n int) string { return strconv.Itoa(n) }

func record(id int, event string) string {
	return `{"id":` + itoa(id) + `,"downloadId":"` + strings.ToUpper(hash) + `","eventType":"` + event + `"}`
}

func failRequest() arr.FailGrabRequest {
	return arr.FailGrabRequest{DownloadID: hash, Verdict: rejected(), Confirm: confirmed}
}

func confirmed(context.Context) arr.DeliveryResult { return arr.DeliveryResult{Kind: arr.Delivered} }

func versions() map[profile.ArrType]string {
	return map[profile.ArrType]string{
		profile.ArrSonarr: "v3", profile.ArrRadarr: "v3", profile.ArrLidarr: "v1", profile.ArrReadarr: "v1",
		"": "v3",
	}
}

func TestFailGrabFailsTheNewestGrab(t *testing.T) {
	t.Parallel()
	for kind, version := range versions() {
		t.Run(version+" "+string(kind), func(t *testing.T) {
			t.Parallel()
			base := "/api/" + version
			wire := serve(t, map[string]reply{
				"GET " + base + "/history": history(
					record(5, "grabbed"), record(7, "grabbed"), record(8, "downloadFolderImported"),
					`{"id":99,"downloadId":"OTHER","eventType":"grabbed"}`,
				),
				"POST " + base + "/history/failed/7": status(http.StatusOK),
			})
			verdicts := map[string]outcome.ReleaseVerdict{
				"rejected": rejected(), "missing": outcome.ArticlesMissing(answertest.Missing(t)),
			}
			for name, verdict := range verdicts {
				request := arr.FailGrabRequest{DownloadID: hash, Verdict: verdict, Confirm: confirmed}
				got := wire.client(t, kind).FailGrab(t.Context(), request)
				if got.Kind != arr.Delivered {
					t.Fatalf("%s: %+v", name, got)
				}
			}
			seen := wire.requests()
			query, err := url.ParseQuery(seen[0].query)
			if err != nil || query.Get("downloadId") != strings.ToUpper(hash) {
				t.Errorf("looked up %q, %v", seen[0].query, err)
			}
			for _, r := range seen {
				if r.key != apiKey {
					t.Errorf("%s sent the key %q", r.route, r.key)
				}
			}
		})
	}
}

func TestFailGrabKeepsAHostPath(t *testing.T) {
	t.Parallel()
	wire := serve(t, map[string]reply{
		"GET /sonarr/api/v3/history":           history(record(1, "grabbed")),
		"POST /sonarr/api/v3/history/failed/1": status(http.StatusOK),
	})
	client := newClient(t, profile.ArrSonarr, wire.server.URL+"/sonarr/", &http.Client{})
	expectKind(t, client.FailGrab(t.Context(), failRequest()), arr.Delivered)
}

func TestFailGrabAsksForTheIDAsGivenWhenTheHexFormIsUnknown(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("downloadId") == "abcd":
			_, _ = io.WriteString(w, `{"totalRecords":1,`+
				`"records":[{"id":3,"downloadId":"abcd","eventType":"grabbed"}]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"totalRecords":0,"records":[]}`)
		}
	}))
	t.Cleanup(server.Close)
	client := newClient(t, profile.ArrSonarr, server.URL, &http.Client{})
	expectKind(t, client.FailGrab(t.Context(),
		arr.FailGrabRequest{DownloadID: "abcd", Verdict: rejected(), Confirm: confirmed}),
		arr.Delivered)
}

func TestFailGrabReadsEveryHistoryPage(t *testing.T) {
	t.Parallel()
	var posted []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posted = append(posted, r.URL.Path)
			return
		}
		records := record(2, "grabbed")
		if r.URL.Query().Get("page") == "1" {
			records = record(9, "episodeFileDeleted")
		}
		_, _ = io.WriteString(w, `{"totalRecords":2,"records":[`+records+`]}`)
	}))
	t.Cleanup(server.Close)
	client := newClient(t, profile.ArrSonarr, server.URL, &http.Client{})
	expectKind(t, client.FailGrab(t.Context(), failRequest()), arr.Delivered)
	if want := []string{"/api/v3/history/failed/2"}; !slices.Equal(posted, want) {
		t.Errorf("posted %q, want %q", posted, want)
	}
}

func TestFailGrabDecidesFromTheHistory(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		records []string
		want    arr.DeliveryKind
		posts   int
	}{
		"already failed":      {[]string{record(5, "grabbed"), record(6, "downloadFailed")}, arr.AlreadyHandled, 0},
		"failed, grab pruned": {[]string{record(6, "downloadFailed")}, arr.AlreadyHandled, 0},
		"grabbed again":       {[]string{record(6, "downloadFailed"), record(9, "grabbed")}, arr.Delivered, 1},
		"not yet recorded":    {nil, arr.Retryable, 0},
		"no grab record":      {[]string{record(8, "downloadFolderImported")}, arr.Retryable, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire := serve(t, map[string]reply{
				"GET /api/v3/history":           history(test.records...),
				"POST /api/v3/history/failed/9": status(http.StatusOK),
			})
			expectKind(t, wire.client(t, profile.ArrSonarr).FailGrab(t.Context(), failRequest()), test.want)
			if posts := len(wire.requests()) - 1; test.want != arr.Retryable && posts != test.posts {
				t.Errorf("requests = %q", wire.routesSeen())
			}
			if test.posts == 0 && slices.ContainsFunc(wire.routesSeen(), func(route string) bool {
				return strings.HasPrefix(route, http.MethodPost)
			}) {
				t.Errorf("posted anyway: %q", wire.routesSeen())
			}
		})
	}
}

func TestFailGrabNeedsAVerdictAndAnID(t *testing.T) {
	t.Parallel()
	wire := serve(t, nil)
	client := wire.client(t, profile.ArrSonarr)
	expectKind(t, client.FailGrab(t.Context(), arr.FailGrabRequest{DownloadID: hash, Confirm: confirmed}),
		arr.Permanent)
	expectKind(t, client.FailGrab(t.Context(), arr.FailGrabRequest{DownloadID: hash, Verdict: rejected()}),
		arr.Permanent)
	expectKind(t, client.FailGrab(t.Context(),
		arr.FailGrabRequest{DownloadID: " ", Verdict: rejected(), Confirm: confirmed}),
		arr.Permanent)
	if got := wire.requests(); len(got) != 0 {
		t.Errorf("requests = %v", got)
	}
}

func TestFailGrabClassifiesStatuses(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]struct{ lookup, post arr.DeliveryKind }{
		http.StatusBadRequest:          {arr.Permanent, arr.Permanent},
		http.StatusUnprocessableEntity: {arr.Permanent, arr.Permanent},
		http.StatusUnauthorized:        {arr.AuthError, arr.AuthError},
		http.StatusForbidden:           {arr.AuthError, arr.AuthError},
		http.StatusNotFound:            {arr.Retryable, arr.AlreadyHandled},
		http.StatusRequestTimeout:      {arr.Retryable, arr.Retryable},
		http.StatusTooManyRequests:     {arr.Retryable, arr.Retryable},
		http.StatusInternalServerError: {arr.Retryable, arr.Retryable},
		http.StatusServiceUnavailable:  {arr.Retryable, arr.Retryable},
		http.StatusConflict:            {arr.Retryable, arr.Retryable},
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			lookup := serve(t, map[string]reply{"GET /api/v3/history": status(code)})
			expectKind(t, lookup.client(t, profile.ArrSonarr).FailGrab(t.Context(), failRequest()), want.lookup)
			post := serve(t, map[string]reply{
				"GET /api/v3/history":           history(record(4, "grabbed")),
				"POST /api/v3/history/failed/4": status(code),
			})
			expectKind(t, post.client(t, profile.ArrSonarr).FailGrab(t.Context(), failRequest()), want.post)
			if got := post.routesSeen(); len(got) != 2 {
				t.Errorf("requests = %q, want one lookup and one post", got)
			}
		})
	}
}

func TestFailGrabTreatsABrokenExchangeAsRetryable(t *testing.T) {
	t.Parallel()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	dropping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if connection, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = connection.Close()
		}
	}))
	t.Cleanup(dropping.Close)
	release := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(hanging.Close)
	t.Cleanup(func() { close(release) })
	expired, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	t.Cleanup(cancel)
	for name, test := range map[string]struct {
		host string
		ctx  context.Context
	}{
		"refused":      {closed.URL, t.Context()},
		"dropped":      {dropping.URL, t.Context()},
		"deadline":     {hanging.URL, expired},
		"not json":     {serve(t, map[string]reply{"GET /api/v3/history": ok("<html>")}).server.URL, t.Context()},
		"huge":         {serve(t, map[string]reply{"GET /api/v3/history": ok(huge())}).server.URL, t.Context()},
		"empty object": {serve(t, map[string]reply{"GET /api/v3/history": ok("{}")}).server.URL, t.Context()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := newClient(t, profile.ArrSonarr, test.host, &http.Client{})
			expectKind(t, client.FailGrab(test.ctx, failRequest()), arr.Retryable)
		})
	}
}

func huge() string {
	return `{"records":[],"padding":"` + strings.Repeat("x", 8<<20) + `"}`
}

type following struct{ *http.Client }

func (f following) DoNoRedirect(r *http.Request) (*http.Response, error) { return f.Do(r) }

func TestMutationsNeverFollowARedirect(t *testing.T) {
	t.Parallel()
	doers := map[string]func() arr.Doer{
		"the standard client": func() arr.Doer { return &http.Client{} },
		"the shared client":   func() arr.Doer { return request.New(zerolog.Nop(), nil) },
	}
	mutations := map[string]struct {
		route string
		send  func(context.Context, *arr.Client) arr.DeliveryResult
	}{
		"fail": {"POST /api/v3/history/failed/4", func(ctx context.Context, c *arr.Client) arr.DeliveryResult {
			return c.FailGrab(ctx, failRequest())
		}},
		"delete": {"DELETE /api/v3/episodefile/3", func(ctx context.Context, c *arr.Client) arr.DeliveryResult {
			return c.DeleteEpisodeFile(ctx, 3)
		}},
		"command": {"POST /api/v3/command", func(ctx context.Context, c *arr.Client) arr.DeliveryResult {
			return c.RefreshMonitoredDownloads(ctx)
		}},
	}
	for doer, build := range doers {
		for name, mutation := range mutations {
			for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusFound} {
				t.Run(doer+" "+name+" "+itoa(code), func(t *testing.T) {
					t.Parallel()
					wire := serve(t, map[string]reply{
						"GET /api/v3/history": history(record(4, "grabbed")),
						mutation.route:        {status: code, location: "/elsewhere"},
					})
					client := newClient(t, profile.ArrSonarr, wire.server.URL, build())
					expectKind(t, mutation.send(t.Context(), client), arr.Retryable)
					for _, route := range wire.routesSeen() {
						if strings.Contains(route, "/elsewhere") {
							t.Errorf("followed the redirect: %q", wire.routesSeen())
						}
					}
				})
			}
		}
	}
}

func TestARedirectABrokenDoerFollowedIsNotTrusted(t *testing.T) {
	t.Parallel()
	wire := serve(t, map[string]reply{
		"GET /api/v3/history": {status: http.StatusFound, location: "/elsewhere"},
		"GET /elsewhere":      history(record(4, "grabbed")),
	})
	client := newClient(t, profile.ArrSonarr, wire.server.URL, following{&http.Client{}})
	expectKind(t, client.FailGrab(t.Context(), failRequest()), arr.Retryable)
}

func TestNewClientRefusesWhatItCannotUse(t *testing.T) {
	t.Parallel()
	valid := arr.Config{Name: "sonarr", Host: "http://sonarr:8989", APIKey: apiKey, HTTP: &http.Client{}}
	if _, err := arr.NewClient(valid); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*arr.Config){
		"no name":     func(c *arr.Config) { c.Name = "" },
		"no key":      func(c *arr.Config) { c.APIKey = "" },
		"no client":   func(c *arr.Config) { c.HTTP = nil },
		"nil client":  func(c *arr.Config) { c.HTTP = (*http.Client)(nil) },
		"no host":     func(c *arr.Config) { c.Host = "" },
		"ftp":         func(c *arr.Config) { c.Host = "ftp://sonarr" },
		"credentials": func(c *arr.Config) { c.Host = "http://user:pass@sonarr" },
		"query":       func(c *arr.Config) { c.Host = "http://sonarr?apikey=1" },
		"fragment":    func(c *arr.Config) { c.Host = "http://sonarr#x" },
	} {
		config := valid
		edit(&config)
		if _, err := arr.NewClient(config); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
