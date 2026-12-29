package profile_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

func sonarr() profile.Profile {
	return profile.Profile{
		Name: "sonarr", Category: "tv", DownloadAction: profile.ActionSymlink, DownloadUncached: true,
		Arr: &profile.ArrConfig{
			Type: profile.ArrSonarr, Host: "http://127.0.0.1:8989", APIKeyEnv: "SONARR_KEY",
			AutoFailBadReleases: true, ImportWebhook: true,
		},
	}
}

func books() profile.Profile {
	return profile.Profile{Name: "bindery", Category: "books", DownloadAction: profile.ActionDownload}
}

func TestConfigShape(t *testing.T) {
	t.Parallel()
	const config = `[
		{"name": "sonarr", "category": "tv", "download_action": "symlink", "download_uncached": true,
		 "arr": {"type": "sonarr", "host": "http://127.0.0.1:8989", "api_key_env": "SONARR_KEY",
		         "auto_fail_bad_releases": true, "import_webhook": true}},
		{"name": "bindery", "category": "books", "download_action": "download", "download_uncached": false}
	]`
	var got []profile.Profile
	decoder := json.NewDecoder(strings.NewReader(config))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Arr == nil || *got[0].Arr != *sonarr().Arr || got[1] != books() {
		t.Fatalf("decoded %+v", got)
	}
	got[0].Arr = nil
	want := sonarr()
	want.Arr = nil
	if got[0] != want {
		t.Fatalf("decoded %+v, want %+v", got[0], want)
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit func(*profile.Profile)
		want string
	}{
		"valid":               {func(*profile.Profile) {}, ""},
		"without an arr":      {func(p *profile.Profile) { p.Arr = nil }, ""},
		"nested category":     {func(p *profile.Profile) { p.Category = "tv/anime" }, "category"},
		"backslash category":  {func(p *profile.Profile) { p.Category = `tv\anime` }, "category"},
		"NUL in category":     {func(p *profile.Profile) { p.Category = "tv\x00" }, "category"},
		"newline in category": {func(p *profile.Profile) { p.Category = "t\nv" }, "category"},
		"DEL in category":     {func(p *profile.Profile) { p.Category = "t\x7fv" }, "category"},
		"parent itself":       {func(p *profile.Profile) { p.Category = ".." }, "category"},
		"spaced category":     {func(p *profile.Profile) { p.Category = "tv shows" }, ""},
		"download":            {func(p *profile.Profile) { p.DownloadAction = "download" }, ""},
		"strm":                {func(p *profile.Profile) { p.DownloadAction = "strm" }, ""},
		"none":                {func(p *profile.Profile) { p.DownloadAction = "none" }, ""},
		"radarr over https":   {func(p *profile.Profile) { p.Arr.Type, p.Arr.Host = "radarr", "https://r/base" }, ""},
		"lidarr":              {func(p *profile.Profile) { p.Arr.Type = "lidarr" }, ""},
		"readarr":             {func(p *profile.Profile) { p.Arr.Type = "readarr" }, ""},
		"no name":             {func(p *profile.Profile) { p.Name = "" }, "name is required"},
		"padded name":         {func(p *profile.Profile) { p.Name = "sonarr " }, "name is required"},
		"no category":         {func(p *profile.Profile) { p.Category = "" }, "category"},
		"padded category":     {func(p *profile.Profile) { p.Category = " tv" }, "category"},
		"current directory":   {func(p *profile.Profile) { p.Category = "." }, "category"},
		"parent directory":    {func(p *profile.Profile) { p.Category = "../tv" }, "category"},
		"absolute category":   {func(p *profile.Profile) { p.Category = "/tv" }, "category"},
		"uncleaned category":  {func(p *profile.Profile) { p.Category = "tv/" }, "category"},
		"no action":           {func(p *profile.Profile) { p.DownloadAction = "" }, "download_action"},
		"unknown action":      {func(p *profile.Profile) { p.DownloadAction = "Symlink" }, "download_action"},
		"no arr type":         {func(p *profile.Profile) { p.Arr.Type = "" }, "arr.type"},
		"unknown arr type":    {func(p *profile.Profile) { p.Arr.Type = "sonar" }, "arr.type"},
		"no arr host":         {func(p *profile.Profile) { p.Arr.Host = "" }, "arr.host"},
		"arr host, no scheme": {func(p *profile.Profile) { p.Arr.Host = "127.0.0.1:8989" }, "arr.host"},
		"arr host, ftp":       {func(p *profile.Profile) { p.Arr.Host = "ftp://sonarr" }, "arr.host"},
		"arr host, only path": {func(p *profile.Profile) { p.Arr.Host = "http:///sonarr" }, "arr.host"},
		"arr host, only port": {func(p *profile.Profile) { p.Arr.Host = "http://:8989" }, "arr.host"},
		"no arr key":          {func(p *profile.Profile) { p.Arr.APIKeyEnv = "" }, "arr.api_key_env"},
		"padded arr key":      {func(p *profile.Profile) { p.Arr.APIKeyEnv = " SONARR_KEY " }, "arr.api_key_env"},
		"padded inline key":   {func(p *profile.Profile) { p.Arr.APIKey = " key " }, "arr.api_key"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := sonarr()
			tc.edit(&p)
			err := p.Validate()
			if (err == nil) != (tc.want == "") {
				t.Fatalf("Validate = %v, want an error naming %q", err, tc.want)
			}
			if err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Validate = %v, want it to name %q", err, tc.want)
			}
		})
	}
}

