package torbox

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func submitTorbox(t *testing.T, cached bool, create http.HandlerFunc) *Torbox {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/torrents/checkcached", func(w http.ResponseWriter, _ *http.Request) {
		size := 0
		if cached {
			size = 100
		}
		_, _ = fmt.Fprintf(w, `{"success":true,"data":{"abc":{"size":%d}}}`, size)
	})
	mux.HandleFunc("POST /api/torrents/createtorrent", create)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return testTorbox(server.URL)
}

func magnetTorrent() *types.Torrent {
	return &types.Torrent{InfoHash: "abc", Name: "release", Magnet: &utils.Magnet{Link: "magnet:?xt=urn:btih:abc"}}
}

func TestSubmitMagnetRefusalVerdicts(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]error{
		"ACTIVE_LIMIT":       customerror.ErrTooManyActiveDownloads,
		"DOWNLOAD_TOO_LARGE": customerror.ErrReleaseFailed,
		"BOZO_TORRENT":       customerror.ErrReleaseFailed,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			provider := submitTorbox(t, true, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"success":false,"error":%q,"detail":"no","data":null}`, code)
			})
			if _, err := provider.SubmitMagnet(t.Context(), magnetTorrent()); !errors.Is(err, want) {
				t.Fatalf("SubmitMagnet() error = %v, want %v", err, want)
			}
		})
	}
}

func TestSubmitMagnetSkipsTheAddOfAnUncachedRelease(t *testing.T) {
	t.Parallel()
	var creates atomic.Int32
	provider := submitTorbox(t, false, func(http.ResponseWriter, *http.Request) { creates.Add(1) })
	_, err := provider.SubmitMagnet(t.Context(), magnetTorrent())
	if !errors.Is(err, customerror.ErrTorrentNotCached) || creates.Load() != 0 {
		t.Fatalf("SubmitMagnet() error = %v after %d adds, want not cached and no add", err, creates.Load())
	}
}

func TestARateLimitedAddPausesAddsOnly(t *testing.T) {
	t.Parallel()
	var creates atomic.Int32
	provider := submitTorbox(t, true, func(w http.ResponseWriter, _ *http.Request) {
		creates.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	})
	for range 2 {
		_, err := provider.SubmitMagnet(t.Context(), magnetTorrent())
		if _, ok := errors.AsType[*request.ThrottledError](err); !ok {
			t.Fatalf("SubmitMagnet() error = %v, want ThrottledError", err)
		}
	}
	if creates.Load() != 1 {
		t.Fatalf("adds = %d, the pause must stop the second", creates.Load())
	}
	if _, err := provider.IsAvailable(t.Context(), []string{"abc"}); err != nil {
		t.Fatalf("IsAvailable() error = %v, the add pause must not stop reads", err)
	}
}

func TestSubmitMagnetUploadsTheTorrentFile(t *testing.T) {
	t.Parallel()
	provider := submitTorbox(t, true, func(w http.ResponseWriter, r *http.Request) {
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer file.Close()
		body, err := io.ReadAll(file)
		if err != nil || string(body) != "d4:infoe" || header.Filename != "release.torrent" {
			t.Errorf("upload %q = %q, %v", header.Filename, body, err)
		}
		if r.FormValue("add_only_if_cached") != queryTrue || r.FormValue("magnet") != "" {
			t.Errorf("form = %v", r.MultipartForm.Value)
		}
		_, _ = fmt.Fprint(w, `{"success":true,"data":{"torrent_id":17,"hash":"abc"}}`)
	})
	torrent := magnetTorrent()
	torrent.Magnet = &utils.Magnet{Name: "release", File: []byte("d4:infoe")}
	added, err := provider.SubmitMagnet(t.Context(), torrent)
	if err != nil || added.ID != "17" {
		t.Fatalf("SubmitMagnet() = %#v, %v", added, err)
	}
}

func TestOnlyDocumentedFailuresAreErrorStatuses(t *testing.T) {
	t.Parallel()
	for state, want := range map[string]types.TorrentStatus{
		"failed":             types.TorrentStatusError,
		"Missing":            types.TorrentStatusError,
		"reported missing":   types.TorrentStatusError,
		"checking":           types.TorrentStatusDownloading,
		"stalled (no seeds)": types.TorrentStatusDownloading,
		"future_state":       types.TorrentStatusDownloading,
		"uploading":          types.TorrentStatusDownloaded,
	} {
		if got := testTorbox("").getTorboxStatus(state, false); got != want {
			t.Errorf("state %q = %s, want %s", state, got, want)
		}
	}
}
