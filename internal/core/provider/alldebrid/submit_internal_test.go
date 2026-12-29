package alldebrid

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
)

const (
	filesRoute   = "POST /v4/magnet/files"
	restartRoute = "POST /v4/magnet/restart"
	uploadRoute  = "POST /v4/magnet/upload/file"
)

func client(t *testing.T, routes providertest.Routes) (*providertest.Wire, *Client) {
	t.Helper()
	wire := providertest.Serve(t, routes)
	out, err := New(wire.Config())
	if err != nil {
		t.Fatal(err)
	}
	return wire, out
}

func held() outcome.PlacementContext {
	return outcome.PlacementContext{Provider: defaultName, AccountID: providertest.AccountID, ProviderTorrentID: "42"}
}

func TestStatusCodes(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]outcome.ObservationKind{
		1: outcome.ObsDownloading, 2: outcome.ObsDownloading, 3: outcome.ObsDownloading,
		5: outcome.ObsProviderRejected, 6: outcome.ObsProviderRejected, 14: outcome.ObsProviderRejected,
		-1: outcome.ObsDownloading,
	} {
		t.Run(providertest.Number(code), func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{infoRoute: {magnet(code, 5, "[]")}})
			providertest.Kind(t, c.Poll(t.Context(), held()).Observation, want)
		})
	}
}

func TestAReadyMagnetWithoutFilesIsAskedForThem(t *testing.T) {
	t.Parallel()
	const tree = `[{"n":"Show","e":[{"n":"Season 1","e":[{"n":"a.mkv","s":10,"l":"https://ad.example/f/1"}]}]}]`
	for name, tc := range map[string]struct {
		reply providertest.Reply
		want  outcome.ObservationKind
		path  string
	}{
		"listed":         {success(`{"magnets":[{"id":"42","files":` + tree + `}]}`), outcome.ObsReady, "a.mkv"},
		"refused":        {failure("AUTH_BAD_APIKEY"), outcome.ObsAccountError, ""},
		"another magnet": {success(`{"magnets":[{"id":"7","files":` + tree + `}]}`), outcome.ObsTransientError, ""},
		"per magnet error": {
			success(`{"magnets":[{"id":"42","error":{"code":"AUTH_BLOCKED","message":"x"}}]}`),
			outcome.ObsAccountError, "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{
				infoRoute: {magnet(codeReady, 10, "[]")}, filesRoute: {tc.reply},
			})
			got := c.Poll(t.Context(), held())
			providertest.Kind(t, got.Observation, tc.want)
			if sent := wire.Requests(filesRoute); len(sent) != 1 || sent[0].Body != "id%5B%5D=42" {
				t.Fatalf("file requests = %+v", sent)
			}
			if tc.path == "" {
				return
			}
			if len(got.DownloadLinks) != 1 || got.DownloadLinks[0].Name != tc.path ||
				got.DownloadLinks[0].Path != "Show/Season 1/a.mkv" {
				t.Fatalf("files = %+v", got.DownloadLinks)
			}
		})
	}
}

func TestSubmitUploadsTorrentBytes(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		files string
		want  outcome.ObservationKind
	}{
		"accepted": {`[{"id":42,"ready":false}]`, outcome.ObsDownloading},
		"refused":  {`[{"error":{"code":"MAGNET_INVALID_FILE","message":"x"}}]`, outcome.ObsProviderRejected},
		"nothing":  {`[]`, outcome.ObsTransientError},
		"unnamed":  {`[{"ready":true}]`, outcome.ObsTransientError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{uploadRoute: {success(`{"files":` + tc.files + `}`)}})
			request := providertest.Request()
			request.TorrentBytes = []byte("d4:infoe")
			providertest.Kind(t, c.Submit(t.Context(), request).Observation, tc.want)
			sent := wire.Requests(uploadRoute)
			if len(sent) != 1 || !strings.Contains(sent[0].Body, "d4:infoe") ||
				!strings.Contains(sent[0].Body, `name="files[]"`) {
				t.Fatalf("uploads = %+v", sent)
			}
		})
	}
}

