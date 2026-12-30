package outcome_test

import (
	"encoding"
	"encoding/json"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

const why = "why"

func named() outcome.PlacementContext {
	return outcome.PlacementContext{
		Provider:          "realdebrid",
		AccountID:         "main",
		ProviderTorrentID: "ABC",
		AddedAt:           time.Unix(1, 0),
	}
}

type constructor struct {
	kind   outcome.ObservationKind
	name   string
	build  func(outcome.PlacementContext) outcome.Observation
	placed bool
	want   float64
	reason string
}

func constructors() []constructor {
	reasoned := func(f func(outcome.PlacementContext, string) outcome.Observation) func(
		outcome.PlacementContext) outcome.Observation {
		return func(p outcome.PlacementContext) outcome.Observation { return f(p, why) }
	}
	return []constructor{
		{outcome.ObsQueued, "queued", func(p outcome.PlacementContext) outcome.Observation {
			return outcome.Queued(p, 0.25)
		}, true, 0.25, ""},
		{outcome.ObsDownloading, "downloading", func(p outcome.PlacementContext) outcome.Observation {
			return outcome.Downloading(p, 0.5)
		}, true, 0.5, ""},
		{outcome.ObsFinalizingNoLinks, "finalizing_no_links", outcome.FinalizingNoLinks, true, 1, ""},
		{outcome.ObsReady, "ready", outcome.Ready, true, 1, ""},
		{outcome.ObsNotYetVisible, "not_yet_visible", reasoned(outcome.NotYetVisible), true, 0, why},
		{outcome.ObsConfirmedAbsent, "confirmed_absent", reasoned(outcome.ConfirmedAbsent), true, 0, why},
		{outcome.ObsProviderRejected, "provider_rejected", reasoned(outcome.ProviderRejected), false, 0, why},
		{outcome.ObsThrottled, "throttled", reasoned(outcome.Throttled), false, 0, why},
		{outcome.ObsTransientError, "transient_error", reasoned(outcome.TransientError), false, 0, why},
		{outcome.ObsAccountError, "account_error", reasoned(outcome.AccountError), false, 0, why},
	}
}

func TestObservationConstructors(t *testing.T) {
	t.Parallel()
	seen := []outcome.ObservationKind{outcome.ObsInvalid}
	for _, tc := range constructors() {
		if slices.Contains(seen, tc.kind) {
			t.Errorf("kind %v repeated", tc.kind)
		}
		seen = append(seen, tc.kind)
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.build(named())
			if got.Kind() != tc.kind || got.String() != tc.name {
				t.Errorf("kind = %v (%q), want %q", got.Kind(), got.String(), tc.name)
			}
			if got.Placement() != named() || got.Progress() != tc.want || got.Reason() != tc.reason {
				t.Errorf("got %+v, want placement %+v, progress %v, reason %q", got, named(), tc.want, tc.reason)
			}
		})
	}
}

func TestObservationOfAnUnnamedPlacementIsInvalid(t *testing.T) {
	t.Parallel()
	for _, tc := range constructors() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.build(
				outcome.PlacementContext{AccountID: "main", ProviderTorrentID: "ABC"},
			); got != (outcome.Observation{}) {
				t.Errorf("without a provider = %+v, want the zero value", got)
			}
			want := tc.kind
			if tc.placed {
				want = outcome.ObsInvalid
			}
			for _, p := range []outcome.PlacementContext{
				{Provider: "realdebrid", AccountID: "main"},
				{Provider: "realdebrid", AccountID: "main", ProviderTorrentID: "0"},
				{Provider: "realdebrid", ProviderTorrentID: "ABC"},
			} {
				if got := tc.build(p); got.Kind() != want {
					t.Errorf("with %+v = %v, want %v", p, got.Kind(), want)
				}
			}
		})
	}
}

func TestProgressOutsideTheFractionIsInvalid(t *testing.T) {
	t.Parallel()
	for name, build := range map[string]func(outcome.PlacementContext, float64) outcome.Observation{
		"queued": outcome.Queued, "downloading": outcome.Downloading,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, progress := range []float64{-0.01, 1.01, 50, math.NaN(), math.Inf(1), math.Inf(-1)} {
				if got := build(named(), progress); got != (outcome.Observation{}) {
					t.Errorf("progress %v = %+v, want the zero value", progress, got)
				}
			}
			for _, progress := range []float64{0, 1} {
				if got := build(named(), progress); got.Kind() == outcome.ObsInvalid || got.Progress() != progress {
					t.Errorf("progress %v = %+v, want it kept", progress, got)
				}
			}
		})
	}
}

