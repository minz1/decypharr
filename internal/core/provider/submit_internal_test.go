package provider

import (
	"context"
	"fmt"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type fakeClient struct {
	Client

	name   string
	calls  int
	seen   SubmitRequest
	submit func(SubmitRequest) SubmitResult
}

func (f *fakeClient) Provider() string { return f.name }

func (f *fakeClient) AccountID() string { return f.name + "-account" }

func (f *fakeClient) Submit(_ context.Context, request SubmitRequest) SubmitResult {
	f.calls++
	f.seen = request.Clone()
	return f.submit(request)
}

func scope(name string) outcome.PlacementContext {
	return outcome.PlacementContext{Provider: name, AccountID: name + "-account"}
}

func answering(name string, build func(outcome.PlacementContext, string) outcome.Observation) *fakeClient {
	return &fakeClient{name: name, submit: func(SubmitRequest) SubmitResult {
		return SubmitResult{Observation: build(scope(name), name+" says no")}
	}}
}

func accepting(name, id string) *fakeClient {
	return &fakeClient{name: name, submit: func(SubmitRequest) SubmitResult {
		placement := scope(name)
		placement.ProviderTorrentID = id
		return SubmitResult{Observation: outcome.Queued(placement, 0), Placement: placement}
	}}
}

func TestSubmitAcrossGivesEveryAttemptItsOwnRequest(t *testing.T) {
	t.Parallel()
	original := SubmitRequest{
		InfoHash: "abc", Magnet: "magnet:?xt=urn:btih:abc", Name: "release", Category: "sonarr",
		TorrentBytes: []byte("torrent"), SelectedFiles: []string{"a.mkv"},
	}
	first := &fakeClient{name: "first"}
	first.submit = func(request SubmitRequest) SubmitResult {
		request.TorrentBytes[0] = 'X'
		request.SelectedFiles[0] = "poisoned"
		request.Name, request.Magnet, request.DownloadUncached = "poisoned", "poisoned", true
		return SubmitResult{Observation: outcome.TransientError(scope("first"), fmt.Sprint(request))}
	}
	second := accepting("second", "7")

	SubmitAcross(t.Context(), original, []Client{first, second})

	for _, got := range []SubmitRequest{second.seen, original} {
		if string(got.TorrentBytes) != "torrent" || got.SelectedFiles[0] != "a.mkv" ||
			got.Name != "release" || got.Magnet != "magnet:?xt=urn:btih:abc" || got.DownloadUncached {
			t.Fatalf("request was contaminated by the first attempt: %+v", got)
		}
	}
}

func TestSubmitAcrossReducesFailures(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		first, second func(outcome.PlacementContext, string) outcome.Observation
		want          outcome.ObservationKind
	}{
		"all rejected":            {outcome.ProviderRejected, outcome.ProviderRejected, outcome.ObsProviderRejected},
		"rejected then transient": {outcome.ProviderRejected, outcome.TransientError, outcome.ObsTransientError},
		"transient then rejected": {outcome.TransientError, outcome.ProviderRejected, outcome.ObsTransientError},
		"rejected then throttled": {outcome.ProviderRejected, outcome.Throttled, outcome.ObsThrottled},
		"throttled then rejected": {outcome.Throttled, outcome.ProviderRejected, outcome.ObsThrottled},
		"rejected then account":   {outcome.ProviderRejected, outcome.AccountError, outcome.ObsAccountError},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			candidates := []Client{answering("first", tc.first), answering("second", tc.second)}
			got := SubmitAcross(t.Context(), SubmitRequest{InfoHash: "abc"}, candidates)
			if got.Observation.Kind() != tc.want || got.Accepted() {
				t.Fatalf("got %v accepted=%v, want %v", got.Observation.Kind(), got.Accepted(), tc.want)
			}
			if len(got.Attempts) != 2 || got.Attempts[1].Provider != "second" ||
				got.Attempts[1].AccountID != "second-account" {
				t.Fatalf("attempts = %+v", got.Attempts)
			}
		})
	}
}

func TestSubmitAcrossStopsAtTheFirstAcceptedPlacement(t *testing.T) {
	t.Parallel()
	refused := answering("first", outcome.ProviderRejected)
	accepted := accepting("second", "7")
	spare := accepting("third", "8")

	got := SubmitAcross(t.Context(), SubmitRequest{InfoHash: "abc"}, []Client{refused, accepted, spare})

	if !got.Accepted() || got.Placement.Provider != "second" || got.Placement.ProviderTorrentID != "7" {
		t.Fatalf("placement = %+v", got.Placement)
	}
	if got.Observation.Kind() != outcome.ObsQueued || spare.calls != 0 || len(got.Attempts) != 2 {
		t.Fatalf("kind=%v spare=%d attempts=%d", got.Observation.Kind(), spare.calls, len(got.Attempts))
	}
}

func TestSubmitAcrossCollectsLeftoversFromRefusedAndAcceptedRuns(t *testing.T) {
	t.Parallel()
	leftover := scope("first")
	leftover.ProviderTorrentID = "41"
	first := &fakeClient{name: "first", submit: func(SubmitRequest) SubmitResult {
		return SubmitResult{Observation: outcome.ProviderRejected(leftover, "not cached"), Leftover: leftover}
	}}
	for name, second := range map[string]*fakeClient{
		"refused":  answering("second", outcome.Throttled),
		"accepted": accepting("second", "7"),
	} {
		got := SubmitAcross(t.Context(), SubmitRequest{InfoHash: "abc"}, []Client{first, second})
		if len(got.Leftovers) != 1 || got.Leftovers[0] != leftover {
			t.Fatalf("%s: leftovers = %+v", name, got.Leftovers)
		}
	}
}

func TestSubmitAcrossNeverRejectsAProviderItDidNotAsk(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := &fakeClient{name: "first", submit: func(SubmitRequest) SubmitResult {
		cancel()
		return SubmitResult{Observation: outcome.ProviderRejected(scope("first"), "dead")}
	}}
	second := answering("second", outcome.ProviderRejected)

	got := SubmitAcross(ctx, SubmitRequest{InfoHash: "abc"}, []Client{first, second})

	if got.Observation.Kind() != outcome.ObsTransientError || second.calls != 0 {
		t.Fatalf("kind=%v calls=%d", got.Observation.Kind(), second.calls)
	}
}

func TestSubmitAcrossWithNoCandidatesConcludesNothing(t *testing.T) {
	t.Parallel()
	got := SubmitAcross(t.Context(), SubmitRequest{InfoHash: "abc"}, nil)
	if got.Observation.Kind() != outcome.ObsInvalid || got.Accepted() {
		t.Fatalf("got %+v", got)
	}
}
