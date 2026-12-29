package debridlink

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func keyedProvider(t *testing.T, handler http.HandlerFunc, downloadKeys ...string) *DebridLink {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	provider, err := New(
		config.Debrid{Name: "debridlink", APIKey: "main", DownloadAPIKeys: downloadKeys},
		nil,
		types.ProviderOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	provider.Host = server.URL
	return provider
}

func TestAFloodOnADownloadKeyPausesThatKeyOnly(t *testing.T) {
	t.Parallel()
	var mainCalls, downloadCalls atomic.Int32
	provider := keyedProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer second" {
			downloadCalls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"success":false,"error":"floodDetected"}`)
			return
		}
		mainCalls.Add(1)
		_, _ = fmt.Fprint(w, `{"success":true,"value":[]}`)
	}, "second")
	download := provider.accountsManager.Current()

	for range 2 {
		_, err := provider.fetchDownloadLinks(t.Context(), download)
		if _, ok := errors.AsType[*request.ThrottledError](err); !ok {
			t.Fatalf("fetchDownloadLinks() error = %v, want ThrottledError", err)
		}
	}
	if downloadCalls.Load() != 1 {
		t.Fatalf("download key calls = %d, the flooded key must pause", downloadCalls.Load())
	}
	if _, err := provider.GetTorrents(t.Context()); err != nil || mainCalls.Load() != 1 {
		t.Fatalf("GetTorrents() error = %v after %d calls, the main key must stay open", err, mainCalls.Load())
	}
}

func TestEveryRateLimitStatusStaysThrottled(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"accessDenied", "badId", "maxTorrent"} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			provider := replying(t, http.StatusTooManyRequests,
				fmt.Sprintf(`{"success":false,"error":%q}`, code), &calls)
			_, err := provider.SubmitMagnet(t.Context(), magnetTorrent())
			if _, ok := errors.AsType[*request.ThrottledError](err); !ok {
				t.Fatalf("SubmitMagnet() error = %v, want ThrottledError", err)
			}
		})
	}
}

func TestASeedboxLinkBelongsToTheMainAccount(t *testing.T) {
	t.Parallel()
	for name, keys := range map[string][]string{
		"main key listed second": {"second", "main"},
		"main key not listed":    {"second"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			provider := keyedProvider(t, func(http.ResponseWriter, *http.Request) {}, keys...)
			file := &types.File{Name: "a.mkv", Link: "https://seedbox.example/a.mkv"}
			link, err := provider.GetDownloadLink(t.Context(), "id", file)
			if err != nil || link.Token != "main" || link.DownloadLink != file.Link {
				t.Fatalf(
					"GetDownloadLink() = token %q link %q, %v; want the main account",
					link.Token,
					link.DownloadLink,
					err,
				)
			}
		})
	}
}
