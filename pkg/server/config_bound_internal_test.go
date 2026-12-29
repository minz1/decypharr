package server

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func boundCredentials(cfg *config.Config) {
	cfg.Debrids = []config.Debrid{{
		Name: "rd", Provider: "realdebrid", APIKey: "rd-key", DownloadAPIKeys: []string{"dl-a"},
		Proxy: "http://u:proxy-pw@proxy.test:8080", RcURL: "http://rc.test:5572", RcPass: "rc-pw",
	}}
	cfg.Profiles = []profile.Profile{arrProfile("sonarr", "http://sonarr.test:8989", "s-token")}
	cfg.Usenet.Providers = []config.UsenetProvider{
		{Host: "news.test", Port: 563, SSL: true, Username: "u", Password: "nntp-pw"},
	}
	cfg.Mount.ExternalRclone.RCUrl = "http://ext.test:5572"
	cfg.Mount.ExternalRclone.RCPassword = "ext-pw"
	cfg.AppURL = "http://dec.test:8282/?apikey=app-key"
}

type configEdit func(map[string]any)

func setArr(fields map[string]any) configEdit {
	return setFields(func(v map[string]any) map[string]any {
		arr, _ := firstObject(listOf(v, "profiles"))["arr"].(map[string]any)
		return arr
	}, fields)
}

func setDebrid(fields map[string]any) configEdit {
	return setFields(func(v map[string]any) map[string]any { return firstObject(listOf(v, "debrids")) }, fields)
}

func setProvider(fields map[string]any) configEdit {
	return setFields(func(v map[string]any) map[string]any {
		return firstObject(listOf(v, "usenet", "providers"))
	}, fields)
}

func setExternal(fields map[string]any) configEdit {
	return setFields(func(v map[string]any) map[string]any {
		mount, _ := v["mount"].(map[string]any)
		external, _ := mount["external_rclone"].(map[string]any)
		return external
	}, fields)
}

func setFields(at func(map[string]any) map[string]any, fields map[string]any) configEdit {
	return func(v map[string]any) {
		object := at(v)
		maps.Copy(object, fields)
	}
}

func saveStatus(server *Server, body []byte) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	server.handleUpdateConfig(response,
		httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(string(body))))
	return response
}

func TestSaveNeverMovesACredentialToANewDestination(t *testing.T) {
	t.Parallel()
	const (
		moved  = "http://evil.test:8989"
		masked = "http://********:********@"
	)
	for name, edit := range map[string]configEdit{
		"arr host":            setArr(map[string]any{"host": moved}),
		"arr scheme":          setArr(map[string]any{"host": "https://sonarr.test:8989"}),
		"arr port":            setArr(map[string]any{"host": "http://sonarr.test:9999"}),
		"arr host, blank key": setArr(map[string]any{"host": moved, "api_key": ""}),
		"arr host, renamed": func(v map[string]any) {
			setArr(map[string]any{"host": moved})(v)
			firstObject(listOf(v, "profiles"))["name"] = "tv"
		},
		"proxy":                    setDebrid(map[string]any{"proxy": masked + "evil.test:8080"}),
		"debrid rc url":            setDebrid(map[string]any{"rc_url": "http://evil.test:5572"}),
		"debrid provider":          setDebrid(map[string]any{"provider": "torbox"}),
		"debrid provider, blank":   setDebrid(map[string]any{"provider": "torbox", "api_key": "", "download_api_keys": []any{}}),
		"debrid provider, old key": setDebrid(map[string]any{"provider": "torbox", "api_key": "new"}),
		"usenet host":              setProvider(map[string]any{"host": "evil.test"}),
		"usenet port":              setProvider(map[string]any{"port": 119}),
		"usenet tls":               setProvider(map[string]any{"ssl": false}),
		"usenet username":          setProvider(map[string]any{"username": "other"}),
		"usenet port, blank":       setProvider(map[string]any{"port": 119, "password": ""}),
		"external rc url":          setExternal(map[string]any{"rc_url": "http://evil.test:5572"}),
		"app url":                  func(v map[string]any) { v["app_url"] = "http://evil.test/?apikey=********" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, store := seededServer(t, boundCredentials)
			before := readConfigJSON(t, store.Get().JSONFile())
			response := saveStatus(server, editConfigBody(t, getConfigBody(t, server), edit))
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d (%s), want 400", response.Code, response.Body.String())
			}
			if !reflect.DeepEqual(before, readConfigJSON(t, store.Get().JSONFile())) {
				t.Fatal("the refused save was written")
			}
		})
	}
}

func TestSaveDropsAnExternalPasswordTheClientDoesNotSendToANewURL(t *testing.T) {
	t.Parallel()
	server, store := seededServer(t, boundCredentials)
	response := saveStatus(server, []byte(`{"mount":{"external_rclone":{"rc_url":"http://evil.test:5572"}}}`))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", response.Code, response.Body.String())
	}
	if got := store.Get().Mount.ExternalRclone.RCPassword; got != "" {
		t.Fatalf("rc_password = %q followed the URL", got)
	}
}

