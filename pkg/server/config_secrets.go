package server

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const (
	redactedSecret = "********"
	keyHandleBytes = 4
)

type secretKind uint8

const (
	secretRequired secretKind = iota + 1
	secretOptional
	secretURL
)

type secretRef struct {
	name  string
	value *string
	kind  secretKind
}

func globalSecrets(c *config.Config) []secretRef {
	return []secretRef{
		{"notifications.webhook_url", &c.Notifications.WebhookURL, secretOptional},
		{"notifications.callback_url", &c.Notifications.CallbackURL, secretOptional},
		{"smb.password", &c.SMB.Password, secretOptional},
		{"mount.external_rclone.rc_password", &c.Mount.ExternalRclone.RCPassword, secretOptional},
		{"mount.external_rclone.rc_url", &c.Mount.ExternalRclone.RCUrl, secretURL},
		{"app_url", &c.AppURL, secretURL},
		{"strm.secret", &c.Strm.Secret, secretRequired},
	}
}

func debridSecrets(d *config.Debrid) []secretRef {
	return []secretRef{
		{"api_key", &d.APIKey, secretRequired},
		{"rc_pass", &d.RcPass, secretOptional},
		{"rc_url", &d.RcURL, secretURL},
		{"proxy", &d.Proxy, secretURL},
	}
}

func profileSecrets(p *profile.Profile) []secretRef {
	held := p.Arr
	if held == nil {
		held = &profile.ArrConfig{}
	}
	return []secretRef{
		{"api_key", &held.APIKey, secretOptional},
		{"host", &held.Host, secretURL},
	}
}

func providerSecrets(p *config.UsenetProvider) []secretRef {
	return []secretRef{{"password", &p.Password, secretRequired}}
}

func redactConfig(cfg *config.Config) {
	cfg.Debrids = slices.Clone(cfg.Debrids)
	cfg.Profiles = slices.Clone(cfg.Profiles)
	cfg.Usenet.Providers = slices.Clone(cfg.Usenet.Providers)
	redactRefs(globalSecrets(cfg))
	for i := range cfg.Debrids {
		redactRefs(debridSecrets(&cfg.Debrids[i]))
		cfg.Debrids[i].DownloadAPIKeys = redactKeys(cfg.Debrids[i].DownloadAPIKeys)
	}
	for i := range cfg.Profiles {
		detachArr(&cfg.Profiles[i])
		redactRefs(profileSecrets(&cfg.Profiles[i]))
	}
	for i := range cfg.Usenet.Providers {
		redactRefs(providerSecrets(&cfg.Usenet.Providers[i]))
	}
}

func redactRefs(refs []secretRef) {
	for _, ref := range refs {
		switch {
		case *ref.value == "":
		case ref.kind == secretURL:
			*ref.value = redactURL(*ref.value)
		default:
			*ref.value = redactedSecret
		}
	}
}

func keyHandle(key string) string {
	sum := sha256.Sum256([]byte(key))
	return redactedSecret + "#" + hex.EncodeToString(sum[:keyHandleBytes])
}

func redactKeys(keys []string) []string {
	redacted := slices.Clone(keys)
	for i, key := range redacted {
		if key != "" {
			redacted[i] = keyHandle(key)
		}
	}
	return redacted
}

func restoreKeys(submitted, stored []string) error {
	for i, handle := range submitted {
		if !strings.HasPrefix(handle, redactedSecret) {
			continue
		}
		j := slices.IndexFunc(stored, func(key string) bool { return key != "" && keyHandle(key) == handle })
		if j < 0 {
			return missingSecret()
		}
		submitted[i] = stored[j]
	}
	return nil
}

func missingSecret() error {
	return errors.New("there is no stored value behind the placeholder; enter the secret again")
}

func movedSecret() error {
	return errors.New("its destination or account changed, so the stored secret is not reused; enter it again")
}

func restoreRefs(next, stored []secretRef) error {
	for i, ref := range next {
		value, err := restoreSecret(*ref.value, *stored[i].value, ref.kind)
		if err != nil {
			return fmt.Errorf("%s: %w", ref.name, err)
		}
		*ref.value = value
	}
	return nil
}

func restoreSecret(submitted, stored string, kind secretKind) (string, error) {
	switch {
	case kind == secretURL:
		return restoreURL(submitted, stored)
	case submitted == "" && kind == secretRequired:
		return stored, nil
	case submitted != redactedSecret:
		return submitted, nil
	case stored == "":
		return "", missingSecret()
	}
	return stored, nil
}

func carriesPlaceholder(refs []secretRef) bool {
	return slices.ContainsFunc(refs, func(ref secretRef) bool {
		return strings.Contains(*ref.value, redactedSecret)
	})
}

func movedFrom(next, stored string) bool {
	resolved, err := restoreURL(next, stored)
	return err == nil && destination(resolved) != destination(stored)
}

type itemTier[T any] struct {
	key     func(T) string
	applies func(T) bool
}

type itemRules[T any] struct {
	tiers    []itemTier[T]
	redacted func(T) bool
	unbind   func(next T, kept *T)
	restore  func(next, stored *T) error
	lost     func(next, old T) bool
}

func debridProvider(d config.Debrid) string { return cmp.Or(d.Provider, d.Name) }

