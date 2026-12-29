package server

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
)

const redactedSecret = "********"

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

func arrSecrets(a *config.Arr) []secretRef {
	return []secretRef{
		{"api token", &a.Token, secretRequired},
		{"host", &a.Host, secretURL},
	}
}

func providerSecrets(p *config.UsenetProvider) []secretRef {
	return []secretRef{{"password", &p.Password, secretRequired}}
}

func redactConfig(cfg *config.Config) {
	cfg.Debrids = slices.Clone(cfg.Debrids)
	cfg.Arrs = slices.Clone(cfg.Arrs)
	cfg.Usenet.Providers = slices.Clone(cfg.Usenet.Providers)
	redactRefs(globalSecrets(cfg))
	for i := range cfg.Debrids {
		redactRefs(debridSecrets(&cfg.Debrids[i]))
		cfg.Debrids[i].DownloadAPIKeys = redactKeys(cfg.Debrids[i].DownloadAPIKeys)
	}
	for i := range cfg.Arrs {
		redactRefs(arrSecrets(&cfg.Arrs[i]))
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

func redactURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.User == nil && strings.Contains(raw, "@")) {
		return redactedSecret
	}
	if parsed.User == nil {
		return raw
	}
	userinfo := redactedSecret
	if _, hasPassword := parsed.User.Password(); hasPassword {
		userinfo = url.User(parsed.User.Username()).String() + ":" + redactedSecret
	}
	parsed.User = nil
	return strings.Replace(parsed.String(), "//", "//"+userinfo+"@", 1)
}

func redactKeys(keys []string) []string {
	redacted := slices.Clone(keys)
	for i, key := range redacted {
		if key != "" {
			redacted[i] = redactedSecret + "#" + strconv.Itoa(i+1)
		}
	}
	return redacted
}

func missingSecret() error {
	return errors.New("there is no stored value behind the placeholder; enter the secret again")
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

func restoreURL(submitted, stored string) (string, error) {
	if !strings.Contains(submitted, redactedSecret) {
		return submitted, nil
	}
	if stored != "" && submitted == redactURL(stored) {
		return stored, nil
	}
	edited, editedErr := url.Parse(submitted)
	old, oldErr := url.Parse(stored)
	if editedErr != nil || oldErr != nil || edited.User == nil || old.User == nil {
		return "", missingSecret()
	}
	password, hasPassword := edited.User.Password()
	oldPassword, oldHasPassword := old.User.Password()
	switch {
	case password == redactedSecret && oldHasPassword:
		edited.User = url.UserPassword(edited.User.Username(), oldPassword)
	case !hasPassword && edited.User.Username() == redactedSecret && !oldHasPassword:
		edited.User = old.User
	default:
		return "", missingSecret()
	}
	return edited.String(), nil
}

func restoreKeys(submitted, stored []string) error {
	for i, key := range submitted {
		suffix, redacted := strings.CutPrefix(key, redactedSecret)
		if !redacted {
			continue
		}
		index := i
		if number, numbered := strings.CutPrefix(suffix, "#"); numbered {
			position, err := strconv.Atoi(number)
			if err != nil {
				return missingSecret()
			}
			index = position - 1
		}
		if index < 0 || index >= len(stored) {
			return missingSecret()
		}
		submitted[i] = stored[index]
	}
	return nil
}

func carriesPlaceholder(refs []secretRef) bool {
	return slices.ContainsFunc(refs, func(ref secretRef) bool {
		return strings.Contains(*ref.value, redactedSecret)
	})
}

type itemTier[T any] struct {
	key     func(T) string
	applies func(T) bool
}

type itemRules[T any] struct {
	tiers    []itemTier[T]
	redacted func(T) bool
	restore  func(next, stored *T) error
}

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
	}
}

func arrRules() itemRules[config.Arr] {
	redacted := func(a config.Arr) bool { return carriesPlaceholder(arrSecrets(&a)) }
	return itemRules[config.Arr]{
		tiers: []itemTier[config.Arr]{
			{key: func(a config.Arr) string { return a.Name }},
			{
				key:     func(a config.Arr) string { return redactURL(a.Host) },
				applies: func(a config.Arr) bool { return a.Host != "" && (a.Token == "" || redacted(a)) },
			},
		},
		redacted: redacted,
		restore: func(next, stored *config.Arr) error {
			if err := restoreRefs(arrSecrets(next), arrSecrets(stored)); err != nil {
				return fmt.Errorf("arr %q: %w", next.Name, err)
			}
			return nil
		},
	}
}

func providerRules() itemRules[config.UsenetProvider] {
	return itemRules[config.UsenetProvider]{
		tiers: []itemTier[config.UsenetProvider]{
			{key: func(p config.UsenetProvider) string {
				if p.Host == "" {
					return ""
				}
				return p.ID()
			}},
			{key: func(p config.UsenetProvider) string { return p.Host }},
		},
		redacted: func(p config.UsenetProvider) bool { return carriesPlaceholder(providerSecrets(&p)) },
		restore: func(next, stored *config.UsenetProvider) error {
			if err := restoreRefs(providerSecrets(next), providerSecrets(stored)); err != nil {
				return fmt.Errorf("usenet provider %q: %w", next.Host, err)
			}
			return nil
		},
	}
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
