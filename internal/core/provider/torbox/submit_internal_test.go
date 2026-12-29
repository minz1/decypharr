package torbox

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
)

const (
	queuedDelete = "POST /api/queued/controlqueued"
	linkRoute    = "GET /api/torrents/requestdl"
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

func cachedOnly() provider.SubmitRequest {
	request := providertest.Request()
	request.DownloadUncached = false
	return request
}

func TestAQueuedAddIsThrottledAndLeftForDeletion(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		added, queue string
		leftover     string
		want         outcome.ObservationKind
	}{
		"the add names the queue entry": {
			`{"hash":"0123","queued_id":5}`, "[]", "queued:5", outcome.ObsThrottled,
		},
		"the queue is searched by hash": {
			`{"hash":"0123456789ABCDEF0123456789ABCDEF01234567"}`,
			`[{"id":9,"hash":"0123456789abcdef0123456789abcdef01234567"}]`, "queued:9", outcome.ObsThrottled,
		},
		"the queue does not list it": {
			`{"hash":"0123456789abcdef0123456789abcdef01234567"}`, "[]", "", outcome.ObsTransientError,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{addRoute: {data(tc.added)}, queueRoute: {data(tc.queue)}})
			got := c.Submit(t.Context(), providertest.Request())
			providertest.Kind(t, got.Observation, tc.want)
			if got.Accepted() || got.Leftover.ProviderTorrentID != tc.leftover {
				t.Fatalf("result = %+v", got)
			}
		})
	}
}

func TestDeleteUsesTheControlThatMatchesTheID(t *testing.T) {
	t.Parallel()
	for id, tc := range map[string]struct{ route, body string }{
		"42":       {"POST /api/torrents/controltorrent", `{"all":false,"operation":"delete","torrent_id":42}`},
		"queued:5": {queuedDelete, `{"operation":"delete","queued_id":5,"type":"torrent"}`},
	} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{tc.route: {data("null")}})
			providertest.Kind(t, c.DeleteTorrent(t.Context(), id), outcome.ObsConfirmedAbsent)
			if sent := wire.Requests(tc.route); len(sent) != 1 || sent[0].Body != tc.body {
				t.Fatalf("delete requests = %+v", sent)
			}
		})
	}
}

func TestTheCacheCheckDecidesWhatIsAdded(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		check providertest.Reply
		want  outcome.ObservationKind
		adds  int
	}{
		"cached":         {data(`{"0123456789ABCDEF0123456789ABCDEF01234567":{"size":1}}`), outcome.ObsQueued, 1},
		"listed empty":   {data(`{"0123456789abcdef0123456789abcdef01234567":{"size":0}}`), rejected, 0},
		"check failed":   {providertest.Status(http.StatusBadGateway, ""), outcome.ObsQueued, 1},
		"check refused":  {providertest.Status(http.StatusForbidden, ""), outcome.ObsAccountError, 0},
		"another is hit": {data(`{"ffff":{"size":1}}`), rejected, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{
				cachedRoute: {tc.check}, addRoute: {data(`{"torrent_id":42}`)},
			})
			providertest.Kind(t, c.Submit(t.Context(), cachedOnly()).Observation, tc.want)
			sent := wire.Requests(addRoute)
			if len(sent) != tc.adds {
				t.Fatalf("adds = %d, want %d", len(sent), tc.adds)
			}
			if tc.adds > 0 && !strings.Contains(sent[0].Body, "add_only_if_cached=true") {
				t.Fatalf("add body = %q", sent[0].Body)
			}
		})
	}
}

const rejected = outcome.ObsProviderRejected

func TestSubmitUploadsTorrentBytes(t *testing.T) {
	t.Parallel()
	wire, c := client(t, providertest.Routes{addRoute: {data(`{"torrent_id":42}`)}})
	request := providertest.Request()
	request.TorrentBytes = []byte("d4:infoe")
	providertest.Kind(t, c.Submit(t.Context(), request).Observation, outcome.ObsQueued)
	sent := wire.Requests(addRoute)
	if len(sent) != 1 || !strings.Contains(sent[0].Body, "d4:infoe") ||
		!strings.Contains(sent[0].Body, `filename="Release.torrent"`) ||
		strings.Contains(sent[0].Body, addOnlyIfCached) {
		t.Fatalf("uploads = %+v", sent)
	}
}

