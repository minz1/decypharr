package commontest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func HostileFileNames() []string {
	return []string{
		"../../etc/passwd", "/etc/shadow", "a/../../b.mkv", `..\evil.mkv`, `C:\evil.mkv`, "..", ".", "",
		"nul\x00.mkv", "Season 1/Episode 1.mkv", "C:foo.mkv", "dir/d:bar.mkv",
	}
}

func AssertContained(t *testing.T, want int, files map[string]types.File) {
	t.Helper()
	if len(files) != want {
		t.Fatalf("%d files, want %d: %v", len(files), want, files)
	}
	for key, file := range files {
		if key != file.Name {
			t.Errorf("file %q is stored under %q", file.Name, key)
		}
		for _, value := range []string{file.Name, file.Path} {
			if !filepath.IsLocal(value) || value == "." || strings.ContainsAny(value, "\\\x00") || hasDrive(value) {
				t.Errorf("file %+v can leave its directory", file)
			}
		}
		if strings.Contains(file.Name, "/") {
			t.Errorf("file name %q is not a single element", file.Name)
		}
	}
}

func hasDrive(value string) bool {
	for element := range strings.SplitSeq(value, "/") {
		if len(element) > 1 && element[1] == ':' {
			return true
		}
	}
	return false
}

func DuplicateFileNames() []string {
	return []string{"Season 1/Ep 1.mkv", "Season 2/Ep 1.mkv", "Season 1/Ep 2.mkv", "Season 2/Ep 2.mkv"}
}

func AssertKeptApart(t *testing.T, files map[string]types.File) {
	t.Helper()
	names := DuplicateFileNames()
	AssertContained(t, len(names), files)
	for _, name := range names {
		flat := strings.ReplaceAll(name, "/", " - ")
		if file := files[flat]; file.Path != name {
			t.Errorf("files[%q] = %+v, want path %q", flat, file, name)
		}
	}
}
