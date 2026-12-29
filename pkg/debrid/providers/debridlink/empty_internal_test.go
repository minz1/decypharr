package debridlink

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAnEmptySuccessBodyIsAnError(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	if torrents, err := newCtxProvider(t, server.URL).GetTorrents(t.Context()); err == nil {
		t.Fatalf("torrents = %v, want an error", torrents)
	}
}
