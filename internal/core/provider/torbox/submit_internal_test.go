package torbox

import (
	"errors"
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

func held(id string) outcome.PlacementContext {
	return outcome.PlacementContext{Provider: defaultName, AccountID: providertest.AccountID, ProviderTorrentID: id}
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
			providertest.Kind(t, c.DeleteTorrent(t.Context(), held(id)), outcome.ObsConfirmedAbsent)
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
	providertest.Kind(t, c.Poll(t.Context(), held("42")).Observation, outcome.ObsNotYetVisible)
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
			providertest.Kind(t, c.Poll(t.Context(), held("42")).Observation, tc.want)
		})
	}
}

func TestResolveLink(t *testing.T) {
	t.Parallel()
	wire, c := client(t, providertest.Routes{linkRoute: {data(`"https://torbox.example/d"`)}})
	link, got := c.ResolveLink(t.Context(), held("42"), "torbox://42/3")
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
	if link, got = c.ResolveLink(t.Context(), held("42"), "torbox://43/3"); link != "" {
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
	_, got := c.ResolveLink(t.Context(), held("42"), "torbox://42/3")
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
	providertest.Kind(t, c.Poll(t.Context(), held("42")).Observation, outcome.ObsTransientError)
}

const hash = "0123456789abcdef0123456789abcdef01234567"

func waiting() providertest.Reply { return data(`[{"id":55,"hash":"` + hash + `"}]`) }

func TestAFailedQueueLookupIsNotAnAbsentQueuedAdd(t *testing.T) {
	t.Parallel()
	limited := providertest.Status(http.StatusTooManyRequests, "")
	wire, c := client(t, providertest.Routes{
		addRoute:     {data(`{"hash":"` + hash + `"}`), data(`{"torrent_id":17}`)},
		queueRoute:   {limited, waiting(), data("[]")},
		queuedDelete: {data("null")},
	})

	first := c.Submit(t.Context(), providertest.Request())
	providertest.Kind(t, first.Observation, outcome.ObsTransientError)
	if first.Accepted() || first.Leftover.ProviderTorrentID != "queued-hash:"+hash {
		t.Fatalf("result = %+v", first)
	}
	retry := c.Submit(t.Context(), providertest.Request())
	providertest.Kind(t, retry.Observation, outcome.ObsThrottled)
	if retry.Leftover.ProviderTorrentID != "queued:55" || len(wire.Requests(addRoute)) != 1 {
		t.Fatalf("result = %+v after %d adds", retry, len(wire.Requests(addRoute)))
	}
	providertest.Kind(t, c.DeleteTorrent(t.Context(), retry.Leftover), outcome.ObsConfirmedAbsent)
	added := c.Submit(t.Context(), providertest.Request())
	if added.Placement.ProviderTorrentID != "17" || len(wire.Requests(addRoute)) != 2 {
		t.Fatalf("result = %+v", added)
	}
	lookups := len(wire.Requests(queueRoute))
	c.Submit(t.Context(), providertest.Request())
	if len(wire.Requests(queueRoute)) != lookups || len(wire.Requests(addRoute)) != 3 {
		t.Fatal("a cleared queue entry still holds the release back")
	}
}

func TestNoSecondAddWhileTheQueueMayStillHoldTheFirst(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lookup providertest.Reply
		want   outcome.ObservationKind
		left   string
	}{
		"still queued":     {waiting(), outcome.ObsThrottled, "queued:55"},
		"lookup failing":   {providertest.Status(502, ""), outcome.ObsTransientError, "queued:55"},
		"lookup forbidden": {providertest.Status(403, ""), outcome.ObsAccountError, "queued:55"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{
				addRoute: {data(`{"queued_id":55,"hash":"` + hash + `"}`)}, queueRoute: {tc.lookup},
			})
			providertest.Kind(t, c.Submit(t.Context(), providertest.Request()).Observation, outcome.ObsThrottled)
			got := c.Submit(t.Context(), providertest.Request())
			providertest.Kind(t, got.Observation, tc.want)
			if got.Leftover.ProviderTorrentID != tc.left || len(wire.Requests(addRoute)) != 1 {
				t.Fatalf("result = %+v after %d adds", got, len(wire.Requests(addRoute)))
			}
		})
	}
}

func TestAnErrorEnvelopeKeepsTheIDsItNames(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		want   outcome.ObservationKind
		left   string
	}{
		"a torrent id":  {200, `"ACTIVE_LIMIT","data":{"torrent_id":42}`, outcome.ObsThrottled, "42"},
		"a queued id":   {400, `"ACTIVE_LIMIT","data":{"queued_id":5}`, outcome.ObsThrottled, "queued:5"},
		"in an array":   {400, `"BOZO_TORRENT","data":[{"torrent_id":42}]`, rejected, "42"},
		"array bare id": {400, `"ACTIVE_LIMIT","data":[{"id":42}]`, outcome.ObsThrottled, "42"},
		"a bare id":     {400, `"BOZO_TORRENT","data":{"id":42}`, rejected, "42"},
		"protected":     {503, `"BOZO_TORRENT","data":{"torrent_id":42}`, outcome.ObsTransientError, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body := `{"success":false,"detail":"x","error":` + tc.body + `}`
			_, c := client(t, providertest.Routes{addRoute: {providertest.Status(tc.status, body)}})
			got := c.Submit(t.Context(), providertest.Request())
			providertest.Kind(t, got.Observation, tc.want)
			if got.Accepted() || got.Leftover.ProviderTorrentID != tc.left {
				t.Fatalf("result = %+v", got)
			}
		})
	}
}

