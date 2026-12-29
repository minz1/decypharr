package realdebrid

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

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
	calls := map[string]func(*RealDebrid, *testing.T) error{
		"add magnet": func(r *RealDebrid, t *testing.T) error {
			_, err := r.SubmitMagnet(t.Context(), &types.Torrent{Magnet: &utils.Magnet{Link: "magnet:?xt=urn:btih:a"}})
			return err
		},
		"add torrent": func(r *RealDebrid, t *testing.T) error {
			_, err := r.SubmitMagnet(t.Context(), &types.Torrent{Magnet: &utils.Magnet{File: []byte("d4:infoe")}})
			return err
		},
		"select files": func(r *RealDebrid, t *testing.T) error {
			var data torrentInfo
			listing := `{"files":[{"id":1,"path":"/Movie.2020.mkv","bytes":1000000000}]}`
			if err := json.Unmarshal([]byte(listing), &data); err != nil {
				t.Fatal(err)
			}
			return r.selectFiles(t.Context(), &types.Torrent{ID: "id"}, data)
		},
	}
	for _, answer := range answers {
		for call, run := range calls {
			t.Run(fmt.Sprintf("%s: %s", call, answer.name), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(answer.status)
					_, _ = fmt.Fprint(w, answer.body)
				}))
				defer server.Close()

				err := run(testRealDebrid(server.URL), t)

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
