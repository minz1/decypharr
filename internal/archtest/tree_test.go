package archtest_test

import (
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
	moduleRoot = "../.."
	modulePath = "github.com/sirrobot01/decypharr"
)

// tree is what the guards read. tracked maps a path in the git index to its blob and is nil outside a git checkout.
type tree struct {
	fset      *token.FileSet
	files     map[string]*ast.File
	manifests map[string]string
	tracked   map[string]string
}

func emptyTree() tree {
	return tree{
		fset:      token.NewFileSet(),
		files:     map[string]*ast.File{},
		manifests: map[string]string{},
		tracked:   map[string]string{},
	}
}

func loadTree(tb testing.TB) tree {
	tb.Helper()
	t := emptyTree()
	err := filepath.WalkDir(moduleRoot, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(moduleRoot, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case entry.IsDir() && skipDir(rel, entry.Name()):
			return filepath.SkipDir
		case entry.IsDir():
			return nil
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
	t.tracked = trackedFiles(tb)
	return t
}

// skipDir leaves out hidden directories (.git), node_modules and the root vendor directory (nix's buildGoModule
// fills it before the tests run).
func skipDir(rel, name string) bool {
	return rel != "." && (strings.HasPrefix(name, ".") || name == "node_modules" || rel == "vendor")
}

func trackedFiles(tb testing.TB) map[string]string {
	tb.Helper()
	if _, err := os.Stat(filepath.Join(moduleRoot, ".git")); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	out, err := exec.CommandContext(tb.Context(), "git", "-C", moduleRoot, "ls-files", "-s", "-z").Output()
	if err != nil {
		tb.Fatalf("git ls-files: %v", err)
	}
	tracked := map[string]string{}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		if fields := strings.Fields(meta); ok && len(fields) > 1 {
			tracked[name] = fields[1]
		}
	}
	return tracked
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
		case spec.Path.Value != strconv.Quote(importPath):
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
