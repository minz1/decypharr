package utils

import (
	"slices"
	"strings"
)

// RemoveItem returns a copy of s without any of values.
func RemoveItem[S ~[]E, E comparable](s S, values ...E) S {
	result := make(S, 0, len(s))
	for _, item := range s {
		if !slices.Contains(values, item) {
			result = append(result, item)
		}
	}
	return result
}

// Mask hides the middle of a secret for display, keeping a short prefix and
// suffix only when the secret is long enough to spare them.
func Mask(text string) string {
	const (
		longSecret  = 12 // show 8 leading and 4 trailing characters
		shortSecret = 8  // show 4 leading and 2 trailing characters
	)
	switch {
	case len(text) > longSecret:
		return text[:8] + "****" + text[len(text)-4:]
	case len(text) > shortSecret:
		return text[:4] + "****" + text[len(text)-2:]
	default:
		return "****"
	}
}

// MaskIdentity redacts usernames and email addresses for stats/debug output
// without leaking raw account identifiers.
func MaskIdentity(text string) string {
	const (
		shortLocalLen     = 2
		mediumIdentityLen = 4
		longIdentityLen   = 8
	)
	if text == "" {
		return ""
	}
	if local, domain, ok := strings.Cut(text, "@"); ok && domain != "" {
		runes := []rune(local)
		if len(runes) <= shortLocalLen {
			return "***@" + domain
		}
		return string(runes[:1]) + "***" + string(runes[len(runes)-1:]) + "@" + domain
	}
	runes := []rune(text)
	switch {
	case len(runes) > longIdentityLen:
		return string(runes[:2]) + "***" + string(runes[len(runes)-2:])
	case len(runes) > mediumIdentityLen:
		return string(runes[:1]) + "***" + string(runes[len(runes)-1:])
	default:
		return "***"
	}
}
