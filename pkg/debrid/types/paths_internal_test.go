package types

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSafeFilePath(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"Season 1/Episode 1.mkv":   "Season 1/Episode 1.mkv",
		"/Show/Episode.mkv":        "Show/Episode.mkv",
		"movie.mkv":                "movie.mkv",
		"Mission: Impossible.mkv":  "Mission: Impossible.mkv",
		"M:I-2.mkv":                "M:I-2.mkv",
		"...And Justice.flac":      "...And Justice.flac",
		"../../etc/passwd":         "etc/passwd",
		"/etc/shadow":              "etc/shadow",
		"a/../../b.mkv":            "b.mkv",
		`..\evil.mkv`:              ".._evil.mkv",
		`C:\Windows\evil.mkv`:      "Windows_evil.mkv",
		"c:/x/y.mkv":               "x/y.mkv",
		"nul\x00byte.mkv":          "nul_byte.mkv",
		"a/./b//c.mkv":             "a/b/c.mkv",
		"":                         "file-7",
		".":                        "file-7",
		"..":                       "file-7",
		"../..":                    "file-7",
		"/":                        "file-7",
		"Season 1/../Season 2/":    "Season 2",
		"trailing/dir/..":          "trailing",
		"name with spaces/ ep.mkv": "name with spaces/ ep.mkv",
	} {
		got := SafeFilePath(raw, "7")
		if got != want {
			t.Errorf("SafeFilePath(%q) = %q, want %q", raw, got, want)
		}
		if !filepath.IsLocal(got) || strings.ContainsRune(got, 0) {
			t.Errorf("SafeFilePath(%q) = %q is not a local path", raw, got)
		}
	}
	if got := SafeFilePath("", "../../etc"); !filepath.IsLocal(got) || strings.Contains(got, "/") {
		t.Errorf("a hostile id escapes the fallback: %q", got)
	}
}

func TestSafeName(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"":                  "",
		"Some Show (2020)":  "Some Show (2020)",
		"AC/DC Discography": "AC_DC Discography",
		"../../etc":         ".._.._etc",
		`..\evil`:           ".._evil",
		"..":                "id1",
		".":                 "id1",
		"a\x00b":            "a_b",
	} {
		if got := SafeName(raw, "id1"); got != want {
			t.Errorf("SafeName(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := SafeName("..", ".."); got != "_" {
		t.Errorf("SafeName with a hostile id = %q", got)
	}
}
