package realdebrid

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
)

func client(t *testing.T, routes providertest.Routes, allow func(string, int64) bool) (*providertest.Wire, *Client) {
	t.Helper()
	wire := providertest.Serve(t, routes)
	config := wire.Config()
	config.AllowFile = allow
	out, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	return wire, out
}

func noNFO(name string, _ int64) bool { return !strings.HasSuffix(name, ".nfo") }

func release(status, links string) providertest.Reply {
	sel := "1"
	if status == statusWaitingSelection {
		sel = "0"
	}
	return providertest.OK(`{"id":"AB1","filename":"Release","bytes":30,"progress":0,"status":"` + status + `",` +
		`"files":[{"id":1,"path":"/a.mkv","bytes":10,"selected":` + sel + `},` +
		`{"id":2,"path":"/b.nfo","bytes":1,"selected":0},` +
		`{"id":3,"path":"/c.mkv","bytes":10,"selected":` + sel + `}],"links":` + links + `}`)
}

func waiting() providertest.Routes {
	done := release("downloaded", `["https://real-debrid.example/d/1","https://real-debrid.example/d/3"]`)
	return added(`{"id":"AB1"}`).With(providertest.Routes{
		infoRoute:   {release("waiting_files_selection", `[]`), done},
		selectRoute: {providertest.Status(http.StatusNoContent, "")},
	})
}

func held() outcome.PlacementContext {
	return outcome.PlacementContext{Provider: defaultName, AccountID: providertest.AccountID, ProviderTorrentID: "AB1"}
}

func TestSubmitSelectsTheAllowedFiles(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		asked []string
		want  string
	}{
		"everything allowed":          {nil, "files=1%2C3"},
		"only what was asked for":     {[]string{"c.mkv"}, "files=3"},
		"asked for nothing that fits": {[]string{"b.nfo"}, "files=1%2C3"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, waiting(), noNFO)
			request := providertest.Request()
			request.DownloadUncached, request.SelectedFiles = false, tc.asked
			got := c.Submit(t.Context(), request)
			providertest.Kind(t, got.Observation, outcome.ObsReady)
			sent := wire.Requests(selectRoute)
			if len(sent) != 1 || sent[0].Body != tc.want {
				t.Fatalf("selections = %+v, want %q", sent, tc.want)
			}
		})
	}
}

func TestSubmitWithNothingAllowedKeepsTheTorrentAndSaysSo(t *testing.T) {
	t.Parallel()
	wire, c := client(t, waiting(), func(string, int64) bool { return false })
	got := c.Submit(t.Context(), providertest.Request())
	if !got.Accepted() || !got.NoAllowedFiles || len(wire.Requests(selectRoute)) != 0 {
		t.Fatalf("result = %+v", got)
	}
}

func TestPollSelectsFilesForAWaitingTorrent(t *testing.T) {
	t.Parallel()
	wire, c := client(t, providertest.Routes{
		infoRoute:   {release("waiting_files_selection", `[]`)},
		selectRoute: {providertest.Status(http.StatusNoContent, "")},
	}, noNFO)
	providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsQueued)
	if sent := wire.Requests(selectRoute); len(sent) != 1 || sent[0].Body != "files=1%2C3" {
		t.Fatalf("selections = %+v", sent)
	}
}

func TestAPackedReleaseIsOneArchive(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{
		infoRoute: {release("downloaded", `["https://real-debrid.example/d/rar"]`)},
	}, func(name string, _ int64) bool { return strings.HasSuffix(name, ".mkv") })
	got := c.Poll(t.Context(), held())
	providertest.Kind(t, got.Observation, outcome.ObsReady)
	if len(got.DownloadLinks) != 1 {
		t.Fatalf("links = %+v", got.DownloadLinks)
	}
	file := got.DownloadLinks[0]
	if !file.Archive || file.Name != "Release.rar" || !slices.Equal(file.Members, []string{"a.mkv", "c.mkv"}) {
		t.Fatalf("archive = %+v", file)
	}
}

