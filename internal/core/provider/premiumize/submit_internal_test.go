package premiumize

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
)

const itemRoute = "GET /api/item/details"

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
	return outcome.PlacementContext{Provider: defaultName, AccountID: providertest.AccountID, ProviderTorrentID: "TR1"}
}

func TestTheCacheCheckDecidesWhatIsAdded(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		check providertest.Reply
		want  outcome.ObservationKind
	}{
		"not cached":       {success(`,"response":[false]`), outcome.ObsProviderRejected},
		"check failed":     {providertest.Status(502, ""), outcome.ObsTransientError},
		"check refused":    {refused("auth_failed"), outcome.ObsAccountError},
		"no answer":        {success(`,"response":[]`), outcome.ObsTransientError},
		"too many answers": {success(`,"response":[true,true]`), outcome.ObsTransientError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{cacheRoute: {tc.check}})
			request := providertest.Request()
			request.DownloadUncached = false
			providertest.Kind(t, c.Submit(t.Context(), request).Observation, tc.want)
			want := url.Values{"items[]": {request.MagnetLink()}}.Encode()
			if sent := wire.Requests(cacheRoute); len(sent) != 1 || sent[0].Body != want {
				t.Fatalf("checks = %+v", sent)
			}
		})
	}
}

func TestSubmitSendsWhatItWasGiven(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		torrent []byte
		want    string
	}{
		"magnet":  {nil, "src=magnet"},
		"torrent": {[]byte("d4:infoe"), `name="src"; filename="Release.torrent"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, providertest.Routes{addRoute: {success(`,"id":"TR1"`)}})
			request := providertest.Request()
			request.TorrentBytes = tc.torrent
			providertest.Kind(t, c.Submit(t.Context(), request).Observation, outcome.ObsQueued)
			if sent := wire.Requests(addRoute); len(sent) != 1 || !strings.Contains(sent[0].Body, tc.want) {
				t.Fatalf("adds = %+v", sent)
			}
		})
	}
}

func TestSubmitCodes(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]outcome.ObservationKind{
		"account_limit_reached": outcome.ObsThrottled, "service_limit_reached": outcome.ObsThrottled,
		"invalid_request": outcome.ObsProviderRejected, "service_unsupported": outcome.ObsProviderRejected,
		"permanent_error": outcome.ObsProviderRejected, "auth_failed": outcome.ObsAccountError,
		"authentication_failed": outcome.ObsAccountError, "not_logged_in": outcome.ObsAccountError,
		"premium_required": outcome.ObsAccountError, "not_found": outcome.ObsTransientError,
		"something_new": outcome.ObsTransientError,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{addRoute: {refused(code)}})
			providertest.Kind(t, c.Submit(t.Context(), providertest.Request()).Observation, want)
		})
	}
}

func TestSubmitOnlyCodesDoNotCondemnAPoll(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{listRoute: {refused("permanent_error")}})
	providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsTransientError)
}

func TestTransferStates(t *testing.T) {
	t.Parallel()
	for status, tc := range map[string]struct {
		want     outcome.ObservationKind
		reported string
		progress float64
	}{
		"waiting":   {outcome.ObsQueued, "0", 0},
		"queued":    {outcome.ObsQueued, "0", 0},
		"running":   {outcome.ObsDownloading, "50", 0.5},
		"brand_new": {outcome.ObsDownloading, "0.25", 0.25},
		"error":     {outcome.ObsProviderRejected, "0", 0},
		"timeout":   {outcome.ObsProviderRejected, "0", 0},
		"deleted":   {outcome.ObsConfirmedAbsent, "0", 0},
		"seeding":   {outcome.ObsReady, "1", 1},
	} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{
				listRoute:   {transfers(entry("TR1", status, tc.reported))},
				folderRoute: {folder("https://pm.example/a.mkv")},
			})
			placement := held()
			placement.AddedAt = providertest.Epoch().Add(-time.Hour)
			got := c.Poll(t.Context(), placement).Observation
			providertest.Kind(t, got, tc.want)
			if got.Progress() != tc.progress {
				t.Errorf("progress = %v, want %v", got.Progress(), tc.progress)
			}
		})
	}
}

func TestASingleFileTransferReadsTheItem(t *testing.T) {
	t.Parallel()
	row := `{"id":"TR1","name":"Release","status":"finished","progress":1,"folder_id":null,"file_id":"I9"}`
	wire, c := client(t, providertest.Routes{
		listRoute: {transfers(row)},
		itemRoute: {providertest.OK(`{"id":"I9","name":"a.mkv","size":10,"link":"https://pm.example/a.mkv"}`)},
	})
	got := c.Poll(t.Context(), held())
	providertest.Kind(t, got.Observation, outcome.ObsReady)
	if !slices.Equal(providertest.Links(got.DownloadLinks), []string{"premiumize://I9"}) {
		t.Fatalf("links = %+v", got.DownloadLinks)
	}
	if sent := wire.Requests(itemRoute); len(sent) != 1 || sent[0].Query != "id=I9" {
		t.Fatalf("item requests = %+v", sent)
	}
}

func TestNestedFoldersAreWalked(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{
		listRoute:                    {transfers(entry("TR1", "finished", "1"))},
		folderRoute:                  {success(`,"content":[{"id":"F2","name":"Season 1","type":"folder"}]`)},
		"GET /api/folder/list?id=F2": {folder("https://pm.example/a.mkv")},
	})
	got := c.Poll(t.Context(), held())
	providertest.Kind(t, got.Observation, outcome.ObsReady)
	if len(got.DownloadLinks) != 1 || got.DownloadLinks[0].Path != "Season 1/a.mkv" {
		t.Fatalf("files = %+v", got.DownloadLinks)
	}
}

func TestAFolderThatContainsItselfIsAbandoned(t *testing.T) {
	t.Parallel()
	wire, c := client(t, providertest.Routes{
		listRoute:              {transfers(entry("TR1", "finished", "1"))},
		"GET /api/folder/list": {success(`,"content":[{"id":"F1","name":"again","type":"folder"}]`)},
	})
	providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsTransientError)
	if walked := len(wire.Requests("GET /api/folder/list")); walked != maxDepth+1 {
		t.Fatalf("folder requests = %d", walked)
	}
}

func TestResolveLink(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{
		itemRoute: {providertest.OK(`{"id":"I1","name":"a.mkv","link":"https://pm.example/fresh"}`)},
	})
	for link, want := range map[string]string{
		"premiumize://I1":        "https://pm.example/fresh",
		"https://pm.example/old": "https://pm.example/old",
		"http://pm.example/old":  "http://pm.example/old",
		"premiumize://":          "",
		"ftp://pm.example/old":   "",
	} {
		got, observation := c.ResolveLink(t.Context(), held(), link)
		if got != want || (want != "") != (observation.Kind() == outcome.ObsReady) {
			t.Errorf("%s resolved to %q, %v", link, got, observation)
		}
	}
}

func TestOnlyAProvenListingIsSettled(t *testing.T) {
	t.Parallel()
	numeric := `{"id":"TR9","name":"Release","status":"queued","folder_id":12,"file_id":34}`
	for name, tc := range map[string]struct {
		reply   providertest.Reply
		settled bool
		listed  int
	}{
		"listed":      {transfers(entry("TR1", "queued", "0")), true, 1},
		"numeric ids": {transfers(numeric), true, 1},
		"empty":       {transfers(), true, 0},
		"no list":     {success(""), false, 0},
		"repeated id": {transfers(entry("TR1", "queued", "0"), entry("TR1", "queued", "0")), false, 2},
		"empty id":    {transfers(entry("", "queued", "0")), false, 0},
		"other 3xx":   {providertest.Status(300, `{"status":"success","transfers":[]}`), false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{listRoute: {tc.reply}})
			got := c.List(t.Context())
			if got.Settled != tc.settled || len(got.Torrents) != tc.listed {
				t.Fatalf("listing = %+v", got)
			}
		})
	}
}

func TestAnItemReplyAboutAnotherItemResolvesNothing(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{
		itemRoute: {providertest.OK(`{"id":"I2","name":"b.mkv","link":"https://pm.example/other"}`)},
	})
	link, got := c.ResolveLink(t.Context(), held(), "premiumize://I1")
	providertest.Kind(t, got, outcome.ObsTransientError)
	if link != "" {
		t.Fatalf("link = %q", link)
	}
}

type following struct{ *http.Client }

func settled() outcome.PlacementContext {
	placement := held()
	placement.AddedAt = providertest.Epoch().Add(-time.Hour)
	return placement
}

func TestARedirectedListingDecidesNothing(t *testing.T) {
	t.Parallel()
	banned := transfers(entry("TR1", "banned", "0"))
	for name, follows := range map[string]bool{"followed": true, "raw": false} {
		for status, reply := range map[string]providertest.Reply{
			"banned": banned, "deleted": transfers(entry("TR1", "deleted", "0")), "empty": transfers(),
		} {
			t.Run(name+" "+status, func(t *testing.T) {
				t.Parallel()
				wire := providertest.Serve(t, providertest.Routes{
					listRoute: {providertest.Redirect("/moved")}, "GET /moved": {reply},
				})
				config := wire.Config()
				if follows {
					config.HTTP = following{&http.Client{}}
				}
				c, err := New(config)
				if err != nil {
					t.Fatal(err)
				}
				providertest.Kind(t, c.Poll(t.Context(), settled()).Observation, outcome.ObsNotYetVisible)
				listed := c.List(t.Context())
				if listed.Settled || len(listed.Torrents) != 0 || listed.Failure.Kind() != outcome.ObsInvalid {
					t.Fatalf("listing = %+v", listed)
				}
			})
		}
	}
}

func TestADeletedRowNeedsTimeAndASettledListing(t *testing.T) {
	t.Parallel()
	deleted := entry("TR1", "deleted", "0")
	banned := entry("TR1", "banned", "0")
	for name, tc := range map[string]struct {
		rows []string
		age  time.Duration
		want outcome.ObservationKind
	}{
		"fresh":              {[]string{deleted}, time.Second, outcome.ObsNotYetVisible},
		"past the window":    {[]string{deleted}, time.Hour, outcome.ObsConfirmedAbsent},
		"an unproven list":   {[]string{deleted, deleted}, time.Hour, outcome.ObsNotYetVisible},
		"unproven and fresh": {[]string{deleted, deleted}, time.Second, outcome.ObsNotYetVisible},
		"banned duplicate":   {[]string{banned, deleted}, time.Second, outcome.ObsNotYetVisible},
		"banned settled age": {[]string{banned, deleted}, time.Hour, outcome.ObsNotYetVisible},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{listRoute: {transfers(tc.rows...)}})
			placement := held()
			placement.AddedAt = providertest.Epoch().Add(-tc.age)
			providertest.Kind(t, c.Poll(t.Context(), placement).Observation, tc.want)
		})
	}
}
