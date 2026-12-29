package service

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/request"
)

func newTestDebridClient(t *testing.T, providerName, baseURL string, keys []string) *DebridClient {
	t.Helper()
	client, err := newDebridClient(
		config.Debrid{Name: "acct-" + providerName, Provider: providerName, DownloadAPIKeys: keys},
		request.New(
			zerolog.Nop(),
			nil,
			request.WithHeaders(map[string]string{"Authorization": "Bearer test-token"}),
			request.WithMaxRetries(0),
		),
	)
	if err != nil {
		t.Fatalf("newDebridClient(%s) error = %v", providerName, err)
	}
	client.host = baseURL
	return client
}

func TestDebridClientGetProfileAllProviders(t *testing.T) {
	t.Parallel()
	futureUnix := strconv.FormatInt(time.Now().Add(24*time.Hour).Unix(), 10)
	cases := map[string]struct {
		provider string
		wantPath string
		body     string
		wantUser string
		wantType string
		wantID   int64
		wantPts  int
	}{
		"realdebrid": {
			provider: realDebrid,
			wantPath: "/user",
			body: `{"id":42,"username":"rduser","email":"rd@example.com","points":150,` +
				`"type":"premium","premium":3600,"expiration":"2030-01-02T03:04:05Z"}`,
			wantUser: "rduser",
			wantType: planPremium,
			wantID:   42,
			wantPts:  150,
		},
		"alldebrid": {
			provider: allDebrid,
			wantPath: "/user",
			body: `{"status":"success","data":{"user":{"username":"aduser","email":"ad@example.com",` +
				`"isPremium":true,"premiumUntil":1893456000,"fidelityPoints":88}}}`,
			wantUser: "aduser",
			wantType: planPremium,
			wantID:   1,
			wantPts:  88,
		},
		"debridlink": {
			provider: debridLink,
			wantPath: "/account/infos",
			body: `{"success":true,"value":{"username":"dluser","email":"dl@example.com",` +
				`"premiumLeft":7200,"pts":12}}`,
			wantUser: "dluser",
			wantType: planPremium,
			wantID:   1,
			wantPts:  12,
		},
		"premiumize string customer id": {
			provider: premium,
			wantPath: "/api/account/info",
			body: `{"status":"success","customer_id":"987654","premium_until":` + futureUnix +
				`,"booster_points":5}`,
			wantUser: "987654",
			wantType: planPremium,
			wantID:   987654,
			wantPts:  5,
		},
		"torbox pro plan": {
			provider: torBox,
			wantPath: "/api/user/me",
			body: `{"success":true,"data":{"id":7,"plan":2,` +
				`"premium_expires_at":"2030-01-02T03:04:05Z","email":"tb@example.com"}}`,
			wantUser: "tb@example.com",
			wantType: planPro,
			wantID:   7,
			wantPts:  0,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkProfileCase(t, tc.provider, tc.wantPath, tc.body, tc.wantUser, tc.wantType, tc.wantID, tc.wantPts)
		})
	}
}

func checkProfileCase(
	t *testing.T,
	providerName, wantPath, body, wantUser, wantType string,
	wantID int64,
	wantPts int,
) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != wantPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client := newTestDebridClient(t, providerName, srv.URL, nil)
	got, err := client.GetProfile(t.Context())
	if err != nil {
		t.Fatalf("GetProfile() error = %v", err)
	}
	if got.Name != "acct-"+providerName || got.Username != wantUser ||
		got.Type != wantType || got.ID != wantID || got.Points != wantPts {
		t.Fatalf("GetProfile() = %+v, want user=%q type=%q id=%d pts=%d",
			got, wantUser, wantType, wantID, wantPts)
	}
	if _, err = client.GetProfile(t.Context()); err != nil {
		t.Fatalf("second GetProfile() error = %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("profile endpoint hit %d times, want 1 (cached)", hits.Load())
	}
}

func TestDebridClientGetProfileErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		provider string
		status   int
		body     string
		wantSub  string
	}{
		"realdebrid non-2xx": {
			provider: realDebrid, status: http.StatusUnauthorized, body: `{}`, wantSub: "Status: 401",
		},
		"alldebrid api error": {
			provider: allDebrid,
			status:   http.StatusOK,
			body:     `{"status":"error","error":{"message":"bad key"}}`,
			wantSub:  "bad key",
		},
		"debridlink failure": {
			provider: debridLink,
			status:   http.StatusOK,
			body:     `{"success":false,"value":null}`,
			wantSub:  "user info",
		},
		"premiumize api error": {
			provider: premium,
			status:   http.StatusOK,
			body:     `{"status":"error","message":"denied","code":"auth_failed"}`,
			wantSub:  "auth_failed",
		},
		"torbox nil data": {
			provider: torBox,
			status:   http.StatusOK,
			body:     `{"success":true,"data":null}`,
			wantSub:  "user profile",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := newTestDebridClient(t, tc.provider, srv.URL, nil)
			if _, err := client.GetProfile(t.Context()); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("GetProfile() error = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
}

func TestDebridClientSpeedTestAndDownload(t *testing.T) {
	t.Parallel()
	const payloadSize = 2 * speedTestBytes
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/file":
			if r.Header.Get("Range") != "bytes=0-1048575" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(bytes.Repeat([]byte("a"), payloadSize))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := newTestDebridClient(t, realDebrid, srv.URL, nil)
	res := client.SpeedTest(t.Context())
	if res.Error != "" || res.Provider != "acct-realdebrid" {
		t.Fatalf("SpeedTest() = %+v, want no error", res)
	}
	measureDownload(t.Context(), srv.Client(), srv.URL+"/file", &res)
	if res.BytesRead != speedTestBytes || res.SpeedMBps <= 0 {
		t.Fatalf("measureDownload() = bytes=%d speed=%f, want %d bytes", res.BytesRead, res.SpeedMBps, speedTestBytes)
	}

	failClient := newTestDebridClient(t, debridLink, srv.URL, nil)
	failed := failClient.SpeedTest(t.Context())
	if !strings.Contains(failed.Error, "unexpected status: 500") {
		t.Fatalf("SpeedTest() error = %q, want unexpected status 500", failed.Error)
	}
}

func TestDebridClientAccountStatsAndUnsupportedProvider(t *testing.T) {
	t.Parallel()
	if _, err := newDebridClient(config.Debrid{Name: "x", Provider: "unknown"}, nil); err == nil {
		t.Fatal("newDebridClient(unknown) succeeded, want error")
	}

	client := newTestDebridClient(
		t,
		realDebrid,
		"http://example.invalid",
		[]string{"", "secret-token-one", "secret-token-two"},
	)
	got := client.AccountStats()
	if len(got) != 2 {
		t.Fatalf("AccountStats() len = %d, want 2", len(got))
	}
	if inUse, _ := got[0]["in_use"].(bool); !inUse {
		t.Errorf("first account in_use = %v, want true", got[0]["in_use"])
	}
	if order, _ := got[0]["order"].(int); order != 1 {
		t.Errorf("first non-empty account order = %v, want 1", got[0]["order"])
	}
	if inUse, _ := got[1]["in_use"].(bool); inUse {
		t.Errorf("second account in_use = %v, want false", got[1]["in_use"])
	}
	if masked, _ := got[0]["token_masked"].(string); masked == "" || masked == "secret-token-one" {
		t.Errorf("token_masked = %q, want masked value", masked)
	}
	if debrid, _ := got[0]["debrid"].(string); debrid != "acct-realdebrid" {
		t.Errorf("debrid = %q, want acct-realdebrid", debrid)
	}
}
