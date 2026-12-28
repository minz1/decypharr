package alldebrid

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/utils"
	debridTypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func TestAnUploadRefusalIsTypedPerMagnet(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]error{
		"MAGNET_TOO_MANY_ACTIVE": customerror.ErrTooManyActiveDownloads,
		"MAGNET_INVALID_URI":     customerror.ErrReleaseFailed,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/magnet/upload" || r.FormValue("magnets[]") == "" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"error":{"code":%q,"message":"no"}}]}}`, code)
			}))
			t.Cleanup(server.Close)
			torrent := &debridTypes.Torrent{Magnet: &utils.Magnet{Link: "magnet:?xt=urn:btih:abc"}}
			if _, err := testAllDebrid(server.URL).SubmitMagnet(t.Context(), torrent); !errors.Is(err, want) {
				t.Fatalf("SubmitMagnet() error = %v, want %v", err, want)
			}
		})
	}
}

func TestOnlyADeadLinkIsUnavailable(t *testing.T) {
	t.Parallel()
	for code, dead := range map[string]bool{"LINK_DOWN": true, "LINK_IS_MISSING": true, "LINK_HOST_UNAVAILABLE": false} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"status":"success","data":{"infos":[{"error":{"code":%q,"message":"no"}}]}}`, code)
			}))
			t.Cleanup(server.Close)
			ad := testAllDebrid(server.URL)
			ad.repairClient = ad.client
			err := ad.CheckFile(t.Context(), "", "https://alldebrid.example/f")
			if err == nil || errors.Is(err, customerror.ErrHosterUnavailable) != dead {
				t.Fatalf("CheckFile() error = %v, want dead = %t", err, dead)
			}
		})
	}
}
