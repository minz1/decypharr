package providertest

import (
	"context"
	"math"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
)

type Contract struct {
	Name string
	New  func(provider.Config) (provider.Client, error)

	ID string

	Queued      Routes
	Downloading Routes
	Finalizing  Routes
	Ready       Routes
	ReadyLinks  []string
	Dead        Routes

	Gone       Routes
	Listed     Routes
	Redirected Routes
	Empty      Routes

	Accepted  Routes
	Throttled Routes
	Blocked   Routes
	NotCached Routes
	Unnamed   Routes
	Zero      Routes

	List          Routes
	ListIDs       []string
	ListRoute     string
	ListingIsInfo bool

	Remove      func(provider.Client, context.Context, outcome.PlacementContext) outcome.Observation
	DeleteRoute string
	Deleted     Reply

	Blamed []string
}

func Request() provider.SubmitRequest {
	return provider.SubmitRequest{
		InfoHash: "0123456789abcdef0123456789abcdef01234567", Name: "Release", Category: "sonarr",
		DownloadUncached: true,
	}
}

func Client(
	tb testing.TB,
	build func(provider.Config) (provider.Client, error),
	config provider.Config,
) provider.Client {
	tb.Helper()
	client, err := build(config)
	if err != nil {
		tb.Fatal(err)
	}
	return client
}

const (
	halfway    = 0.5
	tolerance  = 1e-9
	transient  = outcome.ObsTransientError
	elsewhere  = "/elsewhere"
	unknownAge = -1
)

func Run(t *testing.T, c Contract) {
	t.Helper()
	c.requireComplete(t)
	t.Run("poll", c.polls)
	t.Run("absence", c.absences)
	t.Run("submit", c.submits)
	t.Run("faults", c.faults)
	t.Run("list", c.lists)
	t.Run("delete", c.deletes)
	t.Run("blame", c.blames)
	t.Run("redirects", c.redirects)
}

func (c Contract) requireComplete(t *testing.T) {
	t.Helper()
	for name, routes := range map[string]Routes{
		"Queued": c.Queued, "Downloading": c.Downloading, "Finalizing": c.Finalizing, "Ready": c.Ready,
		"Dead": c.Dead, "Gone": c.Gone, "Listed": c.Listed, "Redirected": c.Redirected, "Empty": c.Empty,
		"Accepted": c.Accepted, "Throttled": c.Throttled, "Blocked": c.Blocked, "NotCached": c.NotCached,
		"Unnamed": c.Unnamed, "Zero": c.Zero, "List": c.List,
	} {
		if len(routes) == 0 {
			t.Fatalf("the %s contract has no %s scenario", c.Name, name)
		}
	}
	if c.ID == "" || c.Remove == nil || c.DeleteRoute == "" || c.ListRoute == "" || len(c.ReadyLinks) == 0 ||
		len(c.Blamed) == 0 ||
		len(c.ListIDs) == 0 {
		t.Fatalf("the %s contract is missing an id, a route, ready links or listed ids", c.Name)
	}
}

func (c Contract) start(t *testing.T, routes Routes) (*Wire, provider.Client) {
	t.Helper()
	wire := Serve(t, routes)
	client := Client(t, c.New, wire.Config())
	t.Cleanup(func() {
		if sent := wire.Requests(c.DeleteRoute); len(sent) != 0 {
			t.Errorf("%d delete requests sent outside DeleteTorrent", len(sent))
		}
	})
	return wire, client
}

func (c Contract) placement(age time.Duration) outcome.PlacementContext {
	return outcome.PlacementContext{
		Provider: c.Name, AccountID: AccountID, ProviderTorrentID: c.ID, AddedAt: Epoch().Add(-age),
	}
}

func Kind(t *testing.T, got outcome.Observation, want outcome.ObservationKind) {
	t.Helper()
	if got.Kind() != want {
		t.Fatalf("observation = %v (%s), want %v", got, got.Reason(), want)
	}
}

func Links(files []provider.File) []string {
	var links []string
	for _, f := range files {
		links = append(links, f.Link)
	}
	return links
}

