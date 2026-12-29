package link_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/request"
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

func TestThrottledErrorsKeepTheirWait(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("get link: %w", &request.ThrottledError{RetryAfter: 5 * time.Minute})
	got := link.ClassifyTransportError(err)
	if !got.ShouldBackoff() || got.RetryAfter != 5*time.Minute {
		t.Fatalf("classified as %v with wait %s", got.Category, got.RetryAfter)
	}
	if code := link.ErrorCodeToLinkError("429"); !code.ShouldBackoff() {
		t.Fatalf("429 category = %v, want throttled", code.Category)
	}
}

func TestAHugeRetryAfterNeverWrapsNegative(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"9223372037", "99999999999999999999"} {
		header := http.Header{}
		header.Set("Retry-After", value)
		if got := link.ClassifyStreamStatus(http.StatusTooManyRequests, header); got.RetryAfter < time.Hour {
			t.Errorf("Retry-After %s: wait = %s, want a saturated wait", value, got.RetryAfter)
		}
	}
}
