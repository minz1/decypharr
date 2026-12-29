package profile

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
)

type DownloadAction string

const (
	ActionSymlink  DownloadAction = "symlink"
	ActionDownload DownloadAction = "download"
	ActionSTRM     DownloadAction = "strm"
	ActionNone     DownloadAction = "none"
)

func (a DownloadAction) Valid() bool {
	switch a {
	case ActionSymlink, ActionDownload, ActionSTRM, ActionNone:
		return true
	}
	return false
}

type ArrType string

const (
	ArrSonarr  ArrType = "sonarr"
	ArrRadarr  ArrType = "radarr"
	ArrLidarr  ArrType = "lidarr"
	ArrReadarr ArrType = "readarr"
)

func (t ArrType) Valid() bool {
	switch t {
	case ArrSonarr, ArrRadarr, ArrLidarr, ArrReadarr:
		return true
	}
	return false
}

type ArrConfig struct {
	Type                ArrType `json:"type"`
	Host                string  `json:"host"`
	APIKeyEnv           string  `json:"api_key_env"`
	AutoFailBadReleases bool    `json:"auto_fail_bad_releases"`
	ImportWebhook       bool    `json:"import_webhook"`
}

func (a ArrConfig) Validate() error {
	var problems []error
	if !a.Type.Valid() {
		problems = append(problems, fmt.Errorf("arr.type %q is not sonarr, radarr, lidarr or readarr", a.Type))
	}
	host, err := url.Parse(a.Host)
	if err != nil || host.Hostname() == "" || (host.Scheme != "http" && host.Scheme != "https") {
		problems = append(problems, errors.New("arr.host must be an absolute http or https URL"))
	}
	if a.APIKeyEnv == "" || a.APIKeyEnv != strings.TrimSpace(a.APIKeyEnv) {
		problems = append(problems, errors.New("arr.api_key_env is required and has no surrounding spaces"))
	}
	return errors.Join(problems...)
}

type Profile struct {
	Name             string         `json:"name"`
	Category         string         `json:"category"`
	DownloadAction   DownloadAction `json:"download_action"`
	DownloadUncached bool           `json:"download_uncached"`
	Arr              *ArrConfig     `json:"arr,omitempty"`
}

func (p Profile) Validate() error {
	var problems []error
	if p.Name == "" || p.Name != strings.TrimSpace(p.Name) {
		problems = append(problems, errors.New("name is required and has no surrounding spaces"))
	}
	if !directoryName(p.Category) {
		problems = append(problems, fmt.Errorf("category %q does not name a download subdirectory", p.Category))
	}
	if !p.DownloadAction.Valid() {
		problems = append(problems,
			fmt.Errorf("download_action %q is not symlink, download, strm or none", p.DownloadAction))
	}
	if p.Arr != nil {
		problems = append(problems, p.Arr.Validate())
	}
	return errors.Join(problems...)
}

func directoryName(category string) bool {
	unsafe := func(r rune) bool { return r < ' ' || r == '\x7f' || r == '/' || r == '\\' }
	return category != "." && category == strings.TrimSpace(category) &&
		!strings.ContainsFunc(category, unsafe) && filepath.IsLocal(category)
}

func (p Profile) clone() Profile {
	if p.Arr != nil {
		arr := *p.Arr
		p.Arr = &arr
	}
	return p
}

type Registry struct {
	profiles []Profile
}

func NewRegistry(profiles []Profile) (Registry, error) {
	var problems []error
	registry := Registry{profiles: make([]Profile, 0, len(profiles))}
	for i, p := range profiles {
		err := p.Validate()
		if _, taken := registry.ByName(p.Name); taken {
			err = errors.Join(err, errors.New("name is already used"))
		}
		if _, taken := registry.ByCategory(p.Category); taken {
			err = errors.Join(err, fmt.Errorf("category %q is already used", p.Category))
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("profiles[%d] %q: %w", i, p.Name, err))
		}
		registry.profiles = append(registry.profiles, p.clone())
	}
	if len(problems) > 0 {
		return Registry{}, errors.Join(problems...)
	}
	return registry, nil
}

func (r Registry) Profiles() []Profile {
	out := make([]Profile, 0, len(r.profiles))
	for _, p := range r.profiles {
		out = append(out, p.clone())
	}
	return out
}

func (r Registry) Categories() []string {
	out := make([]string, 0, len(r.profiles))
	for _, p := range r.profiles {
		out = append(out, p.Category)
	}
	return out
}

func (r Registry) ByName(name string) (Profile, bool) {
	return r.find(func(p Profile) bool { return strings.EqualFold(p.Name, name) })
}

func (r Registry) ByCategory(category string) (Profile, bool) {
	return r.find(func(p Profile) bool { return strings.EqualFold(p.Category, category) })
}

func (r Registry) find(match func(Profile) bool) (Profile, bool) {
	i := slices.IndexFunc(r.profiles, match)
	if i < 0 {
		return Profile{}, false
	}
	return r.profiles[i].clone(), true
}