func TestRegistryRefusesDuplicatesAndInvalidProfiles(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit func(*profile.Profile)
		want string
	}{
		"name":          {func(p *profile.Profile) { p.Name = "Sonarr" }, `profiles[1] "Sonarr": name is already used`},
		"category":      {func(p *profile.Profile) { p.Category = "TV" }, `category "TV" is already used`},
		"folded name":   {func(p *profile.Profile) { p.Name = "\u017fonarr" }, "name is already used"},
		"invalid entry": {func(p *profile.Profile) { p.DownloadAction = "" }, `profiles[1] "bindery": download_action`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			second := books()
			tc.edit(&second)
			registry, err := profile.NewRegistry([]profile.Profile{sonarr(), second})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NewRegistry = %v, want %q", err, tc.want)
			}
			if len(registry.Profiles()) != 0 {
				t.Errorf("a refused registry holds %+v", registry.Profiles())
			}
		})
	}
}

func TestRegistryLookups(t *testing.T) {
	t.Parallel()
	registry, err := profile.NewRegistry([]profile.Profile{sonarr(), books()})
	if err != nil {
		t.Fatal(err)
	}
	if got := registry.Categories(); !slices.Equal(got, []string{"tv", "books"}) {
		t.Errorf("Categories = %q, want the configured order", got)
	}
	if got, ok := registry.ByName("bindery"); !ok || got != books() {
		t.Errorf("ByName = %+v, %v", got, ok)
	}
	if got, ok := registry.ByCategory("books"); !ok || got != books() {
		t.Errorf("ByCategory = %+v, %v", got, ok)
	}
	if got, ok := registry.ByName("books"); ok {
		t.Errorf("ByName found a category: %+v", got)
	}
	if got, ok := registry.ByCategory("bindery"); ok {
		t.Errorf("ByCategory found a name: %+v", got)
	}
}

func TestRegistrySharesNoMemory(t *testing.T) {
	t.Parallel()
	input := []profile.Profile{sonarr()}
	registry, err := profile.NewRegistry(input)
	if err != nil {
		t.Fatal(err)
	}
	named, _ := registry.ByName("sonarr")
	categorized, _ := registry.ByCategory("tv")
	listed := registry.Profiles()
	for _, p := range []profile.Profile{input[0], named, categorized, listed[0]} {
		p.Arr.Host = "http://elsewhere"
	}
	listed[0].Name = "renamed"
	got, ok := registry.ByName("sonarr")
	if !ok || *got.Arr != *sonarr().Arr {
		t.Errorf("the registry changed through a copy: %+v, %v", got, ok)
	}
}

