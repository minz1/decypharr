package archtest_test

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func writeFile(tb testing.TB, root, name, content string) {
	tb.Helper()
	full := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		tb.Fatal(err)
	}
}

func TestLoadDirListsTheRepositoryFiles(t *testing.T) {
	t.Parallel()
	layouts := map[string]func(testing.TB, string){
		"unpacked archive": func(testing.TB, string) {},
		"git checkout": func(tb testing.TB, root string) {
			tb.Helper()
			git(tb, root, "init", "--quiet")
			git(tb, root, "-c", "core.excludesFile="+os.DevNull, "add", "--all")
			writeFile(tb, root, assetDir+".placeholder", "changed after staging")
			writeFile(tb, root, "untracked.nzb", "<nzb/>")
		},
	}
	for name, prepare := range layouts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeFile(t, root, ".gitignore", "node_modules/\n")
			writeFile(t, root, assetDir+".placeholder", "")
			writeFile(t, root, assetDir+"vite/app.js", "built")
			writeFile(t, root, ".hidden/release.nzb", "<nzb/>")
			writeFile(t, root, "node_modules/x/dependency.nzb", "<nzb/>")
			prepare(t, root)
			want := map[string]string{
				".gitignore":              "",
				assetDir + ".placeholder": digest(nil),
				assetDir + "vite/app.js":  digest([]byte("built")),
				".hidden/release.nzb":     digest([]byte("<nzb/>")),
			}
			if got := loadDir(t, root).tracked; !maps.Equal(got, want) {
				t.Errorf("loadDir listed %v, want %v", got, want)
			}
		})
	}
}