func TestSubmitStopsPollingAStuckMagnet(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		uncached bool
		want     outcome.ObservationKind
		polls    int
	}{
		"cached only":      {false, outcome.ObsTransientError, maxConversionPolls},
		"uncached allowed": {true, outcome.ObsQueued, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, added(`{"id":"AB1"}`).With(providertest.Routes{
				infoRoute: {release("magnet_conversion", `[]`)},
			}), nil)
			request := providertest.Request()
			request.DownloadUncached = tc.uncached
			got := c.Submit(t.Context(), request)
			providertest.Kind(t, got.Observation, tc.want)
			if got.Accepted() != tc.uncached || got.Leftover.Named() == tc.uncached {
				t.Fatalf("result = %+v", got)
			}
			if polls := len(wire.Requests(infoRoute)); polls != tc.polls && name != "reset" {
				t.Fatalf("polls = %d, want %d", polls, tc.polls)
			}
		})
	}
}

func TestTerminalStatusesAreRejections(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"error", "magnet_error", "virus", "dead"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, added(`{"id":"AB1"}`).With(providertest.Routes{
				infoRoute: {release(status, `[]`)},
			}), nil)
			providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsProviderRejected)
			got := c.Submit(t.Context(), providertest.Request())
			providertest.Kind(t, got.Observation, outcome.ObsProviderRejected)
			if got.Accepted() || got.Leftover.ProviderTorrentID != "AB1" {
				t.Fatalf("result = %+v", got)
			}
		})
	}
}

func TestAnUnknownStatusCondemnsNothing(t *testing.T) {
	t.Parallel()
	_, c := client(t, added(`{"id":"AB1"}`).With(providertest.Routes{
		infoRoute: {release("brand_new_status", `[]`)},
	}), nil)
	providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsDownloading)
	request := providertest.Request()
	providertest.Kind(t, c.Submit(t.Context(), request).Observation, outcome.ObsDownloading)
	request.DownloadUncached = false
	got := c.Submit(t.Context(), request)
	providertest.Kind(t, got.Observation, outcome.ObsTransientError)
	if got.Leftover.ProviderTorrentID != "AB1" {
		t.Fatalf("result = %+v", got)
	}
}

func TestErrorCodes(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]outcome.ObservationKind{
		"7": outcome.ObsTransientError, "8": outcome.ObsAccountError, "9": outcome.ObsAccountError,
		"14": outcome.ObsAccountError, "15": outcome.ObsAccountError, "21": outcome.ObsThrottled,
		"22": outcome.ObsAccountError, "23": outcome.ObsAccountError, "35": outcome.ObsProviderRejected,
		"36": outcome.ObsAccountError, "99": outcome.ObsTransientError,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, refusal(http.StatusBadRequest, code), nil)
			providertest.Kind(t, c.Submit(t.Context(), providertest.Request()).Observation, want)
		})
	}
}

func TestStatusesWithoutAnErrorCode(t *testing.T) {
	t.Parallel()
	for status, want := range map[int]outcome.ObservationKind{
		http.StatusUnavailableForLegalReasons: outcome.ObsProviderRejected,
		509:                                   outcome.ObsTransientError,
	} {
		_, c := client(t, providertest.Routes{addRoute: {providertest.Status(status, "")}}, nil)
		providertest.Kind(t, c.Submit(t.Context(), providertest.Request()).Observation, want)
	}
}

func TestSubmitUploadsTorrentBytes(t *testing.T) {
	t.Parallel()
	const upload = "PUT /torrents/addTorrent"
	wire, c := client(t, providertest.Routes{
		upload:    {providertest.Status(http.StatusCreated, `{"id":"AB1"}`)},
		infoRoute: {release("downloading", `[]`)},
	}, nil)
	request := providertest.Request()
	request.TorrentBytes = []byte("d4:infoe")
	providertest.Kind(t, c.Submit(t.Context(), request).Observation, outcome.ObsDownloading)
	if sent := wire.Requests(upload); len(sent) != 1 || sent[0].Body != "d4:infoe" {
		t.Fatalf("uploads = %+v", sent)
	}
}