func TestOnlyAProviderRejectionCondemnsTheRelease(t *testing.T) {
	t.Parallel()
	if got := outcome.VerdictOnRelease(outcome.Observation{}); got != (outcome.ReleaseVerdict{}) {
		t.Errorf("verdict on the zero observation = %v, want none", got)
	}
	for _, tc := range constructors() {
		want := outcome.VerdictNone
		if tc.kind == outcome.ObsProviderRejected {
			want = outcome.VerdictProviderRejected
		}
		if got := outcome.VerdictOnRelease(tc.build(named())); got.Kind() != want {
			t.Errorf("verdict on %s = %v, want %v", tc.name, got, want)
		}
	}
}

func TestReleaseVerdictNames(t *testing.T) {
	t.Parallel()
	rejected := outcome.VerdictOnRelease(outcome.ProviderRejected(named(), why))
	content := outcome.ContentRejected(gate.Rejected(why))
	for want, got := range map[string]outcome.ReleaseVerdict{
		"none":              {},
		"articles_missing":  outcome.ArticlesMissing(answertest.Missing(t)),
		"provider_rejected": rejected,
		"content_rejected":  content,
	} {
		if got.String() != want {
			t.Errorf("verdict = %q, want %q", got, want)
		}
	}
}

func TestZeroValuesFailClosed(t *testing.T) {
	t.Parallel()
	var observation outcome.Observation
	if observation.Kind() != outcome.ObsInvalid || observation.String() != "invalid" {
		t.Errorf("zero observation = %v", observation)
	}
	if observation.Placement().Named() {
		t.Error("the zero observation names a placement")
	}
	var verdict outcome.ReleaseVerdict
	if verdict.Kind() != outcome.VerdictNone {
		t.Errorf("zero verdict = %v", verdict)
	}
}

func TestOnlyAMissingAnswerCondemnsTheArticles(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]nntp.Answer{
		"none": {}, "failed": nntp.Failed(), "found": nntp.Found(),
		"not found": answertest.NotFound(t), "corrupt": answertest.Corrupt(t),
	} {
		if got := outcome.ArticlesMissing(answer); got != (outcome.ReleaseVerdict{}) {
			t.Errorf("verdict on a %s answer = %v, want none", name, got)
		}
	}
	if got := outcome.ArticlesMissing(answertest.Missing(t)); got.Kind() != outcome.VerdictArticlesMissing {
		t.Errorf("verdict on a missing answer = %v, want articles_missing", got)
	}
}

func TestOnlyARejectedGateCondemnsTheContent(t *testing.T) {
	t.Parallel()
	for name, result := range map[string]gate.Result{
		"invalid":          {},
		"pass":             gate.Pass(),
		"fault":            gate.Fault(why),
		"incomplete":       gate.Incomplete(why),
		"articles_missing": gate.ArticlesMissing(answertest.Missing(t), why),
	} {
		if got := outcome.ContentRejected(result); got != (outcome.ReleaseVerdict{}) {
			t.Errorf("verdict on a %s gate = %v, want none", name, got)
		}
	}
	if got := outcome.ContentRejected(gate.Rejected(why)); got.Kind() != outcome.VerdictContentRejected {
		t.Errorf("verdict on a rejected gate = %v, want content_rejected", got)
	}
}

func TestAReleaseVerdictIsWrittenButNeverDecoded(t *testing.T) {
	t.Parallel()
	for want, verdict := range map[string]outcome.ReleaseVerdict{
		`""`:                  {},
		`"articles_missing"`:  outcome.ArticlesMissing(answertest.Missing(t)),
		`"provider_rejected"`: outcome.VerdictOnRelease(outcome.ProviderRejected(named(), why)),
		`"content_rejected"`:  outcome.ContentRejected(gate.Rejected(why)),
	} {
		text, err := json.Marshal(verdict)
		if err != nil || string(text) != want {
			t.Errorf("Marshal(%v) = %s, %v; want %s", verdict, text, err, want)
		}
	}
	for _, text := range []string{
		`"articles_missing"`, `"provider_rejected"`, `"content_rejected"`, `{"kind":1}`, `{"Kind":2}`, `1`,
	} {
		var got struct {
			Verdict outcome.ReleaseVerdict `json:"verdict"`
		}
		if err := json.Unmarshal([]byte(`{"verdict":`+text+`}`), &got); got.Verdict != (outcome.ReleaseVerdict{}) {
			t.Errorf("Unmarshal(%s) made the verdict %v, %v", text, got.Verdict, err)
		}
	}
	var verdict any = new(outcome.ReleaseVerdict)
	if _, ok := verdict.(encoding.TextUnmarshaler); ok {
		t.Error("a release verdict can be read from text")
	}
	if _, ok := verdict.(json.Unmarshaler); ok {
		t.Error("a release verdict can be read from JSON")
	}
}
