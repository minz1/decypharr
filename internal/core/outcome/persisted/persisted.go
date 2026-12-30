package persisted

import (
	"fmt"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/outcome/internal/sealed"
)

func DecodeVerdict(text string) (outcome.ReleaseVerdict, error) {
	for _, kind := range []outcome.VerdictKind{
		outcome.VerdictNone, outcome.VerdictArticlesMissing, outcome.VerdictProviderRejected,
		outcome.VerdictContentRejected,
	} {
		known := sealed.NewVerdict(kind)
		if name, err := known.MarshalText(); err == nil && string(name) == text {
			return known, nil
		}
	}
	return outcome.ReleaseVerdict{}, fmt.Errorf("unknown release verdict %q", text)
}
