package server

import (
	"net"
	"net/url"
	"slices"
	"strings"
)

func parseURL(raw string) (*url.URL, string, error) {
	prefix := ""
	if !strings.Contains(raw, "://") {
		prefix = "http://"
	}
	parsed, err := url.Parse(prefix + raw)
	return parsed, prefix, err
}

func destination(raw string) string {
	parsed, _, err := parseURL(raw)
	if err != nil || parsed.Host == "" {
		return raw
	}
	scheme, port := strings.ToLower(parsed.Scheme), parsed.Port()
	if scheme == "http" && port == "80" || scheme == "https" && port == "443" {
		port = ""
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(parsed.Hostname()), port)
}

func sensitiveParam(name string) bool {
	return slices.Contains(strings.Fields("apikey api_key token pass password key secret auth"), strings.ToLower(name))
}

func editSecretParams(query string, edit func(name, value string) (string, error)) (string, error) {
	var edited strings.Builder
	for query != "" {
		pair, separator := query, ""
		if i := strings.IndexAny(query, "&;"); i >= 0 {
			pair, separator, query = query[:i], query[i:i+1], query[i+1:]
		} else {
			query = ""
		}
		key, value, found := strings.Cut(pair, "=")
		name, err := url.QueryUnescape(key)
		if err != nil {
			name = key
		}
		if found && value != "" && sensitiveParam(name) {
			if value, err = edit(strings.ToLower(name), value); err != nil {
				return "", err
			}
			pair = key + "=" + value
		}
		edited.WriteString(pair + separator)
	}
	return edited.String(), nil
}

func redactURL(raw string) string {
	parsed, prefix, err := parseURL(raw)
	if err != nil || parsed.Host == "" {
		if strings.ContainsAny(raw, "@?") {
			return redactedSecret
		}
		return raw
	}
	hidden := false
	query, err := editSecretParams(parsed.RawQuery, func(string, string) (string, error) {
		hidden = true
		return redactedSecret, nil
	})
	if err != nil {
		return redactedSecret
	}
	if parsed.User == nil && !hidden {
		return raw
	}
	userinfo := ""
	if parsed.User != nil {
		userinfo = redactedSecret
		if _, hasPassword := parsed.User.Password(); hasPassword {
			userinfo += ":" + redactedSecret
		}
		userinfo += "@"
	}
	parsed.User, parsed.RawQuery = nil, query
	return strings.TrimPrefix(strings.Replace(parsed.String(), "//", "//"+userinfo, 1), prefix)
}

func restoreURL(submitted, stored string) (string, error) {
	if !strings.Contains(submitted, redactedSecret) {
		return submitted, nil
	}
	if stored != "" && submitted == redactURL(stored) {
		return stored, nil
	}
	edited, prefix, editedErr := parseURL(submitted)
	old, _, oldErr := parseURL(stored)
	if stored == "" || editedErr != nil || oldErr != nil || destination(submitted) != destination(stored) {
		return "", missingSecret()
	}
	if err := restoreUserinfo(edited, old.User); err != nil {
		return "", err
	}
	query, err := restoreQuery(edited.RawQuery, old.RawQuery)
	if err != nil {
		return "", err
	}
	edited.RawQuery = query
	restored := strings.TrimPrefix(edited.String(), prefix)
	if strings.Contains(restored, redactedSecret) {
		return "", missingSecret()
	}
	return restored, nil
}

func restoreUserinfo(edited *url.URL, old *url.Userinfo) error {
	if edited.User == nil {
		return nil
	}
	name := edited.User.Username()
	password, hasPassword := edited.User.Password()
	if name != redactedSecret && password != redactedSecret {
		return nil
	}
	if old == nil {
		return missingSecret()
	}
	oldPassword, oldHasPassword := old.Password()
	if name == redactedSecret {
		name = old.Username()
	}
	switch {
	case !hasPassword && !oldHasPassword:
		edited.User = url.User(name)
		return nil
	case !hasPassword || password == redactedSecret && !oldHasPassword:
		return missingSecret()
	case password == redactedSecret:
		password = oldPassword
	}
	edited.User = url.UserPassword(name, password)
	return nil
}

func restoreQuery(edited, old string) (string, error) {
	kept := map[string][]string{}
	if _, err := editSecretParams(old, func(name, value string) (string, error) {
		kept[name] = append(kept[name], value)
		return value, nil
	}); err != nil {
		return "", err
	}
	return editSecretParams(edited, func(name, value string) (string, error) {
		original := ""
		if values := kept[name]; len(values) > 0 {
			original, kept[name] = values[0], values[1:]
		}
		switch {
		case value != redactedSecret:
			return value, nil
		case original == "":
			return "", missingSecret()
		}
		return original, nil
	})
}