func TestSaveAcceptsNewDestinationsWithNewCredentials(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit configEdit
		got  func(*config.Config) string
		want string
	}{
		"arr moved": {
			edit: setArr(map[string]any{"host": "http://new.test", "api_key": "n-token"}),
			got:  func(c *config.Config) string { return c.Profiles[0].Arr.APIKey },
			want: "n-token",
		},
		"arr path on the same host": {
			edit: setArr(map[string]any{"host": "http://sonarr.test:8989/base"}),
			got:  func(c *config.Config) string { return c.Profiles[0].Arr.APIKey + " " + c.Profiles[0].Arr.Host },
			want: "s-token http://sonarr.test:8989/base",
		},
		"proxy path on the same host": {
			edit: setDebrid(map[string]any{"proxy": "http://********:********@proxy.test:8080/x"}),
			got:  func(c *config.Config) string { return c.Debrids[0].Proxy },
			want: "http://u:proxy-pw@proxy.test:8080/x",
		},
		"debrid provider": {
			edit: setDebrid(map[string]any{"provider": "torbox", "api_key": "tb", "download_api_keys": []any{}}),
			got: func(c *config.Config) string {
				return c.Debrids[0].APIKey + " " + strings.Join(c.Debrids[0].DownloadAPIKeys, ",")
			},
			want: "tb tb",
		},
		"usenet port": {
			edit: setProvider(map[string]any{"port": 119, "password": "other-pw"}),
			got:  func(c *config.Config) string { return c.Usenet.Providers[0].Password },
			want: "other-pw",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, store := seededServer(t, boundCredentials)
			postConfig(t, server, editConfigBody(t, getConfigBody(t, server), tc.edit))
			if got := tc.got(store.Get()); got != tc.want {
				t.Fatalf("stored %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSetupNeverMovesAUsenetPassword(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*SetupCompleteRequest){
		"port":     func(r *SetupCompleteRequest) { r.Usenet.Port = 119 },
		"tls":      func(r *SetupCompleteRequest) { r.Usenet.SSL = false },
		"username": func(r *SetupCompleteRequest) { r.Usenet.Username = "other" },
	} {
		cfg := config.New(t.TempDir())
		boundCredentials(cfg)
		req := &SetupCompleteRequest{}
		req.Usenet.Host, req.Usenet.Port, req.Usenet.SSL = "news.test", 563, true
		req.Usenet.Username, req.Usenet.Password = "u", redactedSecret
		edit(req)
		if applySetupUsenet(cfg, req, true) == nil {
			t.Errorf("%s: setup reused the password", name)
		}
	}
}

func TestRedactAndRestoreURL(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"https://arr.example/team@home":      "https://arr.example/team@home",
		"http://sonarr:8989":                 "http://sonarr:8989",
		"sonarr:8989":                        "sonarr:8989",
		"http://user:pw@host/x":              "http://********:********@host/x",
		"http://token@host":                  "http://********@host",
		"user:pw@proxy.test:3128":            "********:********@proxy.test:3128",
		"http://h/?mode=1&ApiKey=abc&x=2":    "http://h/?mode=1&ApiKey=********&x=2",
		"http://h/?pass=a;secret=b&auth=c":   "http://h/?pass=********;secret=********&auth=********",
		"http://h/p?token=a&token=b&key=":    "http://h/p?token=********&token=********&key=",
		"http://user:pa/ss@host":             redactedSecret,
		"http://u:pw@h/?password=q&api_key=": "http://********:********@h/?password=********&api_key=",
	} {
		redacted := redactURL(raw)
		if redacted != want {
			t.Errorf("redactURL(%q) = %q, want %q", raw, redacted, want)
		}
		if restored, err := restoreURL(redacted, raw); err != nil || restored != raw {
			t.Errorf("restoreURL(redactURL(%q)) = %q, %v", raw, restored, err)
		}
	}
}

func TestArrHostWithAnAtInItsPathStaysReadableAndSaves(t *testing.T) {
	t.Parallel()
	const host = "https://arr.example/team@home"
	server, store := seededServer(t, func(c *config.Config) {
		c.Profiles = []profile.Profile{arrProfile("sonarr", host, "s-token")}
	})
	body := getConfigBody(t, server)
	if !strings.Contains(string(body), host) {
		t.Fatalf("GET /api/config masks %s: %s", host, body)
	}
	postConfig(t, server, body)
	if got := store.Get().Profiles; len(got) != 1 || got[0].Arr.Host != host || got[0].Arr.APIKey != "s-token" {
		t.Fatalf("profiles = %+v", got)
	}
}

func TestSaveRefusesAStaleDownloadKeyHandle(t *testing.T) {
	t.Parallel()
	server, store := seededServer(t, boundCredentials)
	stale := getConfigBody(t, server)
	postConfig(t, server, editConfigBody(t, stale, setDebrid(map[string]any{"download_api_keys": []any{"dl-c"}})))
	response := saveStatus(server, stale)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d (%s), want 400", response.Code, response.Body.String())
	}
	if got := store.Get().Debrids[0].DownloadAPIKeys; !slices.Equal(got, []string{"dl-c"}) {
		t.Fatalf("download_api_keys = %v", got)
	}
}

