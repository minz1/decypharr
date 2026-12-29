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
		"sonarr": "PROFILES__SONARR__API_KEY", "tv-4k": "PROFILES__TV_4K__API_KEY", "Films 2": "PROFILES__FILMS_2__API_KEY",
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
		"an unknown action":             `[{"name":"a","download_action":"hardlink"}]`,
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