func TestOnlyAProvenListingIsSettled(t *testing.T) {
	t.Parallel()
	noContent := func(total string) providertest.Reply {
		reply := providertest.Status(http.StatusNoContent, "")
		reply.Header = map[string]string{"X-Total-Count": total}
		return reply
	}
	for name, tc := range map[string]struct {
		reply   providertest.Reply
		settled bool
	}{
		"matching total":        {listing("1", row("AB1")), true},
		"empty with zero total": {noContent("0"), true},
		"empty with a total":    {noContent("3"), false},
		"more than listed":      {listing("3", row("AB1")), false},
		"padded total":          {listing("01", row("AB1")), false},
		"no total":              {providertest.OK("[" + row("AB1") + "]"), false},
		"repeated id":           {listing("2", row("AB1"), row("AB1")), false},
		"empty id":              {listing("1", row("")), false},
		"not an array":          {providertest.OK("null"), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{listRoute: {tc.reply}}, nil)
			if got := c.List(t.Context()); got.Settled != tc.settled {
				t.Fatalf("listing = %+v", got)
			}
		})
	}
}

func TestSubmitSelectsOnlyOnce(t *testing.T) {
	t.Parallel()
	wire, c := client(t, added(`{"id":"AB1"}`).With(providertest.Routes{
		infoRoute:   {release("waiting_files_selection", `[]`)},
		selectRoute: {providertest.Status(http.StatusNoContent, "")},
	}), nil)
	request := providertest.Request()
	request.DownloadUncached = false
	providertest.Kind(t, c.Submit(t.Context(), request).Observation, outcome.ObsTransientError)
	if sent := wire.Requests(selectRoute); len(sent) != 1 {
		t.Fatalf("selections = %d", len(sent))
	}
}

func TestASlotCapAtSelectionIsThrottled(t *testing.T) {
	t.Parallel()
	_, c := client(t, added(`{"id":"AB1"}`).With(providertest.Routes{
		infoRoute:   {release("waiting_files_selection", `[]`)},
		selectRoute: {providertest.Status(http.StatusBadRequest, `{"error":"x","error_code":21}`)},
	}), nil)
	got := c.Submit(t.Context(), providertest.Request())
	providertest.Kind(t, got.Observation, outcome.ObsThrottled)
	if got.Accepted() || got.Leftover.ProviderTorrentID != "AB1" {
		t.Fatalf("result = %+v", got)
	}
}

func TestAReplyAboutAnotherTorrentProvesNothing(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{
		infoRoute: {providertest.OK(`{"id":"ZZ9","status":"dead","files":[],"links":[]}`)},
	}, nil)
	providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsTransientError)
}

type unreadableCase struct {
	info    providertest.Reply
	want    outcome.ObservationKind
	polls   int
	passing bool
}

func TestAnUnreadableTorrentIsKeptOnlyThroughAPassingFailure(t *testing.T) {
	t.Parallel()
	cases := map[string]unreadableCase{
		"unauthorized": {providertest.Status(401, ""), outcome.ObsAccountError, 1, false},
		"slot cap":     {providertest.Status(400, `{"error_code":21}`), outcome.ObsThrottled, 1, false},
		"blocked":      {providertest.Status(451, ""), outcome.ObsProviderRejected, 1, false},
		"unavailable":  {providertest.Status(503, ""), outcome.ObsTransientError, maxConversionPolls, true},
		"rate limited": {providertest.Status(429, ""), outcome.ObsTransientError, maxConversionPolls, true},
		"not found":    {gone(), outcome.ObsTransientError, maxConversionPolls, true},
		"reset":        {providertest.Reset(), outcome.ObsTransientError, maxConversionPolls, true},
	}
	for name, tc := range cases {
		for step, routes := range map[string]providertest.Routes{
			"info":   {infoRoute: {tc.info}},
			"select": {infoRoute: {release("waiting_files_selection", `[]`)}, selectRoute: {tc.info}},
		} {
			for _, uncached := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s at %s uncached %t", name, step, uncached), func(t *testing.T) {
					t.Parallel()
					checkUnreadableTorrent(t, name, tc, routes, uncached)
				})
			}
		}
	}
}