func TestSubmitSendsTheMagnet(t *testing.T) {
	t.Parallel()
	wire, c := client(t, added(`{"id":42,"ready":true}`))
	request := providertest.Request()
	request.DownloadUncached = false
	got := c.Submit(t.Context(), request)
	providertest.Kind(t, got.Observation, outcome.ObsFinalizingNoLinks)
	if !got.Accepted() {
		t.Fatalf("result = %+v", got)
	}
	want := url.Values{"magnets[]": {request.MagnetLink()}}.Encode()
	if sent := wire.Requests(addRoute); len(sent) != 1 || sent[0].Body != want {
		t.Fatalf("uploads = %+v", sent)
	}
}

func TestAnUncachedMagnetIsLeftForDeletion(t *testing.T) {
	t.Parallel()
	_, c := client(t, added(`{"id":42,"ready":false}`))
	request := providertest.Request()
	request.DownloadUncached = false
	got := c.Submit(t.Context(), request)
	providertest.Kind(t, got.Observation, outcome.ObsProviderRejected)
	if got.Accepted() || got.Leftover.ProviderTorrentID != "42" {
		t.Fatalf("result = %+v", got)
	}
}

func TestErrorCodes(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]outcome.ObservationKind{
		"MAGNET_TOO_MANY_ACTIVE": outcome.ObsThrottled, "MAGNET_TOO_MANY": outcome.ObsThrottled,
		"MAGNET_INVALID_URI": outcome.ObsProviderRejected, "MAGNET_INVALID_FILE": outcome.ObsProviderRejected,
		"MAGNET_TOO_LARGE": outcome.ObsProviderRejected, "MAGNET_MAGNET_TOO_BIG": outcome.ObsProviderRejected,
		"AUTH_MISSING_APIKEY": outcome.ObsAccountError, "AUTH_BAD_APIKEY": outcome.ObsAccountError,
		"AUTH_BLOCKED": outcome.ObsAccountError, "AUTH_USER_BANNED": outcome.ObsAccountError,
		"MUST_BE_PREMIUM": outcome.ObsAccountError, "MAGNET_MUST_BE_PREMIUM": outcome.ObsAccountError,
		"MAGNET_INVALID_ID": outcome.ObsTransientError, "SOMETHING_NEW": outcome.ObsTransientError,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{addRoute: {failure(code)}})
			providertest.Kind(t, c.Submit(t.Context(), providertest.Request()).Observation, want)
		})
	}
}

func TestOnlyAProvenListingIsSettled(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		reply   providertest.Reply
		settled bool
	}{
		"listed":        {magnets("7"), true},
		"empty":         {success(`{"magnets":[]}`), true},
		"no list":       {success(`{}`), false},
		"a magnet id 0": {magnets("0"), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{listRoute: {tc.reply}})
			if got := c.List(t.Context()); got.Settled != tc.settled {
				t.Fatalf("listing = %+v", got)
			}
		})
	}
}

func TestResolveLink(t *testing.T) {
	t.Parallel()
	const unlock = "GET /v4/link/unlock"
	wire, c := client(t, providertest.Routes{unlock: {success(`{"link":"https://ad.example/d"}`)}})
	link, got := c.ResolveLink(t.Context(), held(), "https://ad.example/f/1")
	providertest.Kind(t, got, outcome.ObsReady)
	sent := wire.Requests(unlock)
	want := url.Values{"link": {"https://ad.example/f/1"}}.Encode()
	if link != "https://ad.example/d" || len(sent) != 1 || sent[0].Query != want {
		t.Fatalf("link = %q after %+v", link, sent)
	}
}

func restarted() providertest.Reply { return success(`{"message":"restarted"}`) }

func poll(t *testing.T, c *Client, want outcome.ObservationKind) {
	t.Helper()
	providertest.Kind(t, c.Poll(t.Context(), held()).Observation, want)
}