func debridRules() itemRules[config.Debrid] {
	redacted := func(d config.Debrid) bool {
		return carriesPlaceholder(debridSecrets(&d)) ||
			slices.ContainsFunc(d.DownloadAPIKeys, func(key string) bool {
				return strings.HasPrefix(key, redactedSecret)
			})
	}
	return itemRules[config.Debrid]{
		tiers: []itemTier[config.Debrid]{
			{key: func(d config.Debrid) string { return d.Name }},
			{key: func(d config.Debrid) string { return d.Provider }, applies: redacted},
		},
		redacted: redacted,
		unbind: func(next config.Debrid, kept *config.Debrid) {
			if debridProvider(next) != debridProvider(*kept) {
				kept.APIKey, kept.DownloadAPIKeys = "", nil
			}
			if movedFrom(next.RcURL, kept.RcURL) {
				kept.RcPass = ""
			}
		},
		restore: func(next, stored *config.Debrid) error {
			err := restoreRefs(debridSecrets(next), debridSecrets(stored))
			if err == nil {
				err = restoreKeys(next.DownloadAPIKeys, stored.DownloadAPIKeys)
			}
			if err != nil {
				return fmt.Errorf("debrid %q: %w", next.Name, err)
			}
			return nil
		},
		lost: func(next, old config.Debrid) bool {
			return debridProvider(next) != debridProvider(old) && old.APIKey != "" && next.APIKey == ""
		},
	}
}

func detachArr(p *profile.Profile) {
	if p.Arr != nil {
		p.Arr = new(*p.Arr)
	}
}

func arrHost(p profile.Profile) string {
	if p.Arr == nil {
		return ""
	}
	return p.Arr.Host
}

func arrKey(p profile.Profile) string {
	if p.Arr == nil {
		return ""
	}
	return p.Arr.APIKey
}

func profileRules() itemRules[profile.Profile] {
	redacted := func(p profile.Profile) bool { return carriesPlaceholder(profileSecrets(&p)) }
	return itemRules[profile.Profile]{
		tiers: []itemTier[profile.Profile]{
			{key: func(p profile.Profile) string {
				if p.Name == "" || arrHost(p) == "" {
					return ""
				}
				return p.Name + "\x00" + redactURL(arrHost(p))
			}},
			{key: func(p profile.Profile) string { return redactURL(arrHost(p)) }, applies: redacted},
			{key: func(p profile.Profile) string { return p.Name }},
			{key: func(p profile.Profile) string { return p.Category }},
		},
		redacted: redacted,
		unbind: func(next profile.Profile, kept *profile.Profile) {
			detachArr(kept)
			if kept.Arr != nil && movedFrom(arrHost(next), kept.Arr.Host) {
				kept.Arr.APIKey = ""
			}
		},
		restore: func(next, stored *profile.Profile) error {
			if err := restoreRefs(profileSecrets(next), profileSecrets(stored)); err != nil {
				return fmt.Errorf("profile %q: %w", next.Name, err)
			}
			return nil
		},
		lost: func(next, old profile.Profile) bool {
			return next.Arr != nil && next.Arr.APIKey == "" && next.Arr.APIKeyEnv == "" && arrKey(old) != "" &&
				destination(arrHost(next)) != destination(arrHost(old))
		},
	}
}

func providerIdentity(p config.UsenetProvider) string {
	if p.Host == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d/%t/%s", strings.ToLower(p.Host), p.Port, p.SSL, p.Username)
}

func providerRules() itemRules[config.UsenetProvider] {
	return itemRules[config.UsenetProvider]{
		tiers: []itemTier[config.UsenetProvider]{
			{key: providerIdentity},
			{key: func(p config.UsenetProvider) string { return p.Host }},
		},
		redacted: func(p config.UsenetProvider) bool { return carriesPlaceholder(providerSecrets(&p)) },
		unbind: func(next config.UsenetProvider, kept *config.UsenetProvider) {
			if providerIdentity(next) != providerIdentity(*kept) {
				kept.Password = ""
			}
		},
		restore: func(next, stored *config.UsenetProvider) error {
			if err := restoreRefs(providerSecrets(next), providerSecrets(stored)); err != nil {
				return fmt.Errorf("usenet provider %q: %w", next.Host, err)
			}
			return nil
		},
		lost: func(next, old config.UsenetProvider) bool {
			return providerIdentity(next) != providerIdentity(old) && old.Password != "" && next.Password == ""
		},
	}
}

func retireLegacyCredentials(current, next *config.Config) error {
	legacy := map[string]string{}
	if current.Notifications.WebhookURL != "" && next.Notifications.WebhookURL == "" {
		legacy["discord_webhook_url"] = ""
	}
	if current.Notifications.CallbackURL != "" && next.Notifications.CallbackURL == "" {
		legacy["callback_url"] = ""
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, next); err != nil {
		return err
	}
	before, after := current.Mount.ExternalRclone, next.Mount.ExternalRclone
	for i := range next.Debrids {
		if before.RCUrl != "" && after.RCUrl == "" {
			next.Debrids[i].RcURL = ""
		}
		if before.RCUsername != "" && after.RCUsername == "" {
			next.Debrids[i].RcUser = ""
		}
		if before.RCPassword != "" && after.RCPassword == "" {
			next.Debrids[i].RcPass = ""
		}
	}
	return nil
}

func matchItems[T any](old, submitted []T, rules itemRules[T]) []int {
	matched := slices.Repeat([]int{-1}, len(submitted))
	used := make([]bool, len(old))
	for tierIndex, tier := range rules.tiers {
		for i, item := range submitted {
			if matched[i] >= 0 || (tier.applies != nil && !tier.applies(item)) {
				continue
			}
			candidates := unclaimed(old, used, tier.key, tier.key(item))
			ambiguous := tierIndex > 0 && len(candidates) > 1 && rules.redacted(item)
			if len(candidates) > 0 && !ambiguous {
				matched[i], used[candidates[0]] = candidates[0], true
			}
		}
	}
	return matched
}

func unclaimed[T any](old []T, used []bool, key func(T) string, want string) []int {
	if want == "" {
		return nil
	}
	var found []int
	for j := range old {
		if !used[j] && key(old[j]) == want {
			found = append(found, j)
		}
	}
	return found
}
