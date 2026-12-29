package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const (
	sonarrKey   = "arr-token"
	serverToken = "server-token"
	otherArr    = "http://other.invalid"
	otherKey    = "other-token"
)

type compatAuthFixture struct {
	server   *Server
	base     string
	endpoint string
	probes   *atomic.Int64
}

func newCompatAuthFixture(t *testing.T, urlBase string) compatAuthFixture {
	t.Helper()
	probes := &atomic.Int64{}
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		probes.Add(1)
		_, _ = w.Write([]byte(`{"appName":"Sonarr"}`))
	}))
	t.Cleanup(endpoint.Close)
	svc, _ := testService(t, func(cfg *config.Config) {
		cfg.UseAuth = true
		cfg.URLBase = urlBase
		cfg.Auth = &config.Auth{APIToken: serverToken, TokenOnly: true}
		cfg.Profiles = []profile.Profile{
			arrProfile("sonarr", endpoint.URL, sonarrKey), arrProfile("radarr", otherArr, otherKey),
		}
	})
	return compatAuthFixture{
		server: testServer(t, svc), base: strings.TrimSuffix(urlBase, "/"), endpoint: endpoint.URL, probes: probes,
	}
}

func (f compatAuthFixture) serve(req *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	f.server.router.ServeHTTP(response, req)
	return response
}

func (f compatAuthFixture) request(protocol, category, username, password string) *http.Request {
	query := url.Values{"category": {category}}
	path := f.base + "/api/v2/torrents/categories"
	if protocol == "sabnzbd" {
		path = f.base + "/sabnzbd/api"
		query.Set("mode", "queue")
		query.Set("ma_username", username)
		query.Set("ma_password", password)
		query.Set("apikey", "legacy-placeholder")
	}
	req := httptest.NewRequest(http.MethodGet, path+"?"+query.Encode(), nil)
	if protocol == "qbit" {
		req.SetBasicAuth(username, password)
	}
	return req
}

func TestCompatibilityAPIsAuthenticateWithoutProbing(t *testing.T) {
	t.Parallel()
	f := newCompatAuthFixture(t, "/")
	for _, protocol := range []string{"qbit", "sabnzbd"} {
		for _, tc := range []struct {
			name, category, username, password string
			want                               int
		}{
			{"unknown category", "unknown", f.endpoint, sonarrKey, http.StatusUnauthorized},
			{"wrong key", "sonarr", f.endpoint, "wrong", http.StatusUnauthorized},
			{"wrong host", "sonarr", "http://untrusted.invalid", sonarrKey, http.StatusUnauthorized},
			{"category of another arr", "sonarr", otherArr, otherKey, http.StatusUnauthorized},
			{"arr credentials", "sonarr", f.endpoint, sonarrKey, http.StatusOK},
			{"arr credentials without a category", "", f.endpoint, sonarrKey, http.StatusOK},
			{"other arr credentials", "radarr", otherArr, otherKey, http.StatusOK},
			{"server token", "sonarr", "client", serverToken, http.StatusOK},
			{"no credentials", "sonarr", "", "", http.StatusUnauthorized},
		} {
			if got := f.serve(f.request(protocol, tc.category, tc.username, tc.password)); got.Code != tc.want {
				t.Errorf("%s, %s: status = %d, want %d: %s", protocol, tc.name, got.Code, tc.want, got.Body.String())
			}
		}
	}
	if got := f.probes.Load(); got != 0 {
		t.Fatalf("authentication sent %d probe requests", got)
	}
}

func TestConfigAPINeverExposesTheSessionSecret(t *testing.T) {
	t.Parallel()
	f := newCompatAuthFixture(t, "/")
	response := httptest.NewRecorder()
	f.server.handleGetConfig(response, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	var public map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &public); err != nil {
		t.Fatal(err)
	}
	if _, exposed := public["session_secret"]; exposed {
		t.Fatal("the config API exposed the session signing key")
	}
}

func TestQBitLoginCookieWorksUnderAnyURLBase(t *testing.T) {
	t.Parallel()
	for _, base := range []string{"/", "/decypharr/"} {
		f := newCompatAuthFixture(t, base)
		for _, credentials := range [][2]string{{f.endpoint, sonarrKey}, {otherArr, otherKey}, {"client", serverToken}} {
			form := url.Values{"username": {credentials[0]}, "password": {credentials[1]}}
			loginReq := httptest.NewRequest(
				http.MethodPost,
				f.base+"/api/v2/auth/login",
				strings.NewReader(form.Encode()),
			)
			loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			login := f.serve(loginReq)
			if login.Code != http.StatusOK || login.Body.String() != "Ok." {
				t.Fatalf("login status = %d: %s", login.Code, login.Body.String())
			}
			cookies := login.Result().Cookies()
			if len(cookies) != 1 || cookies[0].Name != "SID" {
				t.Fatalf("login cookies = %v, want SID", cookies)
			}
			for _, path := range []string{"/app/preferences", "/torrents/categories"} {
				req := httptest.NewRequest(http.MethodGet, f.base+"/api/v2"+path, nil)
				req.AddCookie(cookies[0])
				if response := f.serve(req); response.Code != http.StatusOK {
					t.Fatalf("%s status = %d: %s", path, response.Code, response.Body.String())
				}
			}
		}
	}
}

func TestQBitBearerToken(t *testing.T) {
	t.Parallel()
	f := newCompatAuthFixture(t, "/")
	for token, want := range map[string]int{
		serverToken: http.StatusOK, "wrong": http.StatusUnauthorized, "": http.StatusUnauthorized,
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v2/app/preferences", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if response := f.serve(req); response.Code != want {
			t.Fatalf("token %q: status = %d, want %d", token, response.Code, want)
		}
	}
}

func TestSABnzbdAPIKey(t *testing.T) {
	t.Parallel()
	for _, base := range []string{"/", "/decypharr/"} {
		f := newCompatAuthFixture(t, base)
		for token, want := range map[string]int{
			serverToken: http.StatusOK, "wrong": http.StatusUnauthorized, "": http.StatusUnauthorized,
		} {
			values := url.Values{"mode": {"queue"}, "apikey": {token}}
			for _, path := range []string{f.base + "/sabnzbd/api", f.base + "/sabnzbd/api/"} {
				post := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
				post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				for _, req := range []*http.Request{
					httptest.NewRequest(http.MethodGet, path+"?"+values.Encode(), nil), post,
				} {
					if response := f.serve(req); response.Code != want {
						t.Fatalf("%s %s token %q: status = %d, want %d", req.Method, path, token, response.Code, want)
					}
				}
			}
		}
	}
}
