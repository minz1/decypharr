package types

import (
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSafeFilePath(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"Season 1/Episode 1.mkv":   "Season 1/Episode 1.mkv",
		"/Show/Episode.mkv":        "Show/Episode.mkv",
		"movie.mkv":                "movie.mkv",
		"Mission: Impossible.mkv":  "Mission: Impossible.mkv",
		"M:I-2.mkv":                "M_I-2.mkv",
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
		"C:foo":                    "C_foo",
		"show/d:ep.mkv":            "show/d_ep.mkv",
		`C:\c:x`:                   "c_x",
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
		"C:foo":             "C_foo",
	} {
		if got := SafeName(raw, "id1"); got != want {
			t.Errorf("SafeName(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := SafeName("..", ".."); got != "_" {
		t.Errorf("SafeName with a hostile id = %q", got)
	}
}

func TestAssignNames(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("d", nameLimit) + "/same.mkv"
	for name, tc := range map[string]struct{ paths, want []string }{
		"unique base names stay": {
			paths: []string{"a/one.mkv", "b/two.mkv"},
			want:  []string{"one.mkv", "two.mkv"},
		},
		"shared base names are flattened": {
			paths: []string{"Season 1/Ep 1.mkv", "Season 2/Ep 1.mkv", "Season 2/Ep 2.mkv"},
			want:  []string{"Season 1 - Ep 1.mkv", "Season 2 - Ep 1.mkv", "Ep 2.mkv"},
		},
		"a root file keeps its name": {
			paths: []string{"Ep.mkv", "Extras/Ep.mkv"},
			want:  []string{"Ep.mkv", "Extras - Ep.mkv"},
		},
		"a flattened name never takes a real one": {
			paths: []string{"A/x.mkv", "B/x.mkv", "A - x.mkv"},
			want:  []string{"A - x (2).mkv", "B - x.mkv", "A - x.mkv"},
		},
		"equal paths are numbered": {
			paths: []string{"x.mkv", "x.mkv", "x.mkv"},
			want:  []string{"x.mkv", "x (2).mkv", "x (3).mkv"},
		},
		"an overlong path is not flattened": {
			paths: []string{long, "e/same.mkv"},
			want:  []string{"same.mkv", "e - same.mkv"},
		},
	} {
		files := make([]File, len(tc.paths))
		for i, filePath := range tc.paths {
			files[i].Path = filePath
		}
		AssignNames(files)
		for i, file := range files {
			if file.Name != tc.want[i] || file.Path != tc.paths[i] {
				t.Errorf("%s: %q is named %q, want %q", name, tc.paths[i], file.Name, tc.want[i])
			}
		}
	}
}

func TestAssignNamesBoundsMaxLengthCollisions(t *testing.T) {
	t.Parallel()
	base := strings.Repeat("a", nameLimit-len(".mkv")) + ".mkv"
	utf8Base := strings.Repeat("あ", (nameLimit-len(".mkv"))/3) + ".mkv"
	for name, paths := range map[string][]string{
		"ascii 255-byte duplicate": {"A/" + base, "B/" + base, "C/" + base},
		"utf8 255-byte duplicate":  {"A/" + utf8Base, "B/" + utf8Base},
	} {
		files := make([]File, len(paths))
		for i, p := range paths {
			files[i].Path = p
		}
		AssignNames(files)
		seen := make(map[string]bool, len(files))
		for _, file := range files {
			if len(file.Name) > nameLimit {
				t.Errorf("%s: len(%q) = %d, exceeds %d", name, file.Name, len(file.Name), nameLimit)
			}
			if !utf8.ValidString(file.Name) {
				t.Errorf("%s: %q is not valid UTF-8", name, file.Name)
			}
			if seen[file.Name] {
				t.Errorf("%s: duplicate assigned name %q", name, file.Name)
			}
			seen[file.Name] = true
		}
	}
}
