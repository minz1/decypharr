package realdebrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/ratelimit"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
	"github.com/sirrobot01/decypharr/pkg/debrid/account"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func TestRarHeaderReadsObeyTheSharedSpeedCap(t *testing.T) {
	t.Parallel()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/file" {
			http.ServeContent(w, r, "file.rar", time.Time{}, bytes.NewReader(make([]byte, 1<<20)))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"filename":"file.rar","link":"l","download":%q}`, server.URL+"/file")
	}))
	t.Cleanup(server.Close)

	provider := testRealDebrid(server.URL)
	provider.options.Bandwidth = bandwidth.New(1)
	provider.config.UnpackRar = true
	provider.rarSemaphore = make(chan struct{}, 1)
	accounts := provider.config
	accounts.DownloadAPIKeys = []string{"key"}
	provider.accountsManager = account.NewManager(accounts, provider.options, ratelimit.NewUnlimited())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	_, err := provider.handleRarArchive(ctx, &types.Torrent{ID: "id", Name: "name"},
		torrentInfo{Links: []string{"l"}}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unpack = %v, want the header reads held back by the speed cap", err)
	}
}