func TestAQuietMagnetIsRestartedThreeTimesThenRejected(t *testing.T) {
	t.Parallel()
	for _, code := range []int{codeNoPeer, codeNoPeerFinal} {
		t.Run(providertest.Number(code), func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{
				infoRoute: {magnet(code, 5, "[]")}, restartRoute: {restarted()},
			})
			for range maxRestarts {
				poll(t, c, outcome.ObsDownloading)
			}
			poll(t, c, outcome.ObsProviderRejected)
			poll(t, c, outcome.ObsProviderRejected)
			sent := wire.Requests(restartRoute)
			if len(sent) != maxRestarts || sent[0].Body != "id=42" {
				t.Fatalf("restarts = %+v", sent)
			}
		})
	}
}

func TestAFailedRestartIsReportedAndCostsNothing(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		reply providertest.Reply
		want  outcome.ObservationKind
	}{
		"unauthorized":       {providertest.Status(401, ""), outcome.ObsAccountError},
		"forbidden":          {providertest.Status(403, ""), outcome.ObsAccountError},
		"bad key":            {failure("AUTH_BAD_APIKEY"), outcome.ObsAccountError},
		"rate limited":       {providertest.Status(429, ""), outcome.ObsTransientError},
		"server error":       {providertest.Status(503, ""), outcome.ObsTransientError},
		"reset":              {providertest.Reset(), outcome.ObsTransientError},
		"slot cap":           {failure("MAGNET_TOO_MANY_ACTIVE"), outcome.ObsTransientError},
		"still processing":   {failure("MAGNET_PROCESSING"), outcome.ObsTransientError},
		"permanent refusal":  {failure("MAGNET_INVALID_URI"), outcome.ObsProviderRejected},
		"the magnet is gone": {failure("MAGNET_INVALID_ID"), outcome.ObsNotYetVisible},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{
				infoRoute:    {magnet(codeNoPeer, 5, "[]")},
				restartRoute: {tc.reply, tc.reply, tc.reply, tc.reply, restarted()},
			})
			for range maxRestarts + 1 {
				poll(t, c, tc.want)
			}
			for range maxRestarts {
				poll(t, c, outcome.ObsDownloading)
			}
			poll(t, c, outcome.ObsProviderRejected)
			if sent := wire.Requests(restartRoute); len(sent) != 2*maxRestarts+1 {
				t.Fatalf("restarts = %d", len(sent))
			}
		})
	}
}

func TestTheRestartBudgetResetsWhenTheMagnetMovesOnOrIsDeleted(t *testing.T) {
	t.Parallel()
	quiet, moving := magnet(codeNoPeer, 5, "[]"), magnet(1, 5, "[]")
	t.Run("moved on", func(t *testing.T) {
		t.Parallel()
		wire, c := client(t, providertest.Routes{
			infoRoute: {quiet, quiet, quiet, moving, quiet}, restartRoute: {restarted()},
		})
		for range 2*maxRestarts + 1 {
			poll(t, c, outcome.ObsDownloading)
		}
		poll(t, c, outcome.ObsProviderRejected)
		if sent := wire.Requests(restartRoute); len(sent) != 2*maxRestarts {
			t.Fatalf("restarts = %d", len(sent))
		}
	})
	t.Run("deleted", func(t *testing.T) {
		t.Parallel()
		wire, c := client(t, providertest.Routes{
			infoRoute: {quiet}, restartRoute: {restarted()},
			"GET /v4/magnet/delete": {success(`{"message":"deleted"}`)},
		})
		for range maxRestarts {
			poll(t, c, outcome.ObsDownloading)
		}
		providertest.Kind(t, c.DeleteTorrent(t.Context(), held()), outcome.ObsConfirmedAbsent)
		poll(t, c, outcome.ObsDownloading)
		if sent := wire.Requests(restartRoute); len(sent) != maxRestarts+1 {
			t.Fatalf("restarts = %d", len(sent))
		}
	})
}