func checkUnreadableTorrent(
	t *testing.T, name string, tc unreadableCase, routes providertest.Routes, uncached bool,
) {
	t.Helper()
	wire, c := client(t, added(`{"id":"AB1"}`).With(routes), nil)
	request := providertest.Request()
	request.DownloadUncached = uncached
	got := c.Submit(t.Context(), request)
	if tc.passing && uncached {
		providertest.Kind(t, got.Observation, outcome.ObsQueued)
		if !got.Accepted() || got.Placement.ProviderTorrentID != "AB1" || got.Leftover.Named() {
			t.Fatalf("result = %+v, want the placement kept", got)
		}
	} else {
		providertest.Kind(t, got.Observation, tc.want)
		if got.Accepted() || got.Leftover.ProviderTorrentID != "AB1" {
			t.Fatalf("result = %+v", got)
		}
	}
	if polls := len(wire.Requests(infoRoute)); polls != tc.polls && name != "reset" {
		t.Fatalf("polls = %d, want %d", polls, tc.polls)
	}
}

func TestAPassingFailureAfterTheAddIsRetried(t *testing.T) {
	t.Parallel()
	_, c := client(t, added(`{"id":"AB1"}`).With(providertest.Routes{
		infoRoute: {providertest.Status(503, ""), release("downloading", `[]`)},
	}), nil)
	got := c.Submit(t.Context(), providertest.Request())
	providertest.Kind(t, got.Observation, outcome.ObsDownloading)
	if !got.Accepted() {
		t.Fatalf("result = %+v", got)
	}
}

func TestSubmitAcrossMovesOnFromAProviderThatCannotReadItsAdd(t *testing.T) {
	t.Parallel()
	_, first := client(t, added(`{"id":"AB1"}`).With(providertest.Routes{
		infoRoute: {providertest.Status(401, "")},
	}), nil)
	_, second := client(t, added(`{"id":"AB1"}`).With(providertest.Routes{
		infoRoute: {release("downloading", `[]`)},
	}), nil)
	got := provider.SubmitAcross(t.Context(), providertest.Request(), []provider.Client{first, second})
	if len(got.Attempts) != 2 || !got.Accepted() || len(got.Leftovers) != 1 {
		t.Fatalf("result = %+v", got)
	}
}

func TestTheListingIsReadToTheEnd(t *testing.T) {
	t.Parallel()
	const (
		second = "GET /torrents?limit=5000&offset=2"
		third  = "GET /torrents?limit=5000&offset=3"
	)
	first := listing("3", row("CD2"), row("EF3"))
	last := listing("3", row("AB1"))
	noContent := providertest.Status(http.StatusNoContent, "")
	for name, tc := range map[string]struct {
		second  providertest.Reply
		settled bool
		listed  int
	}{
		"two pages":               {last, true, 3},
		"no content too early":    {noContent, false, 2},
		"an empty page too early": {listing("3"), false, 2},
		"a redirected page":       {providertest.Redirect("/moved"), false, 2},
		"the total moved":         {listing("4", row("AB1")), false, 4},
		"a repeated page":         {first, false, 2},
		"no total on a page":      {providertest.OK("[" + row("AB1") + "]"), false, 3},
		"a failing page":          {providertest.Status(503, ""), false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{
				listRoute: {first}, second: {tc.second}, third: {listing("4", row("GH4"))},
			}, nil)
			got := c.List(t.Context())
			if got.Settled != tc.settled || len(got.Torrents) != tc.listed {
				t.Fatalf("listing = %+v", got)
			}
		})
	}
}

func TestAbsenceIsProvenAcrossPages(t *testing.T) {
	t.Parallel()
	const second = "GET /torrents?limit=5000&offset=1"
	for name, tc := range map[string]struct {
		last providertest.Reply
		want outcome.ObservationKind
	}{
		"on the second page": {listing("2", row("AB1")), outcome.ObsNotYetVisible},
		"on neither page":    {listing("2", row("EF3")), outcome.ObsConfirmedAbsent},
		"second page empty":  {providertest.Status(http.StatusNoContent, ""), outcome.ObsNotYetVisible},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{
				infoRoute: {gone()}, listRoute: {listing("2", row("CD2"))}, second: {tc.last},
			}, nil)
			placement := held()
			placement.AddedAt = providertest.Epoch().Add(-time.Hour)
			providertest.Kind(t, c.Poll(t.Context(), placement).Observation, tc.want)
		})
	}
}

