package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/request"
	debridtypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/library"
)

func newTestDebridClient(t *testing.T, providerName, baseURL string, keys []string) *DebridClient {
	t.Helper()
	throttle := &request.Throttle{}
	client, err := newDebridClient(
		config.Debrid{Name: "acct-" + providerName, Provider: providerName, DownloadAPIKeys: keys},
		request.New(
			zerolog.Nop(),
			nil,
			request.WithHeaders(map[string]string{"Authorization": "Bearer test-token"}),
			request.WithThrottle(throttle),
			request.WithMaxRetries(0),
		),
		nil,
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
		"realdebrid empty 200": {
			provider: realDebrid, status: http.StatusOK, body: "", wantSub: "empty response body",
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
		"premiumize empty 200": {
			provider: premium, status: http.StatusOK, body: "", wantSub: "empty response body",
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

func TestDebridClientEmpty200NotCached(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":9,"username":"fresh","type":"premium","premium":100}`))
	}))
	defer srv.Close()

	client := newTestDebridClient(t, realDebrid, srv.URL, nil)
	if _, err := client.GetProfile(t.Context()); err == nil {
		t.Fatal("first GetProfile() succeeded on empty 200, want error")
	}
	got, err := client.GetProfile(t.Context())
	if err != nil {
		t.Fatalf("second GetProfile() error = %v, want valid profile", err)
	}
	if got.Username != "fresh" || got.ID != 9 {
		t.Fatalf("second GetProfile() = %+v, want username=fresh id=9", got)
	}
}

func TestDebridClientProfileDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1,"username":"leaked"}`))
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/user", http.StatusFound)
	}))
	defer origin.Close()

	client := newTestDebridClient(t, realDebrid, origin.URL, nil)
	if _, err := client.GetProfile(t.Context()); err == nil {
		t.Fatal("GetProfile() succeeded across redirect, want error")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target received %d hits, want 0", targetHits.Load())
	}
}

func TestDebridLinkFloodCooldownProfileAndSpeedTest(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, client *DebridClient){
		"profile": func(t *testing.T, client *DebridClient) {
			t.Helper()
			if _, err := client.GetProfile(t.Context()); err == nil || !strings.Contains(err.Error(), "floodDetected") {
				t.Fatalf("GetProfile() error = %v, want floodDetected", err)
			}
			_, err := client.GetProfile(t.Context())
			if _, ok := errors.AsType[*request.ThrottledError](err); !ok {
				t.Fatalf("second GetProfile() error = %v, want *request.ThrottledError", err)
			}
		},
		"speedtest": func(t *testing.T, client *DebridClient) {
			t.Helper()
			first := client.SpeedTest(t.Context())
			if !strings.Contains(first.Error, "floodDetected") {
				t.Fatalf("first SpeedTest() error = %q, want floodDetected", first.Error)
			}
			second := client.SpeedTest(t.Context())
			if !strings.Contains(second.Error, "rate limit reached") {
				t.Fatalf("second SpeedTest() error = %q, want throttled cooldown error", second.Error)
			}
		},
	}

	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"success":false,"error":"floodDetected"}`))
			}))
			defer srv.Close()

			client := newTestDebridClient(t, debridLink, srv.URL, nil)
			run(t, client)
			if hits.Load() != 1 {
				t.Fatalf("server hit %d times, want 1 (account paused after floodDetected)", hits.Load())
			}
		})
	}
}

