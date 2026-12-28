package link_test

import (
	"net/http"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/manager/link"
)

func TestClassifyStreamStatusRetriesTransientClientStatuses(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusRequestTimeout, http.StatusMisdirectedRequest, http.StatusTooEarly} {
		if got := link.ClassifyStreamStatus(status, http.Header{}); got.Category != link.CategoryRetryable {
			t.Errorf("ClassifyStreamStatus(%d) = %s, want retryable", status, got.Category)
		}
	}
}

func TestErrorCodeToLinkErrorRefetchesExpiredLinks(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"403", "410"} {
		if err := link.ErrorCodeToLinkError(code); !err.ShouldRefetch() {
			t.Errorf("code %s: category = %v, want refetchable", code, err.Category)
		}
	}
}

func TestErrorCodeToLinkErrorRetriesServerAndUnknownCodes(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"500", "502", "504", "520", "525", "418", "some_new_code"} {
		if err := link.ErrorCodeToLinkError(code); !err.ShouldRetry() {
			t.Errorf("code %s: category = %v, want retryable", code, err.Category)
		}
	}
}