func (c Contract) polls(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		routes   Routes
		want     outcome.ObservationKind
		progress float64
		links    []string
	}{
		"queued":      {routes: c.Queued, want: outcome.ObsQueued},
		"downloading": {routes: c.Downloading, want: outcome.ObsDownloading, progress: halfway},
		"finalizing":  {routes: c.Finalizing, want: outcome.ObsFinalizingNoLinks, progress: 1},
		"ready":       {routes: c.Ready, want: outcome.ObsReady, progress: 1, links: c.ReadyLinks},
		"dead":        {routes: c.Dead, want: outcome.ObsProviderRejected},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, client := c.start(t, tc.routes)
			got := client.Poll(t.Context(), c.placement(time.Hour))
			Kind(t, got.Observation, tc.want)
			if math.Abs(got.Observation.Progress()-tc.progress) > tolerance {
				t.Errorf("progress = %v, want %v", got.Observation.Progress(), tc.progress)
			}
			if tc.want != outcome.ObsFinalizingNoLinks && !slices.Equal(Links(got.DownloadLinks), tc.links) {
				t.Errorf("links = %q, want %q", Links(got.DownloadLinks), tc.links)
			}
			if seen := got.Observation.Placement(); seen.ProviderTorrentID != c.ID || seen.Provider != c.Name {
				t.Errorf("observation is about %+v", seen)
			}
			if tc.want == outcome.ObsReady {
				files, err := provider.DecodeFiles(got.FilesJSON)
				if err != nil || !slices.Equal(Links(files), tc.links) {
					t.Errorf("files snapshot = %q, %v", got.FilesJSON, err)
				}
			}
		})
	}
}

func (c Contract) absences(t *testing.T) {
	t.Parallel()
	window := provider.DefaultSettleWindow
	for name, tc := range map[string]struct {
		routes Routes
		age    time.Duration
		want   outcome.ObservationKind
	}{
		"a fresh 404 is not yet visible":       {c.Gone, time.Second, outcome.ObsNotYetVisible},
		"just inside the settle window":        {c.Gone, window - time.Nanosecond, outcome.ObsNotYetVisible},
		"at the end of the settle window":      {c.Gone, window, outcome.ObsConfirmedAbsent},
		"an empty settled listing proves it":   {c.Empty, time.Hour, outcome.ObsConfirmedAbsent},
		"a torrent still listed is not absent": {c.Listed, time.Hour, outcome.ObsNotYetVisible},
		"a redirected listing proves nothing":  {c.Redirected, time.Hour, outcome.ObsNotYetVisible},
		"an unreadable listing proves nothing": {
			c.failingList(http.StatusBadGateway), time.Hour, outcome.ObsTransientError,
		},
		"a refused listing is an account error": {
			c.failingList(http.StatusUnauthorized), time.Hour, outcome.ObsAccountError,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, client := c.start(t, tc.routes)
			Kind(t, client.Poll(t.Context(), c.placement(tc.age)).Observation, tc.want)
		})
	}
	t.Run("a placement with no add time never settles", func(t *testing.T) {
		t.Parallel()
		_, client := c.start(t, c.Gone)
		placement := c.placement(0)
		placement.AddedAt = time.Time{}
		Kind(t, client.Poll(t.Context(), placement).Observation, outcome.ObsNotYetVisible)
	})
	t.Run("another account's placement is not polled", func(t *testing.T) {
		t.Parallel()
		wire, client := c.start(t, c.Gone)
		placement := c.placement(time.Hour)
		placement.AccountID = "account-2"
		Kind(t, client.Poll(t.Context(), placement).Observation, outcome.ObsInvalid)
		if wire.Total() != 0 {
			t.Errorf("%d requests sent for another account's placement", wire.Total())
		}
	})
}

func (c Contract) failingList(status int) Routes {
	replies := []Reply{Status(status, "")}
	if c.ListingIsInfo {
		replies = append([]Reply{c.Gone[c.ListRoute][0]}, replies...)
	}
	return c.Gone.With(Routes{c.ListRoute: replies})
}

