package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/sessions"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

const signOutForm = `action="/logout"`

func signedInServer(t *testing.T) (*Server, *http.Cookie) {
	t.Helper()
	store := servicetest.Config(t, func(cfg *config.Config) { cfg.UseAuth = true })
	body := storeInitialCredentials(t, store.Get(), "password")
	s := newTestServer(t, store)
	s.cookie = sessions.NewCookieStore([]byte(store.Get().SecretKey()))
	return s, loginCookie(t, s, body)
}

func TestSignOutIsOfferedOnlyToASignedInBrowser(t *testing.T) {
	t.Parallel()
	s, cookie := signedInServer(t)
	for _, tc := range []struct {
		name, path string
		handler    http.HandlerFunc
		cookie     *http.Cookie
		want       bool
	}{
		{name: "login, signed out", path: "/login", handler: s.LoginHandler},
		{name: "queues, API token only", path: "/", handler: s.IndexHandler},
		{name: "queues, signed in", path: "/", handler: s.IndexHandler, cookie: cookie, want: true},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.cookie != nil {
			req.AddCookie(tc.cookie)
		}
		w := httptest.NewRecorder()
		tc.handler(w, req)
		if got := strings.Contains(w.Body.String(), signOutForm); w.Code != http.StatusOK || got != tc.want {
			t.Errorf("%s: status %d, sign-out form = %t, want %t", tc.name, w.Code, got, tc.want)
		}
	}
}

func TestRegisterPageOffersNoSignOut(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, servicetest.Config(t, nil))
	w := httptest.NewRecorder()
	s.RegisterHandler(w, httptest.NewRequest(http.MethodGet, "/register", nil))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), signOutForm) {
		t.Fatalf("register: status %d, body offers sign out", w.Code)
	}
}

func TestLogoutRefusesAnotherOrigin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{name: "no browser headers", want: http.StatusSeeOther},
		{name: "same origin", headers: map[string]string{
			"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin",
		}, want: http.StatusSeeOther},
		{name: "origin only", headers: map[string]string{"Origin": "https://example.com"}, want: http.StatusSeeOther},
		{name: "referer only", headers: map[string]string{"Referer": "http://example.com/x"}, want: http.StatusSeeOther},
		{name: "cross origin", headers: map[string]string{"Origin": "http://evil.test"}, want: http.StatusForbidden},
		{name: "sibling host", headers: map[string]string{"Origin": "http://a.example.com"}, want: http.StatusForbidden},
		{name: "other port", headers: map[string]string{"Origin": "http://example.com:81"}, want: http.StatusForbidden},
		{name: "opaque origin", headers: map[string]string{"Origin": "null"}, want: http.StatusForbidden},
		{name: "cross-site referer", headers: map[string]string{"Referer": "http://evil.test/"}, want: http.StatusForbidden},
		{name: "same site", headers: map[string]string{"Sec-Fetch-Site": "same-site"}, want: http.StatusForbidden},
		{name: "cross site", headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, want: http.StatusForbidden},
		{name: "same-origin claim, foreign origin", headers: map[string]string{
			"Origin": "http://evil.test", "Sec-Fetch-Site": "same-origin",
		}, want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, cookie := signedInServer(t)
			req := httptest.NewRequest(http.MethodPost, "http://example.com/logout", nil)
			req.AddCookie(cookie)
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}
			w := httptest.NewRecorder()
			s.LogoutHandler(w, req)
			if w.Code != tc.want {
				t.Fatalf("logout = %d, want %d", w.Code, tc.want)
			}
			if tc.want == http.StatusForbidden && len(w.Result().Cookies()) != 0 {
				t.Fatal("a refused logout touched the session cookie")
			}
		})
	}
}
