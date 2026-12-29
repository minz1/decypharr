package alldebrid

import (
	"net/url"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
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

func TestAQuietMagnetIsRestarted(t *testing.T) {
	t.Parallel()
	for name, restart := range map[int]providertest.Reply{
		codeNoPeer:      success(`{"message":"restarted"}`),
		codeNoPeerFinal: failure("MAGNET_INVALID_ID"),
	} {
		t.Run(providertest.Number(name), func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{infoRoute: {magnet(name, 5, "[]")}, restartRoute: {restart}})
			providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsDownloading)
			sent := wire.Requests(restartRoute)
			if len(sent) != 1 || sent[0].Body != "id=42" {
				t.Fatalf("restarts = %+v", sent)
			}
		})
	}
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
