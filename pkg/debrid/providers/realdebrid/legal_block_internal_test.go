package realdebrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

type addFlowCall func(context.Context, *testing.T, *RealDebrid) error

func addFlowCalls() map[string]addFlowCall {
	return map[string]addFlowCall{
		"add magnet": func(ctx context.Context, _ *testing.T, r *RealDebrid) error {
			_, err := r.SubmitMagnet(ctx, &types.Torrent{Magnet: &utils.Magnet{Link: "magnet:?xt=urn:btih:a"}})
			return err
		},
		"add torrent": func(ctx context.Context, _ *testing.T, r *RealDebrid) error {
			_, err := r.SubmitMagnet(ctx, &types.Torrent{Magnet: &utils.Magnet{File: []byte("d4:infoe")}})
			return err
		},
		"select files": func(ctx context.Context, t *testing.T, r *RealDebrid) error {
			var data torrentInfo
			listing := `{"files":[{"id":1,"path":"/Movie.2020.mkv","bytes":1000000000}]}`
			if err := json.Unmarshal([]byte(listing), &data); err != nil {
				t.Error(err)
			}
			return r.selectFiles(ctx, &types.Torrent{ID: "id"}, data)
		},
	}
}

func TestTheAddFlowReportsALegalBlock(t *testing.T) {
	t.Parallel()
	answers := []struct {
		name    string
		status  int
		body    string
		blocked bool
	}{
		{"status 451", http.StatusUnavailableForLegalReasons, "", true},
		{"status 451 with a page", http.StatusUnavailableForLegalReasons, "<html>blocked</html>", true},
		{"error code on 403", http.StatusForbidden, `{"error":"infringing_file","error_code":35}`, true},
		{"error code on 400", http.StatusBadRequest, `{"error":"infringing_file","error_code":35}`, true},
		{"another error code", http.StatusForbidden, `{"error":"permission_denied","error_code":9}`, false},
		{"no body", http.StatusForbidden, "", false},
	}
	for _, answer := range answers {
		for call, run := range addFlowCalls() {
			t.Run(fmt.Sprintf("%s: %s", call, answer.name), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(answer.status)
					_, _ = fmt.Fprint(w, answer.body)
				}))
				defer server.Close()

				err := run(t.Context(), t, testRealDebrid(server.URL))

				if err == nil {
					t.Fatal("a refused request returned no error")
				}
				if got := errors.Is(err, customerror.ErrTorrentBlocked); got != answer.blocked {
					t.Fatalf("blocked = %v, want %v (error %v)", got, answer.blocked, err)
				}
			})
		}
	}
}

func TestALegalBlockDoesNotWaitForItsBody(t *testing.T) {
	t.Parallel()
	for call, run := range addFlowCalls() {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnavailableForLegalReasons)
				_, _ = fmt.Fprint(w, `{"error":`)
				_ = http.NewResponseController(w).Flush()
				<-release
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			t.Cleanup(cancel)

			err := run(ctx, t, testRealDebrid(server.URL))

			if !errors.Is(err, customerror.ErrTorrentBlocked) {
				t.Fatalf("error = %v, want the torrent blocked", err)
			}
			if ctx.Err() != nil {
				t.Fatal("the block was reported only after the stalled body timed out")
			}
		})
	}
}