func TestPremiumizeProfileRetries504(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"success","customer_id":123,"booster_points":7}`))
	}))
	defer srv.Close()

	svc := &Service{booted: &config.Config{Retries: 1}, logs: logger.Discard()}
	client, err := svc.debridInfo(
		config.Debrid{Name: "pm", Provider: premium, APIKey: "tok"},
		nil,
		&request.Throttle{},
	)
	if err != nil {
		t.Fatalf("debridInfo() error = %v", err)
	}
	client.host = srv.URL
	got, err := client.GetProfile(t.Context())
	if err != nil {
		t.Fatalf("GetProfile() after 504 error = %v", err)
	}
	if got.ID != 123 || hits.Load() != 2 {
		t.Fatalf("GetProfile() = %+v (hits=%d), want ID=123 hits=2", got, hits.Load())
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

func TestMeasureDownloadUsesConfiguredProxy(t *testing.T) {
	t.Parallel()
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.Host != "cdn.example.invalid" || r.URL.Path != "/blob" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(bytes.Repeat([]byte("x"), speedTestBytes))
	}))
	defer proxySrv.Close()

	dlClient := speedTestDownloadClient(nil, nil, proxySrv.URL)
	var res debridtypes.SpeedTestResult
	measureDownload(t.Context(), dlClient, "http://cdn.example.invalid/blob", &res)
	if proxyHits.Load() != 1 {
		t.Fatalf("proxy hit %d times, want 1", proxyHits.Load())
	}
	if res.BytesRead != speedTestBytes || res.SpeedMBps <= 0 {
		t.Fatalf("measureDownload via proxy = bytes=%d speed=%f, want %d bytes",
			res.BytesRead, res.SpeedMBps, speedTestBytes)
	}
}

func TestMeasureDownloadRejectsTruncatedBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(speedTestBytes))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(bytes.Repeat([]byte("z"), 1024))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()

	var res debridtypes.SpeedTestResult
	measureDownload(t.Context(), srv.Client(), srv.URL+"/partial", &res)
	if res.BytesRead != 0 || res.SpeedMBps != 0 {
		t.Fatalf("truncated body recorded bytes=%d speed=%f, want 0", res.BytesRead, res.SpeedMBps)
	}
}

func TestSpeedTestRedirectGuardBlocksPrivateAndStripsReferer(t *testing.T) {
	t.Parallel()

	t.Run("blocks private redirect destination", func(t *testing.T) {
		t.Parallel()
		var privateHits atomic.Int32
		privateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			privateHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("s"), speedTestBytes))
		}))
		defer privateSrv.Close()

		cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, privateSrv.URL+"/secret", http.StatusFound)
		}))
		defer cdnSrv.Close()

		client := &http.Client{
			Transport:     cdnSrv.Client().Transport,
			CheckRedirect: speedTestCheckRedirect,
		}
		var res debridtypes.SpeedTestResult
		measureDownload(t.Context(), client, cdnSrv.URL+"/start", &res)
		if privateHits.Load() != 0 || res.BytesRead != 0 {
			t.Fatalf("private redirect reached target=%d bytes=%d, want 0", privateHits.Load(), res.BytesRead)
		}
	})

	t.Run("strips referer on cross-origin HTTPS redirect", func(t *testing.T) {
		t.Parallel()
		var gotReferer atomic.Value
		destSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotReferer.Store(r.Header.Get("Referer"))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(bytes.Repeat([]byte("b"), speedTestBytes))
		}))
		defer destSrv.Close()

		originSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://cdn2.example/blob", http.StatusFound)
		}))
		defer originSrv.Close()

		pool := x509.NewCertPool()
		pool.AddCert(originSrv.Certificate())
		pool.AddCert(destSrv.Certificate())
		originAddr := originSrv.Listener.Addr().String()
		destAddr := destSrv.Listener.Addr().String()
		dialer := &net.Dialer{}
		tr := &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
				RootCAs:    pool,
				ServerName: "127.0.0.1",
			},
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, _, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				switch host {
				case "cdn1.example":
					return dialer.DialContext(ctx, network, originAddr)
				case "cdn2.example":
					return dialer.DialContext(ctx, network, destAddr)
				default:
					return nil, errors.New("unexpected host: " + host)
				}
			},
		}
		client := &http.Client{Transport: tr, CheckRedirect: speedTestCheckRedirect}
		var res debridtypes.SpeedTestResult
		measureDownload(t.Context(), client, "https://cdn1.example/file?sig=secret-token", &res)
		if res.BytesRead != speedTestBytes {
			t.Fatalf("BytesRead = %d, want %d", res.BytesRead, speedTestBytes)
		}
		if ref, _ := gotReferer.Load().(string); ref != "" {
			t.Fatalf("cross-origin redirect leaked Referer = %q, want empty", ref)
		}
	})

	t.Run("blocks https to http downgrade", func(t *testing.T) {
		t.Parallel()
		prevURL, _ := url.Parse("https://cdn1.example/file")
		nextURL, _ := url.Parse("http://cdn2.example/file")
		err := speedTestCheckRedirect(
			&http.Request{URL: nextURL, Header: make(http.Header)},
			[]*http.Request{{URL: prevURL}},
		)
		if err == nil {
			t.Fatal("speedTestCheckRedirect allowed https->http downgrade, want error")
		}
	})
}

func TestDebridClientAccountStatsDeduplicatesAndUsesLiveStates(t *testing.T) {
	t.Parallel()
	if _, err := newDebridClient(config.Debrid{Name: "x", Provider: "unknown"}, nil, nil); err == nil {
		t.Fatal("newDebridClient(unknown) succeeded, want error")
	}

	client := newTestDebridClient(
		t,
		realDebrid,
		"http://example.invalid",
		[]string{"", "secret-token-one", "secret-token-one", "secret-token-two"},
	)
	got := client.AccountStats()
	if len(got) != 2 {
		t.Fatalf("AccountStats() len = %d, want 2 (deduplicated)", len(got))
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

	live := client.AccountStats(
		library.AccountState{Disabled: true, InUse: false, LinksCount: 0},
		library.AccountState{Disabled: false, InUse: true, LinksCount: 4},
	)
	if disabled, _ := live[0]["disabled"].(bool); !disabled {
		t.Errorf("live[0].disabled = %v, want true", live[0]["disabled"])
	}
	if inUse, _ := live[0]["in_use"].(bool); inUse {
		t.Errorf("live[0].in_use = %v, want false", live[0]["in_use"])
	}
	if inUse, _ := live[1]["in_use"].(bool); !inUse {
		t.Errorf("live[1].in_use = %v, want true", live[1]["in_use"])
	}
	if links, _ := live[1]["links_count"].(int); links != 4 {
		t.Errorf("live[1].links_count = %v, want 4", live[1]["links_count"])
	}
}
