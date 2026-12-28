package debridlink

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func replying(t *testing.T, status int, body string, calls *atomic.Int32) *DebridLink {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	return newCtxProvider(t, server.URL)
}

func magnetTorrent() *types.Torrent {
	return &types.Torrent{Magnet: &utils.Magnet{Link: "magnet:?xt=urn:btih:abc"}}
}

func TestProviderErrorCodesAreTyped(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]error{
		"badId":            customerror.ErrTorrentNotFound,
		"maxTorrent":       customerror.ErrTooManyActiveDownloads,
		"torrentTooBig":    customerror.ErrReleaseFailed,
		"fileNotAvailable": customerror.ErrTorrentBlocked,
		"maxData":          customerror.ErrTrafficExceeded,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			provider := replying(t, http.StatusBadRequest, fmt.Sprintf(`{"success":false,"error":%q}`, code), &calls)
			if _, err := provider.SubmitMagnet(t.Context(), magnetTorrent()); !errors.Is(err, want) {
				t.Fatalf("SubmitMagnet() error = %v, want %v", err, want)
			}
		})
	}
}

func TestAFloodRefusalPausesTheKey(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	provider := replying(t, http.StatusTooManyRequests, `{"success":false,"error":"floodDetected"}`, &calls)
	for range 2 {
		_, err := provider.SubmitMagnet(t.Context(), magnetTorrent())
		if _, ok := errors.AsType[*request.ThrottledError](err); !ok {
			t.Fatalf("SubmitMagnet() error = %v, want ThrottledError", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, the pause must stop the second", calls.Load())
	}
}

func TestASeedingTorrentIsDownloaded(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	provider := replying(t, http.StatusOK,
		`{"success":true,"value":[{"id":"a","status":8,"downloadPercent":100}]}`, &calls)
	got, err := provider.GetTorrent(t.Context(), "a")
	if err != nil || got.Status != types.TorrentStatusDownloaded {
		t.Fatalf("GetTorrent() = %#v, %v", got, err)
	}
}

func TestPremiumLeftCountsSeconds(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	provider := replying(t, http.StatusOK, `{"success":true,"value":{"username":"u","premiumLeft":3600}}`, &calls)
	before := time.Now()
	profile, err := provider.GetProfile(t.Context())
	if err != nil || profile.Type != "premium" || profile.Expiration.Before(before.Add(time.Hour)) {
		t.Fatalf("GetProfile() = %#v, %v, want an hour of premium left", profile, err)
	}
}
