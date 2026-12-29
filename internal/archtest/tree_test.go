package archtest_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	moduleRoot      = "../.."
	modulePath      = "github.com/sirrobot01/decypharr"
	appendstorePath = "github.com/sirrobot01/appendstore"
	assetDir        = "pkg/server/assets/build/"
)

// tree is what the guards read. tracked lists the repository's files: the git index in a checkout, else every file
// of the source directory, as in a nix sandbox or an unpacked archive. A file whose content a guard judges carries
// its SHA-256; the rest carry "". sleeps is the production sleep allowlist, which a plant may extend.
type tree struct {
	fset      *token.FileSet
	files     map[string]*ast.File
	manifests map[string]string
	tracked   map[string]string
	sleeps    map[string]int
	standard  *standardLibrary
}

func emptyTree() tree {
	return tree{
		fset:      token.NewFileSet(),
		files:     map[string]*ast.File{},
		manifests: map[string]string{},
		tracked:   map[string]string{},
		sleeps:    productionSleeps(),
		standard:  newStandardLibrary(),
	}
}

func loadTree(tb testing.TB) tree {
	tb.Helper()
	return loadDir(tb, moduleRoot)
}

func walkFiles(root string, skip func(rel, name string) bool, visit func(rel, name string) error) error {
	return filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case entry.IsDir() && skip(rel, entry.Name()):
			return filepath.SkipDir
		case entry.IsDir():
			return nil
		}
		return visit(rel, name)
	})
}

func loadDir(tb testing.TB, root string) tree {
	tb.Helper()
	t := emptyTree()
	err := walkFiles(root, skipDir, func(rel, name string) error {
		switch {
		case rel == "go.mod" || rel == "package.json":
			data, readErr := os.ReadFile(name)
			t.manifests[rel] = string(data)
			return readErr
		case path.Ext(rel) == ".go":
			data, readErr := os.ReadFile(name)
			if readErr != nil {
				return readErr
			}
			return t.parse(rel, data)
		}
		return nil
	})
	if err != nil {
		tb.Fatal(err)
	}
	t.tracked = trackedFiles(tb, root)
	return t
}

// skipDir leaves out hidden directories (.git), node_modules and the root vendor directory (nix's buildGoModule
// fills it before the tests run).
func skipDir(rel, name string) bool {
	return rel != "." && (strings.HasPrefix(name, ".") || name == "node_modules" || rel == "vendor")
}

func isNZB(name string) bool { return strings.EqualFold(path.Ext(name), ".nzb") }

func judged(name string) bool { return isNZB(name) || strings.HasPrefix(name, assetDir) }

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func trackedFiles(tb testing.TB, root string) map[string]string {
	tb.Helper()
	switch _, err := os.Stat(filepath.Join(root, ".git")); {
	case errors.Is(err, fs.ErrNotExist):
		return archivedFiles(tb, root)
	case err != nil:
		tb.Fatal(err)
	}
	return indexedFiles(tb, root)
}

func archivedFiles(tb testing.TB, root string) map[string]string {
	tb.Helper()
	outside := func(rel, name string) bool { return name == ".git" || name == "node_modules" || rel == "vendor" }
	files := map[string]string{}
	err := walkFiles(root, outside, func(rel, name string) error {
		files[rel] = ""
		if !judged(rel) {
			return nil
		}
		data, err := os.ReadFile(name)
		files[rel] = digest(data)
		return err
	})
	if err != nil {
		tb.Fatal(err)
	}
	return files
}

func git(tb testing.TB, dir string, args ...string) []byte {
	tb.Helper()
	cmd := exec.CommandContext(tb.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") }),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		tb.Fatalf("git %v: %v", args, err)
	}
	return out
}

func indexedFiles(tb testing.TB, root string) map[string]string {
	tb.Helper()
	files := map[string]string{}
	for entry := range strings.SplitSeq(string(git(tb, root, "ls-files", "-s", "-z")), "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) < 2 {
			continue
		}
		files[name] = ""
		if judged(name) {
			files[name] = digest(git(tb, root, "cat-file", "blob", fields[1]))
		}
	}
	return files
}

func (t tree) parse(name string, src any) error {
	file, err := parser.ParseFile(t.fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	t.files[name] = file
	return err
}

func (t tree) clone() tree {
	return tree{
		fset:      t.fset,
		files:     maps.Clone(t.files),
		manifests: maps.Clone(t.manifests),
		tracked:   maps.Clone(t.tracked),
		sleeps:    maps.Clone(t.sleeps),
		standard:  t.standard,
	}
}

type source struct {
	name string
	fset *token.FileSet
	file *ast.File
}

func (t tree) sources(match func(string) bool) []source {
	var out []source
	for _, name := range slices.Sorted(maps.Keys(t.files)) {
		if match(name) {
			out = append(out, source{name, t.fset, t.files[name]})
		}
	}
	return out
}

func isGo(string) bool { return true }

func isTest(name string) bool { return strings.HasSuffix(name, "_test.go") }

func isProduction(name string) bool { return !isTest(name) }

func (s source) at(node ast.Node) string {
	return s.name + ":" + strconv.Itoa(s.fset.Position(node.Pos()).Line)
}

func (s source) importNames(importPath string) []string {
	var names []string
	for _, spec := range s.file.Imports {
		switch {
		case imported(spec) != importPath:
		case spec.Name != nil:
			names = append(names, spec.Name.Name)
		default:
			names = append(names, path.Base(importPath))
		}
	}
	return names
}

func (s source) comments() []*ast.Comment {
	var out []*ast.Comment
	for _, group := range s.file.Comments {
		out = append(out, group.List...)
	}
	return out
}

// selected is "pkg.Name" when node selects one of names from the package imported as importPath, else "".
func selected(s source, node ast.Node, importPath string, names ...string) string {
	sel, ok := node.(*ast.SelectorExpr)
	if !ok || !slices.Contains(names, sel.Sel.Name) {
		return ""
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || !slices.Contains(s.importNames(importPath), pkg.Name) {
		return ""
	}
	return path.Base(importPath) + "." + sel.Sel.Name
}

// hit is one occurrence of something an allowlist counts, under the key the allowlist uses.
type hit struct{ key, finding string }

// inspect reports, for every node of the sources, the finding check returns ("" for none).
func inspect(sources []source, check func(source, ast.Node) string) []hit {
	var out []hit
	for _, s := range sources {
		ast.Inspect(s.file, func(node ast.Node) bool {
			if node == nil {
				return false
			}
			if message := check(s, node); message != "" {
				out = append(out, hit{s.name, s.at(node) + ": " + message})
			}
			return true
		})
	}
	return out
}

func messages(hits []hit) []string {
	var out []string
	for _, h := range hits {
		out = append(out, h.finding)
	}
	return out
}
