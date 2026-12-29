package persisted_test

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/outcome/persisted"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

func TestDecodeVerdictReadsWhatWasWritten(t *testing.T) {
	t.Parallel()
	rejected := outcome.ProviderRejected(outcome.PlacementContext{Provider: "realdebrid"}, "why")
	for want, verdict := range map[string]outcome.ReleaseVerdict{
		"":                  {},
		"articles_missing":  outcome.ArticlesMissing(answertest.Missing(t)),
		"provider_rejected": outcome.VerdictOnRelease(rejected),
	} {
		text, err := verdict.MarshalText()
		if err != nil || string(text) != want {
			t.Errorf("MarshalText(%v) = %q, %v; want %q", verdict, text, err, want)
		}
		if got, decodeErr := persisted.DecodeVerdict(want); decodeErr != nil || got != verdict {
			t.Errorf("DecodeVerdict(%q) = %v, %v; want %v", want, got, decodeErr, verdict)
		}
	}
	for _, text := range []string{"none", "unknown", "ARTICLES_MISSING", " ", "articles_missing "} {
		if got, err := persisted.DecodeVerdict(text); err == nil || got != (outcome.ReleaseVerdict{}) {
			t.Errorf("DecodeVerdict(%q) = %v, %v; want a refusal", text, got, err)
		}
	}
}