func TestAnIncompleteTreeIsStillFinalizing(t *testing.T) {
	t.Parallel()
	const linkedFile = `{"n":"a.mkv","s":10,"l":"https://ad.example/f/1"}`
	for name, tree := range map[string]string{
		"an empty directory beside a file": `[` + linkedFile + `,{"n":"Extras","e":[]}]`,
		"a nested empty directory":         `[{"n":"Show","e":[` + linkedFile + `,{"n":"S02","e":[{"n":"x","e":[]}]}]}]`,
		"an unlinked file":                 `[` + linkedFile + `,{"n":"b.mkv","s":10}]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{infoRoute: {magnet(codeReady, 10, tree)}})
			got := c.Poll(t.Context(), held())
			providertest.Kind(t, got.Observation, outcome.ObsFinalizingNoLinks)
		})
		t.Run(name+" from the files endpoint", func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{
				infoRoute:  {magnet(codeReady, 10, "[]")},
				filesRoute: {success(`{"magnets":[{"id":"42","files":` + tree + `}]}`)},
			})
			poll(t, c, outcome.ObsFinalizingNoLinks)
		})
	}
}

func TestInFlightThirdRestartDoesNotRejectConcurrentPoll(t *testing.T) {
	t.Parallel()
	quiet := magnet(codeNoPeer, 5, "[]")
	wire := providertest.Serve(t, providertest.Routes{
		infoRoute:    {quiet},
		restartRoute: {restarted(), restarted(), providertest.Status(http.StatusTooManyRequests, "")},
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	var restartCalls int
	var mu sync.Mutex
	config := wire.Config()
	baseHTTP := config.HTTP
	config.HTTP = doFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v4/magnet/restart" {
			mu.Lock()
			restartCalls++
			n := restartCalls
			mu.Unlock()
			if n == maxRestarts {
				close(entered)
				<-release
			}
		}
		return baseHTTP.Do(r)
	})
	c, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	poll(t, c, outcome.ObsDownloading)
	poll(t, c, outcome.ObsDownloading)

	firstDone := make(chan provider.PollResult, 1)
	go func() { firstDone <- c.Poll(t.Context(), held()) }()
	<-entered

	second := c.Poll(t.Context(), held())
	providertest.Kind(t, second.Observation, outcome.ObsDownloading)
	close(release)
	first := <-firstDone
	providertest.Kind(t, first.Observation, outcome.ObsTransientError)
}

func TestFresh404PreservesRestartBudget(t *testing.T) {
	t.Parallel()
	quiet := magnet(codeNoPeer, 5, "[]")
	wire, c := client(t, providertest.Routes{
		infoRoute: {
			quiet, quiet, quiet,
			providertest.Status(http.StatusNotFound, ""),
			quiet,
		},
		restartRoute: {restarted()},
	})
	fresh := held()
	fresh.AddedAt = providertest.Epoch().Add(-time.Second)
	for range maxRestarts {
		providertest.Kind(t, c.Poll(t.Context(), fresh).Observation, outcome.ObsDownloading)
	}
	providertest.Kind(t, c.Poll(t.Context(), fresh).Observation, outcome.ObsNotYetVisible)
	providertest.Kind(t, c.Poll(t.Context(), fresh).Observation, outcome.ObsProviderRejected)
	if sent := wire.Requests(restartRoute); len(sent) != maxRestarts {
		t.Fatalf("restarts = %d, want %d", len(sent), maxRestarts)
	}
}

type doFunc func(*http.Request) (*http.Response, error)

func (f doFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestTheListingSaysWhenAMagnetWasAdded(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{listRoute: {
		providertest.OK(
			`{"status":"success","data":{"magnets":[{"id":1,"hash":"aa","uploadDate":1700000000},{"id":2,"hash":"bb"}]}}`,
		),
	}})
	got := c.List(t.Context()).Torrents
	if len(got) != 2 || !got[0].AddedAt.Equal(time.Unix(1_700_000_000, 0)) || !got[1].AddedAt.IsZero() {
		t.Errorf("listed %+v", got)
	}
}
