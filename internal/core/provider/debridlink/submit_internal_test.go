package debridlink

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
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
	return outcome.PlacementContext{Provider: defaultName, AccountID: providertest.AccountID, ProviderTorrentID: "DL1"}
}

type paced struct {
	*http.Client

	pauses chan time.Duration
}

func (p paced) Pause(d time.Duration) { p.pauses <- d }

func TestAFloodWarningPausesTheAccount(t *testing.T) {
	t.Parallel()
	config := providertest.Serve(t, providertest.Routes{addRoute: {failure("floodDetected")}}).Config()
	pauses := make(chan time.Duration, 1)
	config.HTTP = paced{Client: &http.Client{}, pauses: pauses}
	c, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	providertest.Kind(t, c.Submit(t.Context(), providertest.Request()).Observation, outcome.ObsTransientError)
	if got := len(pauses); got != 1 || <-pauses != time.Hour {
		t.Fatalf("pauses = %d", got)
	}
}

func TestSubmitCodes(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]outcome.ObservationKind{
		"maxTorrent": outcome.ObsThrottled, "maxTransfer": outcome.ObsThrottled,
		"maxData": outcome.ObsThrottled, "maxDataHost": outcome.ObsThrottled,
		"torrentTooBig": outcome.ObsProviderRejected, "notAddTorrent": outcome.ObsProviderRejected,
		"fileNotAvailable": outcome.ObsProviderRejected, "badToken": outcome.ObsAccountError,
		"badSign": outcome.ObsAccountError, "expired_token": outcome.ObsAccountError,
		"notPremium": outcome.ObsAccountError, "badId": outcome.ObsTransientError,
		"somethingNew": outcome.ObsTransientError,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, refusal(code))
			providertest.Kind(t, c.Submit(t.Context(), providertest.Request()).Observation, want)
		})
	}
}

func TestSubmitOnlyCodesDoNotCondemnAPoll(t *testing.T) {
	t.Parallel()
	_, c := client(t, providertest.Routes{infoRoute: {failure("torrentTooBig")}})
	providertest.Kind(t, c.Poll(t.Context(), held()).Observation, outcome.ObsTransientError)
}

func TestSubmitSendsWhatItWasGiven(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		torrent []byte
		want    string
	}{
		"magnet":  {nil, `{"url":"magnet:?xt=urn:btih:`},
		"torrent": {[]byte("d4:infoe"), `name="file"; filename="Release.torrent"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, c := client(t, added(entry("DL1", 4, 0, "")))
			request := providertest.Request()
			request.TorrentBytes = tc.torrent
			providertest.Kind(t, c.Submit(t.Context(), request).Observation, outcome.ObsDownloading)
			if sent := wire.Requests(addRoute); len(sent) != 1 || !strings.Contains(sent[0].Body, tc.want) {
				t.Fatalf("adds = %+v", sent)
			}
		})
	}
}

func TestACachedAddIsAcceptedWhenUncachedIsOff(t *testing.T) {
	t.Parallel()
	_, c := client(t, added(entry("DL1", 100, 100, "https://dl.example/a.mkv")))
	request := providertest.Request()
	request.DownloadUncached = false
	got := c.Submit(t.Context(), request)
	providertest.Kind(t, got.Observation, outcome.ObsReady)
	if !got.Accepted() || got.Leftover.Named() {
		t.Fatalf("result = %+v", got)
	}
}

func TestTorrentStates(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		body string
		want outcome.ObservationKind
	}{
		"waiting for a check":   {entry("DL1", statusCheckWaiting, 0, ""), outcome.ObsQueued},
		"checking":              {entry("DL1", statusChecking, 0, ""), outcome.ObsQueued},
		"waiting to download":   {entry("DL1", statusDownloadQueued, 0, ""), outcome.ObsQueued},
		"checking with data":    {entry("DL1", statusChecking, 10, ""), outcome.ObsDownloading},
		"paused at zero":        {entry("DL1", 0, 0, ""), outcome.ObsDownloading},
		"seeding complete":      {entry("DL1", 6, 100, "https://dl.example/a"), outcome.ObsReady},
		"done without percent":  {entry("DL1", statusDone, 0, "https://dl.example/a"), outcome.ObsReady},
		"percent past the roof": {entry("DL1", 4, 250, ""), outcome.ObsFinalizingNoLinks},
		"errored": {
			`{"id":"DL1","name":"Release","status":1,"errorId":3,"downloadPercent":0}`, outcome.ObsDownloading,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{infoRoute: {value("[" + tc.body + "]")}})
			providertest.Kind(t, c.Poll(t.Context(), held()).Observation, tc.want)
		})
	}
}

func TestAReleaseWithNoAllowedFileSaysSo(t *testing.T) {
	t.Parallel()
	ready := value("[" + entry("DL1", statusDone, percent, "https://dl.example/a.mkv") + "]")
	config := providertest.Serve(t, providertest.Routes{infoRoute: {ready}}).Config()
	config.AllowFile = func(name string, size int64) bool { return name != "a.mkv" || size != 10 }
	c, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	got := c.Poll(t.Context(), held())
	providertest.Kind(t, got.Observation, outcome.ObsReady)
	files, err := provider.DecodeFiles(got.FilesJSON)
	if err != nil || len(files) != 0 || len(got.DownloadLinks) != 0 || !got.NoAllowedFiles {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestOnlyAProvenListingIsSettled(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		second  providertest.Reply
		settled bool
		listed  int
	}{
		"an empty last page":    {value("[]"), true, 1},
		"a repeated page":       {list("DL1"), false, 1},
		"a page with no list":   {value("null"), false, 1},
		"a failing second page": {providertest.Status(http.StatusBadGateway, ""), false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, c := client(t, providertest.Routes{listRoute: {list("DL1")}, nextRoute: {tc.second}})
			got := c.List(t.Context())
			if got.Settled != tc.settled || len(got.Torrents) != tc.listed {
				t.Fatalf("listing = %+v", got)
			}
		})
	}
}

func TestAnErroredAddIsNotCalledUncached(t *testing.T) {
	t.Parallel()
	_, c := client(t, added(`{"id":"DL1","name":"Release","status":4,"errorId":3,"downloadPercent":10}`))
	request := providertest.Request()
	request.DownloadUncached = false
	got := c.Submit(t.Context(), request)
	providertest.Kind(t, got.Observation, outcome.ObsTransientError)
	if got.Leftover.ProviderTorrentID != "DL1" {
		t.Fatalf("result = %+v", got)
	}
}

func TestProtectedFloodBodyDoesNotTriggerCooldown(t *testing.T) {
	t.Parallel()
	wire := providertest.Serve(t, providertest.Routes{
		addRoute: {providertest.Status(http.StatusServiceUnavailable, `{"success":false,"error":"floodDetected"}`)},
	})
	var paused time.Duration
	config := wire.Config()
	config.HTTP = pauseRecorder{base: config.HTTP, onPause: func(d time.Duration) { paused = d }}
	c, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	got := c.Submit(t.Context(), providertest.Request())
	providertest.Kind(t, got.Observation, outcome.ObsTransientError)
	if paused != 0 {
		t.Fatalf("paused = %v, want 0 on protected 503", paused)
	}
}

type pauseRecorder struct {
	base    provider.Doer
	onPause func(time.Duration)
}

func (p pauseRecorder) Do(r *http.Request) (*http.Response, error) { return p.base.Do(r) }
func (p pauseRecorder) Pause(d time.Duration)                      { p.onPause(d) }
