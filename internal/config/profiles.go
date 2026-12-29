package config

import (
	"encoding/json"
	"errors"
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
	var b strings.Builder
	b.Grow(len("PROFILES__") + len(name) + len(profileKeySuffix))
	b.WriteString("PROFILES__")
	for i := range len(name) {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - ('a' - 'A'))
		case c >= 'A' && c <= 'Z' || c >= '0' && c <= '9':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	b.WriteString(profileKeySuffix)
	return b.String()
}

func (c *Config) applyProfileEnvVars(e env) {
	for i := range c.Profiles {
		if arr := c.Profiles[i].Arr; readsProfileKeyEnv(arr) {
			e.envString(ProfileKeyEnv(c.Profiles[i].Name), &arr.APIKey)
		}
	}
}

func readsProfileKeyEnv(arr *profile.ArrConfig) bool { return arr != nil && arr.APIKeyEnv == "" }

func (c *Config) validateProfileEnvVars() error {
	var problems []error
	owners := map[string]string{}
	for i, p := range c.Profiles {
		if !readsProfileKeyEnv(p.Arr) {
			continue
		}
		key := ProfileKeyEnv(p.Name)
		if owner, taken := owners[key]; taken {
			problems = append(problems, fmt.Errorf(
				"profiles[%d] %q: its API key variable %s%s is also the one of %q; rename one or set arr.api_key_env",
				i, p.Name, envPrefix, key, owner))
			continue
		}
		owners[key] = p.Name
	}
	return errors.Join(problems...)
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
