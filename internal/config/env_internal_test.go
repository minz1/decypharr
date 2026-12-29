package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

// loadFresh performs a first-run Load in an empty directory with vars as the
// only environment.
func loadFresh(t *testing.T, vars map[string]string) (*Config, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := Load(dir, MapEnv(vars))
	if err != nil {
		t.Fatal(err)
	}
	return c, dir
}

func TestEnvOverridesApplyOnFirstRun(t *testing.T) {
	t.Parallel()
	c, dir := loadFresh(t, map[string]string{
		"DECYPHARR_PORT":      "9191",
		"DECYPHARR_LOG_LEVEL": "debug",
	})
	if c.Port != "9191" || c.LogLevel != "debug" {
		t.Fatalf("first run ignored env: port=%q log_level=%q", c.Port, c.LogLevel)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.json")); err != nil {
		t.Fatalf("config.json not written on first run: %v", err)
	}
}

func TestTokenOnlyEnvOverridesReachConfig(t *testing.T) {
	t.Parallel()
	c, _ := loadFresh(t, map[string]string{
		"DECYPHARR_USE_AUTH":        "true",
		"DECYPHARR_AUTH_TOKEN_ONLY": "true",
		"DECYPHARR_API_TOKEN":       "env-token",
	})
	auth := c.GetAuth()
	if auth == nil || !auth.TokenOnly || auth.APIToken != "env-token" {
		t.Fatalf("env auth overrides lost: %+v", auth)
	}
	if c.NeedsAuth() {
		t.Fatal("token-only install from env left registration open")
	}
	if !c.VerifyToken("env-token") {
		t.Fatal("env API token does not verify")
	}
}

func TestMaxDownloadsNixAlias(t *testing.T) {
	t.Parallel()
	c, _ := loadFresh(t, map[string]string{"DECYPHARR_MAX_DOWNLOADS": "7"})
	if got := c.MaxActiveDownloads; got != 7 {
		t.Fatalf("MaxActiveDownloads = %d, want 7 from DECYPHARR_MAX_DOWNLOADS", got)
	}

	c, _ = loadFresh(t, map[string]string{"DECYPHARR_MAX_DOWNLOADS": "0"})
	if got := c.MaxActiveDownloads; got != 5 {
		t.Fatalf("MaxActiveDownloads = %d, want default 5 for the nix unset value 0", got)
	}
}

func TestRcloneMountSettingsSurviveDefaults(t *testing.T) {
	t.Parallel()
	e := env{lookup: MapEnv(map[string]string{
		"DECYPHARR_RCLONE__RC_PORT":   "6000",
		"DECYPHARR_RCLONE__LOG_LEVEL": "DEBUG",
	})}

	c := New(t.TempDir())
	c.Mount.Type = MountTypeRclone
	c.Mount.Rclone.DirCacheTime = "1h"
	c.applyEnvOverrides(e)
	c.setDefaults()
	r := c.Mount.Rclone
	if r.Port != "6000" || r.LogLevel != "DEBUG" || r.DirCacheTime != "1h" {
		t.Fatalf("mount.rclone settings overwritten: port=%q log=%q dir_cache=%q", r.Port, r.LogLevel, r.DirCacheTime)
	}

	legacy := New(t.TempDir())
	legacy.Mount.Type = MountTypeRclone
	legacy.Rclone.Port = "5000"
	legacy.setDefaults()
	if legacy.Mount.Rclone.Port != "5000" {
		t.Fatalf("legacy rclone.port not used as fallback: %q", legacy.Mount.Rclone.Port)
	}
}

