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
		peer      string
		forwarded []string
		tls       bool
		secure    bool
	}{
		"plain HTTP":              {},
		"TLS":                     {tls: true, secure: true},
		"loopback proxy":          {peer: "127.0.0.1:1", forwarded: []string{"https"}, secure: true},
		"IPv6 loopback proxy":     {peer: "[::1]:1", forwarded: []string{"https"}, secure: true},
		"private proxy, any case": {peer: "10.0.0.2:1", forwarded: []string{"HTTPS"}, secure: true},
		"mapped private proxy":    {peer: "[::ffff:192.168.1.2]:1", forwarded: []string{"https"}, secure: true},
		"ULA proxy":               {peer: "[fd00::2]:1", forwarded: []string{"https"}, secure: true},
		"public peer":             {forwarded: []string{"https"}},
		"HTTP proxy":              {peer: "10.0.0.2:1", forwarded: []string{"http"}},
		"two-hop edge HTTPS":      {peer: "10.0.0.2:1", forwarded: []string{"https, http"}, secure: true},
		"nearest hop is HTTPS":    {peer: "10.0.0.2:1", forwarded: []string{"http, https"}, secure: true},
		"two-hop header lines":    {peer: "10.0.0.2:1", forwarded: []string{"https", "http"}, secure: true},
		"two-hop all HTTP":        {peer: "10.0.0.2:1", forwarded: []string{"http, http"}},
	} {
		r := loginRequest("/auth/login")
		if tc.peer != "" {
			r.RemoteAddr = tc.peer
		}
		for _, value := range tc.forwarded {
			r.Header.Add("X-Forwarded-Proto", value)
		}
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

func TestSIDCarriesAPasswordWithSeparators(t *testing.T) {
	t.Parallel()
	for _, password := range []string{"a|b", "|lead", "trail|", "||", ""} {
		user, got, err := extractFromSID("key", createSID("key", "admin", password))
		if err != nil || user != "admin" || got != password {
			t.Errorf("password %q came back as %q, %q, %v", password, user, got, err)
		}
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
