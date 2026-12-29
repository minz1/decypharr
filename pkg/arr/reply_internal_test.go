package arr

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadsRefuseMissingAndTruncatedReplies(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, body string
		status     int
		chunked    bool
	}{
		{name: "empty", status: http.StatusOK},
		{name: "empty chunked", status: http.StatusOK, chunked: true},
		{name: "no content", status: http.StatusNoContent},
		{name: "cut inside the array", status: http.StatusOK, body: `[{"id":8},`},
		{name: "cut before the closing bracket", status: http.StatusOK, body: `[{"id":8}`},
		{name: "trailing value", status: http.StatusOK, body: `[] []`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				if test.chunked {
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()

			s := testService(Arr{Host: server.URL, Token: "secret", Type: Radarr})
			if files, err := s.LibraryFiles(t.Context(), "arr"); err == nil {
				t.Fatalf("files = %#v, want an error rather than a short library", files)
			}
		})
	}
}

func TestWritesWithoutAResultAcceptAnEmptyReply(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusOK, http.StatusNoContent} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
		defer server.Close()

		s := testService(Arr{Host: server.URL, Token: "secret", Type: Radarr})
		instance, err := s.instance("arr")
		if err != nil {
			t.Fatal(err)
		}
		resp, err := s.mutate(t.Context(), instance, http.MethodDelete, "api/v3/moviefile/1", nil, nil)
		if err != nil || expectSuccess(resp) != nil {
			t.Fatalf("status %d: resp=%#v err=%v", status, resp, err)
		}
	}
}
