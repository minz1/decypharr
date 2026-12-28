package premiumize

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/debrid/account"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func newAPIProvider(t *testing.T, handler http.Handler) *Premiumize {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	pm := &Premiumize{
		Host:    server.URL,
		client:  request.New(zerolog.Nop(), nil, request.WithMaxRetries(0)),
		config:  config.Debrid{Name: "premiumize"},
		logger:  zerolog.Nop(),
		options: types.ProviderOptions{ValidateFile: func(string, int64) error { return nil }},
	}
	pm.accountsManager = account.NewManager(
		config.Debrid{Name: "premiumize", DownloadAPIKeys: []string{"token"}},
		types.ProviderOptions{Logger: zerolog.Nop()},
		nil,
	)
	return pm
}

func refusing(code string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":"error","message":"refused","code":%q}`, code)
	})
}

func TestRateLimitEnvelopeIsThrottled(t *testing.T) {
	t.Parallel()
	_, err := newAPIProvider(t, refusing("rate_limit_reached")).GetTorrents(t.Context())
	if _, ok := errors.AsType[*request.ThrottledError](err); !ok {
		t.Fatalf("GetTorrents() error = %v, want ThrottledError", err)
	}
}

func TestErrorEnvelopeReachesCallersThatWantNoBody(t *testing.T) {
	t.Parallel()
	err := newAPIProvider(t, refusing("transient_error")).DeleteTorrent(t.Context(), "transfer")
	if !hasCode(err, "transient_error") {
		t.Fatalf("DeleteTorrent() error = %v, a failed delete must not read as success", err)
	}
}

func TestSubmitErrors(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]error{
		"invalid_request":       customerror.ErrReleaseFailed,
		"service_unsupported":   customerror.ErrReleaseFailed,
		"account_limit_reached": customerror.ErrTrafficExceeded,
		"transient_error":       nil,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			_, err := newAPIProvider(t, refusing(code)).SubmitMagnet(
				t.Context(),
				&types.Torrent{Magnet: &utils.Magnet{Link: "magnet:?xt=urn:btih:abc"}},
			)
			switch {
			case err == nil:
				t.Fatal("SubmitMagnet() error = nil")
			case want == nil && errors.Is(err, customerror.ErrReleaseFailed):
				t.Fatalf("SubmitMagnet() error = %v, want a transient error", err)
			case want != nil && !errors.Is(err, want):
				t.Fatalf("SubmitMagnet() error = %v, want %v", err, want)
			}
		})
	}
}

func TestMissingItemIsUnavailable(t *testing.T) {
	t.Parallel()
	pm := newAPIProvider(t, refusing("not_found"))
	if err := pm.CheckFile(t.Context(), "hash", linkScheme+"item"); !errors.Is(err, customerror.ErrHosterUnavailable) {
		t.Fatalf("CheckFile() error = %v", err)
	}
	_, err := pm.GetDownloadLink(t.Context(), "id", &types.File{ID: "item", Link: linkScheme + "item"})
	if !errors.Is(err, customerror.ErrHosterUnavailable) {
		t.Fatalf("GetDownloadLink() error = %v", err)
	}
}

func transferMux(folderLists *atomic.Int32, firstContent string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/transfer/list", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"success","transfers":[`+
			`{"id":"a","name":"A","status":"finished","progress":1,"folder_id":"folder-a"}]}`)
	})
	mux.HandleFunc("GET /api/folder/list", func(w http.ResponseWriter, _ *http.Request) {
		content := `{"id":"item","name":"a.mkv","type":"file","size":10,"link":"https://cdn.example/expiring"}`
		if folderLists.Add(1) == 1 && firstContent != "" {
			content = firstContent
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","content":[%s]}`, content)
	})
	return mux
}

func TestFinishedTransferTreeIsReadOnce(t *testing.T) {
	t.Parallel()
	var folderLists atomic.Int32
	pm := newAPIProvider(t, transferMux(&folderLists, ""))

	for range 3 {
		torrents, err := pm.GetTorrents(t.Context())
		if err != nil {
			t.Fatalf("GetTorrents() error = %v", err)
		}
		file, ok := torrents[0].Files["a.mkv"]
		if !ok || file.Link != linkScheme+"item" {
			t.Fatalf("files = %+v", torrents[0].Files)
		}
		delete(torrents[0].Files, "a.mkv")
	}
	if folderLists.Load() != 1 {
		t.Fatalf("folder lists = %d, want 1", folderLists.Load())
	}
}

func TestPartlyLinkedTreeIsReadAgain(t *testing.T) {
	t.Parallel()
	var folderLists atomic.Int32
	pm := newAPIProvider(t, transferMux(&folderLists,
		`{"id":"item","name":"a.mkv","type":"file","size":10,"link":"https://cdn.example/a"},`+
			`{"id":"late","name":"b.mkv","type":"file","size":10,"link":""}`))

	for range 3 {
		if _, err := pm.GetTorrents(t.Context()); err != nil {
			t.Fatalf("GetTorrents() error = %v", err)
		}
	}
	if folderLists.Load() != 2 {
		t.Fatalf("folder lists = %d, want 2", folderLists.Load())
	}
}
