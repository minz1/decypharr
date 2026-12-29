package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/api"
)

func TestOnlyABrowserOnAnotherSiteIsRefused(t *testing.T) {
	t.Parallel()
	const host = "http://decypharr.lan:8282"
	handler := api.RefuseCrossOrigin(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
	)
	for name, test := range map[string]struct {
		method string
		header map[string]string
		want   int
	}{
		"no browser headers": {method: http.MethodPost, want: http.StatusNoContent},
		"a cookie without browser headers": {
			method: http.MethodPost, header: map[string]string{"Cookie": "SID=a"}, want: http.StatusNoContent,
		},
		"the own site": {
			method: http.MethodPost, header: map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": host},
			want: http.StatusNoContent,
		},
		"the own site over http": {
			method: http.MethodPost, header: map[string]string{"Origin": host}, want: http.StatusNoContent,
		},
		"typed by the user": {
			method: http.MethodPost, header: map[string]string{"Sec-Fetch-Site": "none"}, want: http.StatusNoContent,
		},
		"another site": {
			method: http.MethodPost, header: map[string]string{"Sec-Fetch-Site": "cross-site"}, want: http.StatusForbidden,
		},
		"a sibling host": {
			method: http.MethodDelete, header: map[string]string{"Sec-Fetch-Site": "same-site"},
			want: http.StatusForbidden,
		},
		"another origin": {
			method: http.MethodPost, header: map[string]string{"Origin": "http://evil.example"},
			want: http.StatusForbidden,
		},
		"another port": {
			method: http.MethodPost, header: map[string]string{"Origin": "http://decypharr.lan"},
			want: http.StatusForbidden,
		},
		"an opaque origin": {
			method: http.MethodPost, header: map[string]string{"Origin": "null"}, want: http.StatusForbidden,
		},
		"reading from another site": {
			method: http.MethodGet, header: map[string]string{"Sec-Fetch-Site": "cross-site"}, want: http.StatusNoContent,
		},
		"another site with a token": {
			method: http.MethodPost,
			header: map[string]string{"Origin": "http://dash.example", "Authorization": "Bearer a"},
			want:   http.StatusNoContent,
		},
		"another site with a remembered password": {
			method: http.MethodPost,
			header: map[string]string{"Origin": "http://evil.example", "Authorization": "Basic YTpi"},
			want:   http.StatusForbidden,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			request := httptest.NewRequest(test.method, host+"/api/add", nil)
			for key, value := range test.header {
				request.Header.Set(key, value)
			}
			got := httptest.NewRecorder()
			handler.ServeHTTP(got, request)
			if got.Code != test.want {
				t.Errorf("status %d, want %d", got.Code, test.want)
			}
		})
	}
}
