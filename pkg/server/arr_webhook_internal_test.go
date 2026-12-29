package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
)

func webhookProfiles(cfg *config.Config) {
	sonarr := arrProfile("sonarr", "http://sonarr.invalid", "t")
	sonarr.Arr.ImportWebhook = true
	cfg.Profiles = []profile.Profile{sonarr, arrProfile("radarr", "http://radarr.invalid", "t")}
}

func TestArrWebhookAnswers(t *testing.T) {
	t.Parallel()
	svc, _ := testService(t, func(cfg *config.Config) {
		cfg.UseAuth = false
		webhookProfiles(cfg)
	}, librarytest.Item("abc", "Show.S01E01", librarytest.File("show.mkv", 1)))
	srv := testServer(t, svc)
	for _, tc := range []struct {
		arr, body string
		want      int
	}{
		{"sonarr", `{"eventType":"Test"}`, http.StatusOK},
		{"sonarr", `{"eventType":"Download","downloadId":"ABC"}`, http.StatusOK},
		{"sonarr", `{"eventType":"Download","downloadId":"foreign"}`, http.StatusOK},
		{"sonarr", `not json`, http.StatusBadRequest},
		{"radarr", `{"eventType":"Test"}`, http.StatusNotFound},
		{"lidarr", `{"eventType":"Test"}`, http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		srv.router.ServeHTTP(w,
			httptest.NewRequest(http.MethodPost, "/webhooks/arr/"+tc.arr, strings.NewReader(tc.body)))
		if w.Code != tc.want {
			t.Errorf("POST %s %s = %d, want %d", tc.arr, tc.body, w.Code, tc.want)
		}
	}
}

func TestTautulliStartsARepairRun(t *testing.T) {
	t.Parallel()
	svc, store := testService(t, func(cfg *config.Config) { cfg.UseAuth = false },
		librarytest.NZB("one", "One", librarytest.File("a.mkv", 1)))
	s := &Server{service: svc, config: store, logger: zerolog.Nop()}
	for body, want := range map[string]int{
		`{"topic":"tautulli"}`: http.StatusOK, `{"topic":"other"}`: http.StatusBadRequest, `{`: http.StatusBadRequest,
	} {
		w := httptest.NewRecorder()
		s.handleTautulli(w, httptest.NewRequest(http.MethodPost, "/webhooks/tautulli", strings.NewReader(body)))
		if w.Code != want {
			t.Errorf("%s = %d (%s), want %d", body, w.Code, w.Body.String(), want)
		}
	}
	if status := svc.RepairStatus(); status.ActiveRun == nil && status.LastRun == nil {
		t.Fatal("no repair run was started")
	}
}

// Arr webhooks configured from tofu can only send basic auth, so the API token is also accepted as its password.
func TestAPITokenAcceptsBasicAuthPassword(t *testing.T) {
	t.Parallel()
	_, store := testService(t, func(cfg *config.Config) {
		cfg.UseAuth = true
		cfg.Auth = &config.Auth{APIToken: "server-token", TokenOnly: true}
	})
	s := &Server{config: store}
	for name, tc := range map[string]struct {
		set  func(*http.Request)
		want bool
	}{
		"bearer":               {func(r *http.Request) { r.Header.Set("Authorization", "Bearer server-token") }, true},
		"basic with token":     {func(r *http.Request) { r.SetBasicAuth("arr", "server-token") }, true},
		"basic wrong password": {func(r *http.Request) { r.SetBasicAuth("arr", "nope") }, false},
		"none":                 {func(*http.Request) {}, false},
	} {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/arr/sonarr", nil)
		tc.set(r)
		if got := s.isValidAPIToken(r); got != tc.want {
			t.Errorf("%s: isValidAPIToken = %v, want %v", name, got, tc.want)
		}
	}
}

func TestArrWebhookRequiresAuth(t *testing.T) {
	t.Parallel()
	svc, _ := testService(t, func(cfg *config.Config) {
		cfg.UseAuth = true
		cfg.Auth = &config.Auth{APIToken: "server-token", TokenOnly: true}
		webhookProfiles(cfg)
	})
	srv := testServer(t, svc)
	for name, tc := range map[string]struct {
		set  func(*http.Request)
		want int
	}{
		"no credentials":   {func(*http.Request) {}, http.StatusUnauthorized},
		"basic with token": {func(r *http.Request) { r.SetBasicAuth("sonarr", "server-token") }, http.StatusOK},
	} {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/arr/sonarr", strings.NewReader(`{"eventType":"Test"}`))
		tc.set(r)
		w := httptest.NewRecorder()
		srv.router.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: POST = %d, want %d", name, w.Code, tc.want)
		}
	}
}