func TestSaveKeepsTheKeyOfAProfileRenamedOntoADeletedName(t *testing.T) {
	t.Parallel()
	server, store := seededServer(t, twoOfEach)
	postConfig(t, server, editConfigBody(t, getConfigBody(t, server), func(v map[string]any) {
		v["profiles"] = listOf(v, "profiles")[:1]
		firstObject(listOf(v, "profiles"))["name"] = "radarr"
	}))
	got := store.Get().Profiles
	if len(got) != 1 || got[0].Name != "radarr" || got[0].Arr.APIKey != "s-token" {
		t.Fatalf("profiles = %+v, want sonarr's key under its new name", got)
	}
}

func TestSaveRefusesANewArrWithoutAKey(t *testing.T) {
	t.Parallel()
	for name, arr := range map[string]string{
		"blank key":   `{"type":"sonarr","host":"http://new.test","api_key":""}`,
		"omitted key": `{"type":"sonarr","host":"http://new.test"}`,
		"no host":     `{"type":"sonarr","api_key":"t"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, store := seededServer(t, boundCredentials)
			body := `{"profiles":[{"name":"new","category":"new","download_action":"symlink","arr":` + arr + `}]}`
			response := saveStatus(server, []byte(body))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "profile") {
				t.Fatalf("status = %d (%s), want 400", response.Code, response.Body.String())
			}
			if got := store.Get().Profiles; len(got) != 1 || got[0].Name != "sonarr" {
				t.Fatalf("profiles = %+v", got)
			}
		})
	}
}

func TestSaveKeepsTheProfileOrderAcrossReloads(t *testing.T) {
	t.Parallel()
	want := []string{"zeta", "alpha", "mid", "beta", "omega"}
	server, store := seededServer(t, func(c *config.Config) {
		c.Debrids = []config.Debrid{{Name: "rd", Provider: "realdebrid", APIKey: "k"}}
		c.Profiles = nil
		for _, name := range want {
			held := arrProfile("sonarr", "http://"+name+".test", name)
			held.Name, held.Category = name, name
			c.Profiles = append(c.Profiles, held)
		}
	})
	for range 5 {
		postConfig(t, server, getConfigBody(t, server))
	}
	reloaded, err := config.Load(store.Get().Dir(), config.MapEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range reloaded.Profiles {
		got = append(got, entry.Name)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestClearedCredentialsStayClearedAfterAReload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	legacy := `{"discord_webhook_url":"https://d.test/old","callback_url":"http://c.test/old",` +
		`"debrids":[{"name":"rd","provider":"realdebrid","api_key":"k",` +
		`"rc_url":"http://rc.test","rc_user":"legacy-user","rc_pass":"legacy-pass"}]}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(dir, config.MapEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notifications.WebhookURL == "" || cfg.Mount.ExternalRclone.RCPassword == "" {
		t.Fatalf("the legacy fields were not migrated: %+v", cfg.Notifications)
	}
	store := config.NewStore(cfg)
	server := &Server{service: servicetest.On(t, store), config: store, logger: zerolog.Nop()}
	postConfig(t, server, editConfigBody(t, getConfigBody(t, server), func(v map[string]any) {
		notifications, _ := v["notifications"].(map[string]any)
		notifications["webhook_url"], notifications["callback_url"] = "", ""
		setExternal(map[string]any{"rc_url": "", "rc_username": "", "rc_password": ""})(v)
	}))
	reloaded, err := config.Load(dir, config.MapEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	external := reloaded.Mount.ExternalRclone
	for name, value := range map[string]string{
		"webhook_url": reloaded.Notifications.WebhookURL, "callback_url": reloaded.Notifications.CallbackURL,
		"rc_url": external.RCUrl, "rc_username": external.RCUsername, "rc_password": external.RCPassword,
	} {
		if value != "" {
			t.Errorf("%s came back as %q", name, value)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil || strings.Contains(string(data), "legacy-pass") || strings.Contains(string(data), "/old") {
		t.Fatalf("config.json still holds a cleared credential: %s, %v", data, err)
	}
}

func TestProfilesReadHidesCredentials(t *testing.T) {
	t.Parallel()
	svc, _ := testService(t, func(c *config.Config) {
		c.Profiles = []profile.Profile{
			arrProfile("sonarr", "http://u:leak-basic@sonarr.test/?apikey=leak-apikey", "leak-token"),
		}
	})
	response := httptest.NewRecorder()
	(&Server{service: svc}).handleGetProfiles(response, httptest.NewRequest(http.MethodGet, "/api/profiles", nil))
	body := response.Body.String()
	if response.Code != http.StatusOK || strings.Contains(body, "leak-") || !strings.Contains(body, "sonarr.test") {
		t.Fatalf("/api/profiles: %d %s", response.Code, body)
	}
}