func TestNoContentWithConflictingTotalHeadersIsUnsettled(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add(totalHeader, "0")
		w.Header().Add(totalHeader, "5")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c, err := New(provider.Config{
		AccountID: providertest.AccountID,
		APIKey:    "test-key",
		BaseURL:   srv.URL,
		HTTP:      srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := c.List(t.Context())
	if got.Settled {
		t.Fatalf("listing = %+v, want unsettled", got)
	}
}

type explicitOutageCase struct {
	routes   providertest.Routes
	accept   bool
	pollNext bool
	want     outcome.ObservationKind
	selects  int
}

func TestExplicitSelectionOutageAbandonsLeftoverInsteadOfQueueingAllFiles(t *testing.T) {
	t.Parallel()
	const selectedWaiting = `{"id":"AB1","filename":"Show","bytes":12000,"progress":0,` +
		`"status":"waiting_files_selection","files":[` +
		`{"id":1,"path":"/Show/a.mkv","bytes":5000,"selected":0},` +
		`{"id":2,"path":"/Show/b.nfo","bytes":200,"selected":0},` +
		`{"id":3,"path":"/Show/c.mkv","bytes":7000,"selected":1}` +
		`],"links":[]}`
	cases := map[string]explicitOutageCase{
		"transient info failure before selection": {
			routes: providertest.Routes{infoRoute: {providertest.Status(http.StatusServiceUnavailable, "")}},
			want:   outcome.ObsTransientError,
		},
		"transient select failure": {
			routes: providertest.Routes{
				infoRoute:   {release("waiting_files_selection", `[]`)},
				selectRoute: {providertest.Status(http.StatusServiceUnavailable, "")},
			},
			want:    outcome.ObsTransientError,
			selects: maxConversionPolls,
		},
		"stuck magnet conversion before selection": {
			routes: providertest.Routes{infoRoute: {release("magnet_conversion", `[]`)}},
			want:   outcome.ObsTransientError,
		},
		"select accepted but info stays waiting_files_selection": {
			routes: providertest.Routes{
				infoRoute:   {release("waiting_files_selection", `[]`)},
				selectRoute: {providertest.Status(http.StatusNoContent, "")},
			},
			want:    outcome.ObsTransientError,
			selects: 1,
		},
		"transient info recovers, confirms selection, and follow-up poll preserves subset": {
			routes: providertest.Routes{
				infoRoute: {
					providertest.Status(http.StatusServiceUnavailable, ""),
					release("waiting_files_selection", `[]`),
					release("queued", `[]`),
					providertest.OK(selectedWaiting),
				},
				selectRoute: {providertest.Status(http.StatusNoContent, "")},
			},
			accept:   true,
			pollNext: true,
			want:     outcome.ObsQueued,
			selects:  1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkExplicitSelectionOutage(t, tc)
		})
	}
}

func checkExplicitSelectionOutage(t *testing.T, tc explicitOutageCase) {
	t.Helper()
	wire, c := client(t, added(`{"id":"AB1"}`).With(tc.routes), noNFO)
	request := providertest.Request()
	request.DownloadUncached = true
	request.SelectedFiles = []string{"c.mkv"}
	got := c.Submit(t.Context(), request)
	providertest.Kind(t, got.Observation, tc.want)
	if tc.accept {
		if !got.Accepted() || got.Placement.ProviderTorrentID != "AB1" || got.Leftover.Named() {
			t.Fatalf("result = %+v, want accepted placement AB1 with no leftover", got)
		}
		if tc.pollNext {
			polled := c.Poll(t.Context(), got.Placement)
			providertest.Kind(t, polled.Observation, outcome.ObsQueued)
		}
	} else if got.Accepted() || got.Leftover.ProviderTorrentID != "AB1" {
		t.Fatalf("result = %+v, want abandoned leftover AB1", got)
	}
	sent := wire.Requests(selectRoute)
	if len(sent) != tc.selects {
		t.Fatalf("selectFiles calls = %d, want %d", len(sent), tc.selects)
	}
	for _, req := range sent {
		if req.Body != "files=3" {
			t.Errorf("selectFiles body = %q, want %q", req.Body, "files=3")
		}
	}
}