func TestEnvelopeCodes(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]outcome.ObservationKind{
		"ACTIVE_LIMIT": outcome.ObsThrottled, "MONTHLY_LIMIT": outcome.ObsThrottled,
		"DOWNLOAD_TOO_LARGE": rejected, "BOZO_TORRENT": rejected,
		"BAD_TOKEN": outcome.ObsAccountError, "AUTH_ERROR": outcome.ObsAccountError,
		"NO_AUTH": outcome.ObsAccountError, "PLAN_RESTRICTED_FEATURE": outcome.ObsAccountError,
		"ITEM_NOT_FOUND": outcome.ObsTransientError, "SOMETHING_NEW": outcome.ObsTransientError,
	} {
		for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
			t.Run(code+"/"+http.StatusText(status), func(t *testing.T) {
				t.Parallel()
				body := `{"success":false,"error":"` + code + `","detail":"x","data":{"torrent_id":42}}`
				_, c := client(t, providertest.Routes{addRoute: {providertest.Status(status, body)}})
				got := c.Submit(t.Context(), providertest.Request())
				providertest.Kind(t, got.Observation, want)
				if got.Accepted() {
					t.Fatalf("result = %+v", got)
				}
			})
		}
	}
}

func TestAMissingItemCodeGoesThroughTheAbsenceCheck(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{
		infoRoute: {providertest.OK(`{"success":false,"error":"ITEM_NOT_FOUND","detail":"x","data":null}`)},
		listRoute: {providertest.Status(http.StatusNoContent, "")},
	})
	providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsNotYetVisible)
}

func TestDownloadStates(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		finished bool
		want     outcome.ObservationKind
	}{
		"queued":             {false, outcome.ObsQueued},
		"queuedDL":           {false, outcome.ObsQueued},
		"completed":          {false, outcome.ObsFinalizingNoLinks},
		"cached":             {false, outcome.ObsFinalizingNoLinks},
		"uploading":          {false, outcome.ObsFinalizingNoLinks},
		"downloaded":         {false, outcome.ObsFinalizingNoLinks},
		"stalled (no seeds)": {false, outcome.ObsDownloading},
		"metaDL":             {false, outcome.ObsDownloading},
		"never heard of it":  {false, outcome.ObsDownloading},
		"failed":             {false, rejected},
		"failed but done":    {true, outcome.ObsReady},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{infoRoute: {info(name, "0.5", tc.finished, oneFile)}})
			providertest.Kind(t, c.Poll(t.Context(), held()).Observation, tc.want)
		})
	}
}

func TestResolveLink(t *testing.T) {
	t.Parallel()
	wire, c := client(t, providertest.Routes{linkRoute: {data(`"https://torbox.example/d"`)}})
	link, got := c.ResolveLink(t.Context(), held(), "torbox://42/3")
	providertest.Kind(t, got, outcome.ObsReady)
	sent := wire.Requests(linkRoute)
	if link != "https://torbox.example/d" || len(sent) != 1 {
		t.Fatalf("link = %q after %+v", link, sent)
	}
	query, err := url.ParseQuery(sent[0].Query)
	if err != nil || query.Get("torrent_id") != "42" || query.Get("file_id") != "3" ||
		query.Get("token") != providertest.APIKey {
		t.Fatalf("query = %q, %v", sent[0].Query, err)
	}
	if link, got = c.ResolveLink(t.Context(), held(), "torbox://43/3"); link != "" {
		t.Fatalf("another torrent's link resolved to %q, %v", link, got)
	}
	if len(wire.Requests(linkRoute)) != 1 {
		t.Fatal("another torrent's link reached the wire")
	}
}

const awkwardKey = "se+cret/key"

type failing struct{}

func (failing) Do(request *http.Request) (*http.Response, error) {
	cause := errors.New("proxy refused " + awkwardKey)
	return nil, &url.Error{Op: "Get", URL: request.URL.String(), Err: cause}
}

func TestATransportErrorNeverCarriesTheKey(t *testing.T) {
	t.Parallel()
	config := providertest.Serve(t, nil).Config()
	config.HTTP, config.APIKey = failing{}, awkwardKey
	c, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	_, got := c.ResolveLink(t.Context(), held(), "torbox://42/3")
	providertest.Kind(t, got, outcome.ObsTransientError)
	if strings.Contains(got.Reason(), awkwardKey) || strings.Contains(got.Reason(), url.QueryEscape(awkwardKey)) {
		t.Fatalf("reason leaks the key: %s", got.Reason())
	}
}

func TestOnlyAProvenListingIsSettled(t *testing.T) {
	t.Parallel()
	const secondPage = "GET /api/torrents/mylist?bypass_cache=true&offset=1"
	for name, tc := range map[string]struct {
		second  providertest.Reply
		settled bool
		listed  int
	}{
		"an empty last page":    {data("[]"), true, 1},
		"a repeated page":       {rows("7"), false, 1},
		"a page with no data":   {data("null"), false, 1},
		"a failing second page": {providertest.Status(http.StatusBadGateway, ""), false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{listRoute: {rows("7")}, secondPage: {tc.second}})
			got := c.List(t.Context())
			if got.Settled != tc.settled || len(got.Torrents) != tc.listed {
				t.Fatalf("listing = %+v", got)
			}
		})
	}
}

func TestAReplyAboutAnotherTorrentProvesNothing(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{
		infoRoute: {data(`{"id":43,"download_state":"failed","files":[]}`)},
	})
	providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsTransientError)
}