func TestDeletingAQueuedAdd(t *testing.T) {
	t.Parallel()
	const activeDelete = "POST /api/torrents/controltorrent"
	missing := providertest.Status(http.StatusNotFound, "")
	activeRow := data(`[{"id":77,"hash":"` + hash + `","name":"Release","size":10}]`)
	for name, tc := range map[string]struct {
		id        string
		queue     providertest.Reply
		active    providertest.Reply
		control   providertest.Reply
		age       time.Duration
		want      outcome.ObservationKind
		withdrawn int
		deleted   int
	}{
		"by hash":          {"queued-hash:" + hash, waiting(), data("[]"), data("null"), time.Hour, absent, 1, 0},
		"by hash, gone":    {"queued-hash:" + hash, data("[]"), data("[]"), data("null"), time.Hour, absent, 0, 0},
		"by hash, no data": {"queued-hash:" + hash, data("null"), data("[]"), data("null"), time.Hour, absent, 0, 0},
		"by hash, moved to active": {
			"queued-hash:" + hash, data("[]"), activeRow, data("null"), time.Hour, absent, 0, 1,
		},
		"by hash, fresh": {
			"queued-hash:" + hash, data("[]"), data("[]"), data("null"), time.Second, outcome.ObsNotYetVisible, 0, 0,
		},
		"by hash, lookup failing": {
			"queued-hash:" + hash, providertest.Status(502, ""), data("[]"), data("null"), time.Hour,
			outcome.ObsTransientError, 0, 0,
		},
		"by id, not in the queue": {"queued:55", data("[]"), data("[]"), missing, time.Hour, absent, 1, 0},
		"by id, still in the queue": {
			"queued:55", waiting(), data("[]"), missing, time.Hour, outcome.ObsTransientError, 1, 0,
		},
		"by id, fresh": {"queued:55", data("[]"), data("[]"), missing, time.Second, outcome.ObsNotYetVisible, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{
				queueRoute: {tc.queue}, listRoute: {tc.active, data("[]")},
				"GET /api/torrents/mylist?bypass_cache=true&offset=1": {data("[]")},
				queuedDelete: {tc.control}, activeDelete: {data("null")},
			})
			placement := held(tc.id)
			placement.AddedAt = providertest.Epoch().Add(-tc.age)
			providertest.Kind(t, c.DeleteTorrent(t.Context(), placement), tc.want)
			if sent := wire.Requests(queuedDelete); len(sent) != tc.withdrawn {
				t.Fatalf("withdrawals = %+v, want %d", sent, tc.withdrawn)
			}
			if sent := wire.Requests(activeDelete); len(sent) != tc.deleted {
				t.Fatalf("active deletes = %+v, want %d", sent, tc.deleted)
			}
		})
	}
}

func TestDeletingAQueuedAddClearsTheLocalHold(t *testing.T) {
	t.Parallel()
	wire, c := client(t, providertest.Routes{
		addRoute:     {data(`{"queued_id":55,"hash":"` + hash + `"}`), data(`{"torrent_id":99}`)},
		queuedDelete: {data("null")},
		queueRoute:   {providertest.Status(http.StatusServiceUnavailable, "")},
	})
	first := c.Submit(t.Context(), providertest.Request())
	providertest.Kind(t, first.Observation, outcome.ObsThrottled)
	providertest.Kind(t, c.DeleteTorrent(t.Context(), first.Leftover), absent)
	second := c.Submit(t.Context(), providertest.Request())
	providertest.Kind(t, second.Observation, outcome.ObsQueued)
	if !second.Accepted() || len(wire.Requests(queueRoute)) != 0 {
		t.Fatalf("second = %+v, queue calls = %d", second, len(wire.Requests(queueRoute)))
	}
}

func TestConcurrentQueuedRetriesDoNotDoubleAdd(t *testing.T) {
	t.Parallel()
	wire := providertest.Serve(t, providertest.Routes{
		addRoute: {
			data(`{"queued_id":55,"hash":"` + hash + `"}`),
			data(`{"queued_id":66,"hash":"` + hash + `"}`),
		},
		queueRoute: {data("[]"), data(`[{"id":66,"hash":"` + hash + `"}]`)},
	})
	inAdd := make(chan struct{})
	releaseAdd := make(chan struct{})
	var addCount int
	var mu sync.Mutex
	config := wire.Config()
	baseHTTP := config.HTTP
	config.HTTP = tbDoFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == addPath {
			mu.Lock()
			addCount++
			n := addCount
			mu.Unlock()
			if n == 2 {
				close(inAdd)
				<-releaseAdd
			}
		}
		return baseHTTP.Do(r)
	})
	c, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	providertest.Kind(t, c.Submit(t.Context(), providertest.Request()).Observation, outcome.ObsThrottled)

	firstDone := make(chan provider.SubmitResult, 1)
	go func() { firstDone <- c.Submit(t.Context(), providertest.Request()) }()
	<-inAdd

	secondDone := make(chan provider.SubmitResult, 1)
	go func() { secondDone <- c.Submit(t.Context(), providertest.Request()) }()
	close(releaseAdd)

	first := <-firstDone
	second := <-secondDone
	providertest.Kind(t, first.Observation, outcome.ObsThrottled)
	providertest.Kind(t, second.Observation, outcome.ObsThrottled)
	if len(wire.Requests(addRoute)) != 2 || second.Leftover.ProviderTorrentID != "queued:66" {
		t.Fatalf("adds = %d, second = %+v", len(wire.Requests(addRoute)), second)
	}
}

type tbDoFunc func(*http.Request) (*http.Response, error)

func (f tbDoFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

const absent = outcome.ObsConfirmedAbsent
