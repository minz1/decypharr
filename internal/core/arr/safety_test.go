package arr_test

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

type wrapper struct{ client *http.Client }

func (w wrapper) Do(r *http.Request) (*http.Response, error) { return w.client.Do(r) }

type embedding struct{ *http.Client }

func TestNewClientRefusesADoerThatMayFollowRedirects(t *testing.T) {
	t.Parallel()
	for name, doer := range map[string]arr.Doer{
		"a wrapper": wrapper{&http.Client{}}, "an embedded client": embedding{&http.Client{}},
	} {
		if _, err := arr.NewClient(arr.Config{
			Name: "sonarr", Host: "http://sonarr:8989", APIKey: apiKey, HTTP: doer, Logger: zerolog.Nop(),
		}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestTheKeyNeverReachesARedirectTarget(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		elsewhere := serve(t, nil)
		moved := reply{status: code, location: elsewhere.server.URL + "/stolen"}
		wire := serve(t, map[string]reply{
			"DELETE /api/v3/moviefile/3": moved, "POST /api/v3/command": moved,
			"POST /api/v3/history/failed/4": moved, "GET /api/v3/history": history(record(4, "grabbed")),
		})
		client := wire.client(t, profile.ArrRadarr)
		expectKind(t, client.DeleteEpisodeFile(t.Context(), 3), arr.Retryable)
		expectKind(t, client.RefreshMonitoredDownloads(t.Context()), arr.Retryable)
		expectKind(t, client.FailGrab(t.Context(), failRequest()), arr.Retryable)
		if got := elsewhere.requests(); len(got) != 0 {
			t.Errorf("HTTP %d reached the redirect target: %+v", code, got)
		}
	}
}

func TestFailGrabConfirmsBetweenTheLookupAndThePost(t *testing.T) {
	t.Parallel()
	wire := serve(t, map[string]reply{"GET /api/v3/history": history(record(4, "grabbed"))})
	request := failRequest()
	var asked []string
	request.Confirm = func(context.Context) arr.DeliveryResult {
		asked = wire.routesSeen()
		return arr.DeliveryResult{Kind: arr.Withdrawn, Reason: "retried"}
	}
	expectKind(t, wire.client(t, profile.ArrSonarr).FailGrab(t.Context(), request), arr.Withdrawn)
	want := []string{"GET /api/v3/history"}
	if got := wire.routesSeen(); !slices.Equal(asked, want) || !slices.Equal(got, want) {
		t.Errorf("confirmed after %q, requests %q", asked, got)
	}
}
