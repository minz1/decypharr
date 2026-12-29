package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func (f compatAuthFixture) from(cookie *http.Cookie, method, path string, header http.Header, form url.Values) int {
	request := httptest.NewRequest(method, "http://decypharr.lan"+f.base+path, strings.NewReader(form.Encode()))
	request.Header = header.Clone()
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		request.AddCookie(cookie)
	}
	return f.serve(request).Code
}

func TestAnotherSiteCannotUseALoggedInBrowser(t *testing.T) {
	t.Parallel()
	f := newCompatAuthFixture(t, "/decypharr/")
	web := loginCookie(t, f.server, `{"password":"`+serverToken+`"}`)
	login := httptest.NewRequest(http.MethodPost, f.base+"/api/v2/auth/login",
		strings.NewReader(url.Values{"username": {f.endpoint}, "password": {sonarrKey}}.Encode()))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	issued := f.serve(login).Result().Cookies()
	if len(issued) != 1 {
		t.Fatalf("the qBittorrent login set %d cookies", len(issued))
	}
	hashes := url.Values{"hashes": {strings.Repeat("a", 40)}}
	for _, target := range []struct {
		cookie       *http.Cookie
		method, path string
		form         url.Values
	}{
		{web, http.MethodPost, "/api/add", nil},
		{web, http.MethodDelete, "/api/torrents/unknown", nil},
		{web, http.MethodPost, "/debug/speedtest", nil},
		{web, http.MethodPost, "/webhooks/arr/unknown", nil},
		{web, http.MethodPost, "/logout", nil},
		{nil, http.MethodPost, "/login", nil},
		{issued[0], http.MethodPost, "/api/v2/torrents/delete", hashes},
		{issued[0], http.MethodPost, "/api/v2/torrents/pause", hashes},
		{issued[0], http.MethodPost, "/api/v2/torrents/createCategory", url.Values{"category": {"sonarr"}}},
	} {
		for name, header := range map[string]http.Header{
			"another origin": {"Origin": {"http://evil.example"}},
			"another site":   {"Sec-Fetch-Site": {"cross-site"}, "Origin": {"http://evil.example"}},
			"a sibling host": {"Sec-Fetch-Site": {"same-site"}},
		} {
			code := f.from(target.cookie, target.method, target.path, header, target.form)
			if code != http.StatusForbidden {
				t.Errorf("%s %s from %s: status %d, want 403", target.method, target.path, name, code)
			}
		}
		for name, header := range map[string]http.Header{
			"the web UI":   {"Sec-Fetch-Site": {"same-origin"}, "Origin": {"http://decypharr.lan"}},
			"a plain page": {"Origin": {"http://decypharr.lan"}},
			"a script":     {},
		} {
			code := f.from(target.cookie, target.method, target.path, header, target.form)
			if code == http.StatusForbidden || target.path != "/login" && code == http.StatusUnauthorized {
				t.Errorf("%s %s from %s: status %d", target.method, target.path, name, code)
			}
		}
	}
	for _, name := range []string{"pause", "stop", "resume", "start", "recheck"} {
		code := f.from(issued[0], http.MethodGet, "/api/v2/torrents/"+name+"?"+hashes.Encode(), http.Header{}, nil)
		if code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: status %d, want 405, since a link can send it", name, code)
		}
	}
}