func (c Contract) listingOnly(routes Routes) Routes {
	if !c.ListingIsInfo || len(routes[c.ListRoute]) < 2 {
		return routes
	}
	return routes.With(Routes{c.ListRoute: routes[c.ListRoute][1:]})
}

func (c Contract) submits(t *testing.T) {
	t.Parallel()
	t.Run("accepted", func(t *testing.T) {
		t.Parallel()
		_, client := c.start(t, c.Accepted)
		got := client.Submit(t.Context(), Request())
		accepted := []outcome.ObservationKind{
			outcome.ObsQueued, outcome.ObsDownloading, outcome.ObsFinalizingNoLinks, outcome.ObsReady,
		}
		if !got.Accepted() || !slices.Contains(accepted, got.Observation.Kind()) || got.Leftover.Named() {
			t.Fatalf("result = %+v (%s)", got, got.Observation.Reason())
		}
		want := c.placement(0)
		if got.Placement != want || !got.ProviderPhase.Valid() {
			t.Errorf("placement = %+v in phase %q, want %+v", got.Placement, got.ProviderPhase, want)
		}
	})
	uncached := Request()
	cachedOnly := Request()
	cachedOnly.DownloadUncached = false
	for name, tc := range map[string]struct {
		routes  Routes
		request provider.SubmitRequest
		want    outcome.ObservationKind
	}{
		"at the slot cap":           {c.Throttled, uncached, outcome.ObsThrottled},
		"blocked by the provider":   {c.Blocked, uncached, outcome.ObsProviderRejected},
		"uncached and not allowed":  {c.NotCached, cachedOnly, outcome.ObsProviderRejected},
		"accepted with no id":       {c.Unnamed, uncached, outcome.ObsTransientError},
		"accepted with the id zero": {c.Zero, uncached, outcome.ObsTransientError},
		"nothing to submit":         {nil, provider.SubmitRequest{Name: "Release"}, outcome.ObsInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, client := c.start(t, tc.routes)
			got := client.Submit(t.Context(), tc.request)
			Kind(t, got.Observation, tc.want)
			if got.Accepted() {
				t.Fatalf("placement = %+v for a refused submit", got.Placement)
			}
			if tc.want == outcome.ObsTransientError && got.Leftover.Named() {
				t.Errorf("leftover %+v for an unnamed add", got.Leftover)
			}
		})
	}
}

func (c Contract) faults(t *testing.T) {
	t.Parallel()
	type scenario struct {
		reply Reply
		want  outcome.ObservationKind
	}
	cases := map[string]scenario{
		"reset":        {Reset(), outcome.ObsTransientError},
		"unauthorized": {Status(http.StatusUnauthorized, ""), outcome.ObsAccountError},
		"forbidden":    {Status(http.StatusForbidden, ""), outcome.ObsAccountError},
		"garbage":      {OK("<html>"), outcome.ObsTransientError},
	}
	for _, status := range []int{408, 429, 500, 502, 503, 504, 520, 521, 522, 523, 524, 525} {
		cases[strconv.Itoa(status)] = scenario{Status(status, ""), outcome.ObsTransientError}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c.fault(t, tc.reply, tc.want)
		})
	}
}

func (c Contract) fault(t *testing.T, reply Reply, want outcome.ObservationKind) {
	t.Helper()
	wire := Serve(t, Routes{anyRoute: {reply}})
	client := Client(t, c.New, wire.Config())
	ctx := t.Context()

	Kind(t, client.Poll(ctx, c.placement(time.Hour)).Observation, want)

	for _, uncached := range []bool{true, false} {
		request := Request()
		request.DownloadUncached = uncached
		submitted := client.Submit(ctx, request)
		Kind(t, submitted.Observation, want)
		if submitted.Accepted() || submitted.Leftover.Named() {
			t.Errorf("submit left a placement: %+v", submitted)
		}
	}

	listed := client.List(ctx)
	Kind(t, listed.Failure, want)
	if listed.Settled || len(listed.Torrents) != 0 {
		t.Errorf("a failed listing = %+v", listed)
	}

	if reply.Body != "<html>" {
		Kind(t, c.Remove(client, ctx, c.placement(time.Hour)), want)
	}

	link, resolved := client.ResolveLink(ctx, c.placement(time.Hour), c.ReadyLinks[0])
	if resolved.Kind() != outcome.ObsReady && (link != "" || resolved.Kind() != want) {
		t.Errorf("resolve = %q, %v", link, resolved)
	}
}

