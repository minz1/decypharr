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
		"nul\x00.mkv", "Season 1/Episode 1.mkv",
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
			if !filepath.IsLocal(value) || value == "." || strings.ContainsAny(value, "\\\x00") {
				t.Errorf("file %+v can leave its directory", file)
			}
		}
		if strings.Contains(file.Name, "/") {
			t.Errorf("file name %q is not a single element", file.Name)
		}
	}
}
