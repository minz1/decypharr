package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

func TestProfileDefaults(t *testing.T) {
	t.Parallel()
	fresh := &Config{}
	fresh.setProfileDefaults()
	registry, err := fresh.Registry()
	if err != nil || !slices.Equal(registry.Categories(), []string{"sonarr", "radarr"}) {
		t.Fatalf("a new installation has %+v, %v", fresh.Profiles, err)
	}
	none := &Config{Profiles: []profile.Profile{}}
	none.setProfileDefaults()
	if len(none.Profiles) != 0 {
		t.Errorf("an empty list was refilled with %+v", none.Profiles)
	}
	partial := &Config{Profiles: []profile.Profile{{Name: "tv", DownloadAction: profile.ActionNone}}}
	partial.setProfileDefaults()
	if got := partial.Profiles[0]; got.Category != "tv" || got.DownloadAction != profile.ActionNone {
		t.Errorf("filled in %+v", got)
	}
}

func TestProfileKeyEnv(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"sonarr":  "PROFILES__SONARR__API_KEY",
		"tv-4k":   "PROFILES__TV_4K__API_KEY",
		"Films 2": "PROFILES__FILMS_2__API_KEY",
		"arr-!":   "PROFILES__ARR____API_KEY",
		"arr-é":   "PROFILES__ARR_____API_KEY",
		"arr-ü":   "PROFILES__ARR_____API_KEY",
		"arr-ſ":   "PROFILES__ARR_____API_KEY",
	} {
		if got := ProfileKeyEnv(name); got != want {
			t.Errorf("ProfileKeyEnv(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestInvalidProfilesDoNotLoad(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"two profiles share a category": `[{"name":"a","category":"tv"},{"name":"b","category":"TV"}]`,
		"an arr has no key":             `[{"name":"a","arr":{"type":"sonarr","host":"http://sonarr:8989"}}]`,
		"two keys share a variable": `[{"name":"sonarr-hd","arr":{"type":"sonarr","host":"http://a","api_key":"a"}},
			{"name":"sonarr_hd","arr":{"type":"sonarr","host":"http://b","api_key":"b"}}]`,
		"two utf8 keys share a variable": `[{"name":"arr-é","arr":{"type":"sonarr","host":"http://a","api_key":"a"}},
			{"name":"arr-ü","arr":{"type":"sonarr","host":"http://b","api_key":"b"}}]`,
		"an unknown action": `[{"name":"a","download_action":"hardlink"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			data := []byte(`{"profiles":` + text + `}`)
			if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(dir, MapEnv(nil)); err == nil || !strings.Contains(err.Error(), "profiles[") {
				t.Errorf("loading reported %v", err)
			}
		})
	}
	t.Run("distinct utf8 and ascii lengths do not collide", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		data := []byte(`{"profiles":[` +
			`{"name":"arr-é","arr":{"type":"sonarr","host":"http://a","api_key":"a"}},` +
			`{"name":"arr-!","arr":{"type":"sonarr","host":"http://b","api_key":"b"}}]}`)
		if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir, MapEnv(nil)); err != nil {
			t.Errorf("distinct derived variables were rejected: %v", err)
		}
	})
}

func TestProfileKeySources(t *testing.T) {
	t.Parallel()
	arr := func(keyEnv string) *profile.ArrConfig {
		return &profile.ArrConfig{
			Type: profile.ArrSonarr, Host: "http://sonarr:8989", APIKeyEnv: keyEnv, APIKey: "inline",
		}
	}
	c := &Config{Profiles: []profile.Profile{
		{Name: "sonarr-hd", Arr: arr("")}, {Name: "sonarr_hd", Arr: arr("SECOND_KEY")}, {Name: "sonarr hd"},
	}}
	if err := c.validateProfileEnvVars(); err != nil {
		t.Fatalf("only one of these reads the shared variable: %v", err)
	}
	c.applyProfileEnvVars(env{lookup: MapEnv(map[string]string{
		"DECYPHARR_PROFILES__SONARR_HD__API_KEY": "derived",
	})})
	lookup := func(name string) string { return map[string]string{"SECOND_KEY": "named"}[name] }
	for i, want := range []string{"derived", "named"} {
		if got := c.Profiles[i].Arr.Key(lookup); got != want {
			t.Errorf("%s uses the key %q, want %q", c.Profiles[i].Name, got, want)
		}
	}
	if got := c.Profiles[1].Arr.APIKey; got != "inline" {
		t.Errorf("the derived variable replaced the key of a profile that names its own with %q", got)
	}
}

func TestRetiredSettingsAreNamed(t *testing.T) {
	t.Parallel()
	notice := retiredNotice([]byte(`{"arrs":[],"hearsay":{},"port":"1"}`))
	if !strings.Contains(notice, "arrs, hearsay.") {
		t.Errorf("the notice is %q", notice)
	}
	if got := retiredNotice([]byte(`{"profiles":[]}`)); got != "" {
		t.Errorf("a current config got %q", got)
	}
}

func TestRepairSettings(t *testing.T) {
	t.Parallel()
	c := &Config{}
	c.applyRepairDefaults()
	if c.Repair.Enabled || c.Repair.IntervalDuration().Hours() != 24 || c.Repair.WindowDuration().Hours() != 1 ||
		c.Repair.BreakerThreshold != 10 {
		t.Errorf("the defaults are %+v", c.Repair)
	}
	for name, bad := range map[string]Repair{
		"a short interval":     {Enabled: true, Interval: "1m"},
		"a bad interval":       {Enabled: true, Interval: "nightly"},
		"a bad window":         {BreakerWindow: "soon"},
		"an empty window":      {BreakerWindow: "0s"},
		"a negative threshold": {BreakerThreshold: -1},
	} {
		if err := bad.validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := (Repair{Interval: "nightly"}).validate(); err != nil {
		t.Errorf("a disabled schedule blocks loading: %v", err)
	}
}