func TestIndexedEnvOverrides(t *testing.T) {
	t.Parallel()
	e := env{lookup: MapEnv(map[string]string{
		"DECYPHARR_ALLOWED_FILE_TYPES__0":            "mkv",
		"DECYPHARR_ALLOWED_FILE_TYPES__1":            "mp4",
		"DECYPHARR_ALLOWED_FILE_TYPES__3":            "ignored after a gap",
		"DECYPHARR_DEBRIDS__0__API_KEY":              "dropped: no entry 0 exists yet",
		"DECYPHARR_DEBRIDS__1__NAME":                 "torbox",
		"DECYPHARR_DEBRIDS__1__DOWNLOAD_API_KEYS__0": "dl0",
		"DECYPHARR_DEBRIDS__1__DOWNLOAD_API_KEYS__1": "dl1",
		"DECYPHARR_PROFILES__SONARR__API_KEY":        "no arr to attach to",
		"DECYPHARR_NFS__PORT":                        "70000", // out of range: ignored
	})}

	c := &Config{AllowedExt: []string{"old"}, Profiles: []profile.Profile{{Name: "sonarr"}}, NFS: NFS{Port: 1}}
	c.applyEnvOverrides(e)

	if !slices.Equal(c.AllowedExt, []string{"mkv", "mp4"}) {
		t.Errorf("AllowedExt = %q", c.AllowedExt)
	}
	if len(c.Debrids) != 2 || c.Debrids[0].APIKey != "" || c.Debrids[1].Name != "torbox" ||
		len(c.Debrids[1].DownloadAPIKeys) != 2 || c.Debrids[1].DownloadAPIKeys[1] != "dl1" {
		t.Errorf("Debrids = %+v", c.Debrids)
	}
	if c.Profiles[0].Arr != nil {
		t.Errorf("a key created an arr: %+v", c.Profiles)
	}
	if c.NFS.Port != 1 {
		t.Errorf("NFS.Port = %d, want unchanged for an out-of-range value", c.NFS.Port)
	}
}

