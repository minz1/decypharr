package qbit

import (
	"crypto/tls"
	"encoding/base64"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/manager/managertest"
)

func loginRequest(target string) *http.Request {
	form := url.Values{"username": {"admin"}, "password": {"secret"}}
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

func TestSIDCookieFlagsFollowTheTransport(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) { cfg.UseAuth = false })
	q := &QBit{manager: mgr, config: store}
	for name, tc := range map[string]struct {
		forwarded string
		tls       bool
		secure    bool
	}{
		"plain HTTP":             {},
		"TLS":                    {tls: true, secure: true},
		"HTTPS proxy":            {forwarded: "https", secure: true},
		"HTTPS proxy, any case":  {forwarded: "HTTPS", secure: true},
		"HTTPS client, two hops": {forwarded: "https, http", secure: true},
		"HTTP proxy":             {forwarded: "http"},
	} {
		r := loginRequest("/auth/login")
		r.Header.Set("X-Forwarded-Proto", tc.forwarded)
		if tc.tls {
			r.TLS = &tls.ConnectionState{}
		}
		w := httptest.NewRecorder()
		q.handleLogin(w, r)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("%s: cookies = %v", name, cookies)
		}
		got := cookies[0]
		if got.Secure != tc.secure || !got.HttpOnly || got.SameSite != http.SameSiteLaxMode || got.Path != "/" {
			t.Errorf("%s: cookie = %+v, want Secure=%t HttpOnly Lax Path=/", name, got, tc.secure)
		}
	}
}

func TestSIDCookieJarKeepsTheSessionOverHTTP(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) {
		cfg.UseAuth = true
		cfg.Auth = &config.Auth{Username: "admin", Password: "unused", APIToken: "secret"}
	})
	server := httptest.NewServer(New(mgr, store, zerolog.Nop()).Routes())
	t.Cleanup(server.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	status := func(request *http.Request) int {
		t.Helper()
		response, doErr := client.Do(request)
		if doErr != nil {
			t.Fatal(doErr)
		}
		if closeErr := response.Body.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		return response.StatusCode
	}
	preferences := func() int {
		t.Helper()
		request, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/app/preferences", nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		return status(request)
	}
	if got := preferences(); got != http.StatusUnauthorized {
		t.Fatalf("before login: status = %d, want 401", got)
	}
	login, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/auth/login",
		strings.NewReader("username=admin&password=secret"))
	if err != nil {
		t.Fatal(err)
	}
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if got := status(login); got != http.StatusOK {
		t.Fatalf("login: status = %d", got)
	}
	if got := preferences(); got != http.StatusOK {
		t.Fatalf("with the jar's SID: status = %d, want 200", got)
	}
}

func TestExtractFromSIDRefusesTampering(t *testing.T) {
	t.Parallel()
	sid := createSID("key", "user", "password")
	if _, _, err := extractFromSID("key", sid); err != nil {
		t.Fatalf("genuine SID refused: %v", err)
	}
	decoded, err := base64.URLEncoding.DecodeString(sid)
	if err != nil {
		t.Fatal(err)
	}
	forged := base64.URLEncoding.EncodeToString([]byte(strings.Replace(string(decoded), "user", "root", 1)))
	if _, _, err = extractFromSID("key", forged); err == nil {
		t.Fatal("a SID with another user was accepted")
	}
	if _, _, err = extractFromSID("other", sid); err == nil {
		t.Fatal("a SID signed with another key was accepted")
	}
}