func (c Contract) lists(t *testing.T) {
	t.Parallel()
	ids := func(listing provider.ListResult) []string {
		var out []string
		for _, torrent := range listing.Torrents {
			out = append(out, torrent.ProviderTorrentID)
		}
		return out
	}
	t.Run("complete", func(t *testing.T) {
		t.Parallel()
		_, client := c.start(t, c.List)
		got := client.List(t.Context())
		if !got.Settled || got.Failure.Kind() != outcome.ObsInvalid || !slices.Equal(ids(got), c.ListIDs) {
			t.Fatalf("listing = %+v", got)
		}
	})
	t.Run("a bare 204 is an empty settled listing", func(t *testing.T) {
		t.Parallel()
		_, client := c.start(t, c.Empty)
		got := client.List(t.Context())
		if !got.Settled || len(got.Torrents) != 0 || got.Failure.Kind() != outcome.ObsInvalid {
			t.Fatalf("listing = %+v", got)
		}
	})
	t.Run("a redirected listing is unsettled", func(t *testing.T) {
		t.Parallel()
		_, client := c.start(t, c.Redirected)
		if got := client.List(t.Context()); got.Settled {
			t.Fatalf("listing = %+v", got)
		}
	})
}

func (c Contract) deletes(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		reply Reply
		want  outcome.ObservationKind
	}{
		"deleted":      {c.Deleted, outcome.ObsConfirmedAbsent},
		"no content":   {Status(http.StatusNoContent, ""), outcome.ObsConfirmedAbsent},
		"rate limited": {Status(http.StatusTooManyRequests, ""), outcome.ObsTransientError},
		"server error": {Status(http.StatusInternalServerError, ""), outcome.ObsTransientError},
		"legal block":  {Status(http.StatusUnavailableForLegalReasons, ""), outcome.ObsTransientError},
		"refused":      {Status(http.StatusForbidden, ""), outcome.ObsAccountError},
		"redirected":   {Redirect(elsewhere), outcome.ObsTransientError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c.deletion(t, Routes{c.DeleteRoute: {tc.reply}}, 0, tc.want)
		})
	}
	t.Run("nothing to delete", c.missingDeletes)
	t.Run("not ours", c.foreignDeletes)
}

func (c Contract) missingDeletes(t *testing.T) {
	t.Parallel()
	window := provider.DefaultSettleWindow
	for name, tc := range map[string]struct {
		listing Routes
		age     time.Duration
		want    outcome.ObservationKind
	}{
		"fresh":                    {nil, time.Second, outcome.ObsNotYetVisible},
		"just inside the window":   {nil, window - time.Nanosecond, outcome.ObsNotYetVisible},
		"settled and unlisted":     {c.listingOnly(c.Gone), window, outcome.ObsConfirmedAbsent},
		"settled and empty":        {c.listingOnly(c.Empty), time.Hour, outcome.ObsConfirmedAbsent},
		"settled but still listed": {c.listingOnly(c.Listed), time.Hour, outcome.ObsTransientError},
		"listing redirected":       {c.listingOnly(c.Redirected), time.Hour, outcome.ObsNotYetVisible},
		"listing failing":          {c.listingOnly(c.failingList(http.StatusBadGateway)), time.Hour, transient},
		"listing refused": {
			c.listingOnly(c.failingList(http.StatusUnauthorized)), time.Hour, outcome.ObsAccountError,
		},
		"no add time and unlisted": {c.listingOnly(c.Gone), unknownAge, outcome.ObsConfirmedAbsent},
		"no add time but listed":   {c.listingOnly(c.Listed), unknownAge, outcome.ObsTransientError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			missing := Routes{c.DeleteRoute: {Status(http.StatusNotFound, "")}}
			c.deletion(t, tc.listing.With(missing), tc.age, tc.want)
		})
	}
}

