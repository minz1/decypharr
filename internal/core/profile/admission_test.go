package profile_test

import (
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

func TestDownloadDir(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		root, category, id, want string
	}{
		"plain":                  {"/downloads", "tv", "01J", "/downloads/tv/01J"},
		"trailing slash":         {"/data/downloads/", "tv shows", "01J", "/data/downloads/tv shows/01J"},
		"no root":                {"", "tv", "01J", ""},
		"relative root":          {"downloads", "tv", "01J", ""},
		"filesystem root":        {"/", "tv", "01J", ""},
		"root cleaned to /":      {"/./", "tv", "01J", ""},
		"climbing root":          {"/downloads/../etc", "tv", "01J", ""},
		"NUL in root":            {"/down\x00loads", "tv", "01J", ""},
		"newline in root":        {"/down\nloads", "tv", "01J", ""},
		"no category":            {"/downloads", "", "01J", ""},
		"nested category":        {"/downloads", "tv/anime", "01J", ""},
		"climbing category":      {"/downloads", "..", "01J", ""},
		"no id":                  {"/downloads", "tv", "", ""},
		"current directory id":   {"/downloads", "tv", ".", ""},
		"climbing id":            {"/downloads", "tv", "..", ""},
		"slash in id":            {"/downloads", "tv", "a/b", ""},
		"absolute id":            {"/downloads", "tv", "/etc", ""},
		"backslash in id":        {"/downloads", "tv", `a\b`, ""},
		"NUL in id":              {"/downloads", "tv", "a\x00", ""},
		"control in id":          {"/downloads", "tv", "a\x1fb", ""},
		"unicode control in id":  {"/downloads", "tv", "a\u0085b", ""},
		"padded id":              {"/downloads", "tv", "01J ", ""},
		"dots inside id allowed": {"/downloads", "tv", "a..b", "/downloads/tv/a..b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := profile.DownloadDir(tc.root, tc.category, tc.id)
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Errorf("DownloadDir = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestAdmitFreezesTheProfile(t *testing.T) {
	t.Parallel()
	no := false
	owned := profile.Admission{
		ProfileName: "sonarr", Category: "tv", DownloadAction: profile.ActionSymlink, DownloadUncached: true,
		OwningArr: "sonarr", DownloadDir: "/downloads/tv/g",
	}
	manual, overridden := owned, owned
	manual.OwningArr, manual.Manual = "", true
	overridden.DownloadAction, overridden.DownloadUncached = profile.ActionDownload, false
	unowned := profile.Admission{
		ProfileName: "bindery", Category: "books", DownloadAction: profile.ActionDownload,
		DownloadDir: "/downloads/books/g",
	}
	for name, tc := range map[string]struct {
		from profile.Profile
		edit func(*profile.AdmissionRequest)
		want profile.Admission
	}{
		"arr profile": {sonarr(), func(*profile.AdmissionRequest) {}, owned},
		"manual":      {sonarr(), func(r *profile.AdmissionRequest) { r.Manual = true }, manual},
		"without arr": {books(), func(*profile.AdmissionRequest) {}, unowned},
		"overridden": {sonarr(), func(r *profile.AdmissionRequest) {
			r.DownloadAction, r.DownloadUncached = profile.ActionDownload, &no
		}, overridden},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			request := profile.AdmissionRequest{DownloadRoot: "/downloads", GrabID: "g"}
			tc.edit(&request)
			got, err := tc.from.Admit(request)
			if err != nil || got != tc.want {
				t.Errorf("Admit = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestAdmitRefusesAnUnsafeRequest(t *testing.T) {
	t.Parallel()
	for name, request := range map[string]profile.AdmissionRequest{
		"no root":        {GrabID: "g"},
		"no id":          {DownloadRoot: "/downloads"},
		"unknown action": {DownloadRoot: "/downloads", GrabID: "g", DownloadAction: "copy"},
	} {
		if got, err := sonarr().Admit(request); err == nil || got != (profile.Admission{}) {
			t.Errorf("%s: Admit = %+v, %v; want a refusal", name, got, err)
		}
	}
}

func TestAdmissionValidate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit func(*profile.Admission)
		want string
	}{
		"valid":             {func(*profile.Admission) {}, ""},
		"no profile":        {func(a *profile.Admission) { a.ProfileName = "" }, "no profile name"},
		"no action":         {func(a *profile.Admission) { a.DownloadAction = "" }, "download action"},
		"owned and manual":  {func(a *profile.Admission) { a.Manual = true }, "manual grab"},
		"no category":       {func(a *profile.Admission) { a.Category = "" }, "category"},
		"no directory":      {func(a *profile.Admission) { a.DownloadDir = "" }, "download root"},
		"another grab":      {func(a *profile.Admission) { a.DownloadDir = "/downloads/tv/h" }, "does not end in"},
		"another category":  {func(a *profile.Admission) { a.DownloadDir = "/downloads/movies/g" }, "does not end in"},
		"the category":      {func(a *profile.Admission) { a.DownloadDir = "/downloads/tv" }, "download root"},
		"uncleaned":         {func(a *profile.Admission) { a.DownloadDir = "/downloads/tv/g/" }, "does not end in"},
		"relative":          {func(a *profile.Admission) { a.DownloadDir = "downloads/tv/g" }, "download root"},
		"no root around it": {func(a *profile.Admission) { a.DownloadDir = "/tv/g" }, "whole filesystem"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, err := sonarr().Admit(profile.AdmissionRequest{DownloadRoot: "/downloads", GrabID: "g"})
			if err != nil {
				t.Fatal(err)
			}
			tc.edit(&a)
			err = a.Validate("g")
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("Validate = %v, want %q", err, tc.want)
			}
		})
	}
}