func TestRegistryLookupsIgnoreCase(t *testing.T) {
	t.Parallel()
	registry, err := profile.NewRegistry([]profile.Profile{sonarr(), books()})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := registry.ByName("Bindery"); !ok || got != books() {
		t.Errorf("ByName = %+v, %v", got, ok)
	}
	if got, ok := registry.ByCategory("BOOKS"); !ok || got != books() {
		t.Errorf("ByCategory = %+v, %v", got, ok)
	}
}

func TestRegistryRoundTripsThroughJSON(t *testing.T) {
	t.Parallel()
	registry, err := profile.NewRegistry([]profile.Profile{sonarr(), books()})
	if err != nil {
		t.Fatal(err)
	}
	type config struct {
		Profiles profile.Registry `json:"profiles"`
	}
	text, err := json.Marshal(config{Profiles: registry})
	if err != nil {
		t.Fatal(err)
	}
	var got config
	if err = json.Unmarshal(text, &got); err != nil {
		t.Fatal(err)
	}
	if again, marshalErr := json.Marshal(got); marshalErr != nil || string(again) != string(text) {
		t.Errorf("%s became %s, %v", text, again, marshalErr)
	}
	if p, ok := got.Profiles.ByName("sonarr"); !ok || *p.Arr != *sonarr().Arr {
		t.Errorf("decoded sonarr = %+v, %v", p, ok)
	}
}

func TestDecodeRegistryRefusesWhatItCannotTrust(t *testing.T) {
	t.Parallel()
	const valid = `{"name": "bindery", "category": "books", "download_action": "download", "download_uncached": false}`
	if got, err := profile.DecodeRegistry([]byte("[" + valid + "]\n")); err != nil || len(got.Profiles()) != 1 {
		t.Fatalf("DecodeRegistry = %+v, %v", got, err)
	}
	for name, tc := range map[string]struct{ text, want string }{
		"nothing":       {"", "decode the profiles"},
		"an object":     {valid, "decode the profiles"},
		"unknown field": {`[{"name": "a", "retries": 3}]`, `"retries"`},
		"unknown arr field": {
			`[{"name": "a", "arr": {"api_token": "secret"}}]`, `"api_token"`,
		},
		"trailing data": {"[" + valid + "] []", "more data"},
		"invalid":       {`[{"name": "a", "category": "../a", "download_action": "download"}]`, "category"},
		"duplicate":     {"[" + valid + "," + valid + "]", "already used"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kept, err := profile.NewRegistry([]profile.Profile{sonarr()})
			if err != nil {
				t.Fatal(err)
			}
			if err = kept.UnmarshalJSON([]byte(tc.text)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("UnmarshalJSON = %v, want %q", err, tc.want)
			}
			if got := kept.Categories(); !slices.Equal(got, []string{"tv"}) {
				t.Errorf("a refused decode left %q", got)
			}
		})
	}
}

func TestTheArrKeyComesFromTheProfileOrTheEnvironment(t *testing.T) {
	t.Parallel()
	lookup := func(name string) string { return map[string]string{"SONARR_KEY": " from-env\n"}[name] }
	for name, tc := range map[string]struct {
		arr  profile.ArrConfig
		want string
	}{
		"inline":         {profile.ArrConfig{APIKey: "inline"}, "inline"},
		"named":          {profile.ArrConfig{APIKeyEnv: "SONARR_KEY"}, "from-env"},
		"named wins":     {profile.ArrConfig{APIKeyEnv: "SONARR_KEY", APIKey: "inline"}, "from-env"},
		"named is unset": {profile.ArrConfig{APIKeyEnv: "OTHER", APIKey: "inline"}, "inline"},
		"unset":          {profile.ArrConfig{APIKeyEnv: "OTHER"}, ""},
		"nothing named":  {profile.ArrConfig{}, ""},
	} {
		if got := tc.arr.Key(lookup); got != tc.want {
			t.Errorf("%s: Key = %q, want %q", name, got, tc.want)
		}
	}
	if got := (profile.ArrConfig{APIKeyEnv: "SONARR_KEY"}).Key(nil); got != "" {
		t.Errorf("Key without an environment = %q", got)
	}
}