func (c Contract) deletion(t *testing.T, routes Routes, age time.Duration, want outcome.ObservationKind) {
	t.Helper()
	wire := Serve(t, routes)
	client := Client(t, c.New, wire.Config())
	placement := c.placement(age)
	if age == unknownAge {
		placement.AddedAt = time.Time{}
	}
	got := c.Remove(client, t.Context(), placement)
	Kind(t, got, want)
	if sent := wire.Requests(c.DeleteRoute); len(sent) != 1 {
		t.Errorf("delete requests = %d, want 1", len(sent))
	}
	if got.Placement().ProviderTorrentID != c.ID {
		t.Errorf("observation is about %+v", got.Placement())
	}
}

func (c Contract) foreignDeletes(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(*outcome.PlacementContext){
		"unnamed":         func(p *outcome.PlacementContext) { p.ProviderTorrentID = "" },
		"zero":            func(p *outcome.PlacementContext) { p.ProviderTorrentID = "0" },
		"another account": func(p *outcome.PlacementContext) { p.AccountID = "account-2" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire := Serve(t, nil)
			client := Client(t, c.New, wire.Config())
			placement := c.placement(time.Hour)
			spoil(&placement)
			Kind(t, c.Remove(client, t.Context(), placement), outcome.ObsInvalid)
			if wire.Total() != 0 {
				t.Errorf("%d requests sent for a torrent that is not ours", wire.Total())
			}
		})
	}
}

func (c Contract) blames(t *testing.T) {
	t.Parallel()
	for _, status := range []int{401, 403, 408, 429, 500, 503, 509, 522} {
		want := transient
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			want = outcome.ObsAccountError
		}
		for i, body := range c.Blamed {
			t.Run(strconv.Itoa(status)+"/"+strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				c.fault(t, Status(status, body), want)
			})
		}
	}
	for i, body := range c.Blamed {
		t.Run("404/"+strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			wire := Serve(t, Routes{anyRoute: {Status(http.StatusNotFound, body)}})
			client := Client(t, c.New, wire.Config())
			ctx := t.Context()
			for _, got := range []outcome.Observation{
				client.Submit(ctx, Request()).Observation,
				client.Poll(ctx, c.placement(time.Hour)).Observation,
				c.Remove(client, ctx, c.placement(time.Hour)),
			} {
				if got.Kind() == outcome.ObsProviderRejected || got.Kind() == outcome.ObsThrottled ||
					got.Kind() == outcome.ObsConfirmedAbsent {
					t.Errorf("a 404 body decided %v", got)
				}
			}
		})
	}
}

func (c Contract) redirects(t *testing.T) {
	t.Parallel()
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			reply := Redirect(elsewhere)
			reply.Status = status
			wire := Serve(t, Routes{anyRoute: {reply}})
			client := Client(t, c.New, wire.Config())
			ctx := t.Context()
			submitted := client.Submit(ctx, Request())
			Kind(t, submitted.Observation, transient)
			if listed := client.List(ctx); listed.Settled || len(listed.Torrents) != 0 {
				t.Errorf("a redirected listing = %+v", listed)
			}
			polled := client.Poll(ctx, c.placement(time.Hour)).Observation.Kind()
			if polled != transient && polled != outcome.ObsNotYetVisible {
				t.Errorf("poll = %v", polled)
			}
			Kind(t, c.Remove(client, ctx, c.placement(time.Hour)), transient)
			for _, sent := range wire.requestsSeen() {
				if sent.Path == elsewhere {
					t.Fatalf("followed a redirect: %s %s", sent.Method, sent.Path)
				}
			}
		})
	}
}