// The healthcheck probes a running container; loading the config must not
// create or rewrite anything in its data folder.
func TestLoadReadOnlyWritesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	c, err := LoadReadOnly(missing, MapEnv(map[string]string{
		"DECYPHARR_USE_AUTH":        "true",
		"DECYPHARR_AUTH_TOKEN_ONLY": "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != DefaultPort {
		t.Fatalf("Port = %q, want the default", c.Port)
	}
	if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
		t.Fatalf("read-only load created the data folder: %v", statErr)
	}

	existing := []byte(`{"port":"1234"}`)
	if writeErr := os.WriteFile(filepath.Join(dir, "config.json"), existing, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	c, err = LoadReadOnly(dir, MapEnv(map[string]string{"DECYPHARR_USE_AUTH": "true"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != "1234" {
		t.Fatalf("Port = %q, want 1234 from config.json", c.Port)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("read-only load wrote files: %v", entries)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "config.json")); string(data) != string(existing) {
		t.Fatalf("read-only load rewrote config.json: %s", data)
	}
	if saveErr := c.Save(); saveErr == nil {
		t.Fatal("Save succeeded on a read-only config")
	}
}

func TestSharedModesFromEnvironment(t *testing.T) {
	t.Parallel()
	c, _ := loadFresh(t, map[string]string{
		"DECYPHARR_SHARED_DIR_MODE":  "0775",
		"DECYPHARR_SHARED_FILE_MODE": "0644",
	})
	if c.SharedDirModeValue() != 0o775 || c.SharedFileModeValue() != 0o644 {
		t.Fatalf("modes = %v, %v", c.SharedDirModeValue(), c.SharedFileModeValue())
	}
	if _, err := Load(t.TempDir(), MapEnv(map[string]string{"DECYPHARR_SHARED_DIR_MODE": "rwxr-x"})); err == nil {
		t.Fatal("an invalid mode loaded")
	}
}

// Environment overrides apply in memory only: Save writes config.json's own values, or leaves the field out.
func TestSaveNeverWritesEnvOverrides(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := `{"profiles":[{"name":"sonarr","arr":{"type":"sonarr","host":"http://sonarr:8989","api_key":"file-arr-token"}},` +
		`{"name":"Radarr 4K","arr":{"type":"radarr","host":"http://radarr:7878"}}],` +
		`"debrids":[{"name":"realdebrid","provider":"realdebrid"}],` +
		`"usenet":{"providers":[{"host":"news.example","username":"user","password":"file-usenet-pass"}]}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"DECYPHARR_PROFILES__SONARR__API_KEY":      "env-arr-token",
		"DECYPHARR_PROFILES__RADARR_4K__API_KEY":   "env-radarr-token",
		"DECYPHARR_DEBRIDS__0__API_KEY":            "env-debrid-key",
		"DECYPHARR_USENET__PROVIDERS__0__PASSWORD": "env-usenet-pass",
	}
	c, err := Load(dir, MapEnv(vars))
	if err != nil {
		t.Fatal(err)
	}
	if c.Profiles[0].Arr.APIKey != "env-arr-token" || c.Profiles[1].Arr.APIKey != "env-radarr-token" ||
		c.Debrids[0].APIKey != "env-debrid-key" || c.Usenet.Providers[0].Password != "env-usenet-pass" {
		t.Fatalf("env overrides not in effect: %+v %+v %+v", c.Profiles, c.Debrids, c.Usenet.Providers)
	}
	if saveErr := c.Save(); saveErr != nil {
		t.Fatal(saveErr)
	}
	if c.Profiles[0].Arr.APIKey != "env-arr-token" || c.Debrids[0].APIKey != "env-debrid-key" {
		t.Fatal("Save changed the running configuration")
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"env-arr-token", "env-radarr-token", "env-debrid-key", "env-usenet-pass"} {
		if strings.Contains(string(data), leaked) {
			t.Errorf("config.json holds %s", leaked)
		}
	}
	for _, kept := range []string{"file-arr-token", "file-usenet-pass"} {
		if !strings.Contains(string(data), kept) {
			t.Errorf("config.json lost %s", kept)
		}
	}
	reloaded, err := Load(dir, MapEnv(vars))
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Profiles[1].Name != "Radarr 4K" || reloaded.Profiles[1].Arr.APIKey != "env-radarr-token" ||
		reloaded.Debrids[0].APIKey != "env-debrid-key" {
		t.Fatalf("reload lost the env overrides: %+v %+v", reloaded.Profiles, reloaded.Debrids)
	}
}

// The first run writes config.json without the environment's secrets.
func TestFirstRunSaveSkipsEnvOverrides(t *testing.T) {
	t.Parallel()
	c, dir := loadFresh(t, map[string]string{
		"DECYPHARR_DEBRIDS__0__NAME":    "realdebrid",
		"DECYPHARR_DEBRIDS__0__API_KEY": "env-debrid-key",
	})
	if c.Debrids[0].APIKey != "env-debrid-key" {
		t.Fatalf("Debrids = %+v", c.Debrids)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "config.json")); strings.Contains(string(data), "env-debrid-key") {
		t.Fatalf("config.json holds the env API key: %s", data)
	}
}

func TestFirstRunWritesConfigWhenSecretsExist(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	secrets := `{"session_secret":"kept-session-secret","strm_secret":"kept-strm-secret"}`
	if err := os.WriteFile(filepath.Join(dir, "secrets.json"), []byte(secrets), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, MapEnv(nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.json")); err != nil {
		t.Fatalf("config.json not written on first run: %v", err)
	}
}

func TestEnvAPITokenStaysOutOfAuthFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"api_token":"file-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir, MapEnv(map[string]string{"DECYPHARR_USE_AUTH": "true", "DECYPHARR_API_TOKEN": "env-token"}))
	if err != nil {
		t.Fatal(err)
	}
	if err = c.SetCredentials("admin", "a-password"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "env-token") || !strings.Contains(string(data), "file-token") {
		t.Fatalf("auth.json = %s, want the file's own token", data)
	}
	if !c.VerifyToken("env-token") {
		t.Fatal("env API token no longer verifies")
	}
}
