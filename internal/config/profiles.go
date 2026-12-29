package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const profileKeySuffix = "__API_KEY"

func (c *Config) Registry() (profile.Registry, error) { return profile.NewRegistry(c.Profiles) }

func (c *Config) setProfileDefaults() {
	if c.Profiles == nil {
		c.Profiles = []profile.Profile{{Name: "sonarr"}, {Name: "radarr"}}
	}
	for i := range c.Profiles {
		p := &c.Profiles[i]
		if p.Category == "" {
			p.Category = p.Name
		}
		if p.DownloadAction == "" {
			p.DownloadAction = profile.ActionSymlink
		}
	}
}

func ProfileKeyEnv(name string) string {
	upper := strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, strings.ToUpper(name))
	return "PROFILES__" + upper + profileKeySuffix
}

func (c *Config) applyProfileEnvVars(e env) {
	for i := range c.Profiles {
		if arr := c.Profiles[i].Arr; arr != nil {
			e.envString(ProfileKeyEnv(c.Profiles[i].Name), &arr.APIKey)
		}
	}
}

func DebridAccountID(debridName string) string { return debridName }

func retiredKeys() []string {
	return []string{
		"arrs", "categories", "category_download_actions", "default_download_action", "hearsay", "qbittorrent",
		"queue_cleanup",
	}
}

func retiredKeysIn(data []byte) []string {
	var held map[string]json.RawMessage
	if json.Unmarshal(data, &held) != nil {
		return nil
	}
	return slices.DeleteFunc(retiredKeys(), func(key string) bool {
		_, found := held[key]
		return !found
	})
}

func retiredNotice(data []byte) string {
	keys := retiredKeysIn(data)
	if len(keys) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"Ignoring settings that client profiles replaced: %s. Describe each Arr as an entry of \"profiles\".",
		strings.Join(keys, ", "),
	)
}
