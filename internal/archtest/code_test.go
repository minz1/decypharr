package archtest_test

import (
	"errors"
	"go/ast"
	"go/types"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// appendstoreGuard keeps every appendstore behind internal/kvstore, whose ForEach works around appendstore's
// concurrent-scan race. A store opened directly would scan unguarded.
func appendstoreGuard(t tree) []string {
	outside := t.sources(func(name string) bool { return !strings.HasPrefix(name, "internal/kvstore/") })
	return messages(inspect(outside, func(s source, node ast.Node) string {
		if selected(s, node, appendstorePath, "Open") != "" {
			return "appendstore.Open; open stores with kvstore.Open"
		}
		return ""
	}))
}

func dotImportGuard(t tree) []string {
	guarded := []string{
		"context",
		"errors",
		"log",
		"net/http",
		"time",
		appendstorePath,
		modulePath + "/internal/nntp/answertest",
	}
	var out []string
	for _, s := range t.sources(isGo) {
		for _, spec := range s.file.Imports {
			if spec.Name != nil && spec.Name.Name == "." && slices.Contains(guarded, imported(spec)) {
				out = append(out, s.at(spec)+": dot import of "+imported(spec)+"; the guards need it qualified")
			}
		}
	}
	return out
}

func lintSkipGuard(t tree) []string {
	skip := regexp.MustCompile(
		`^//[/ \t]*nolint\b|^//\s*(lint:ignore|lint:file-ignore|revive:disable|exhaustive:ignore)\b|#nosec`,
	)
	var out []string
	for _, s := range t.sources(isGo) {
		for _, comment := range s.comments() {
			if skip.MatchString(comment.Text) {
				out = append(out, s.at(comment)+": lint skip; fix the code or the design")
			}
		}
	}
	return out
}

func tlsGuard(t tree) []string {
	return messages(inspect(t.sources(isProduction), func(_ source, node ast.Node) string {
		if ident, ok := node.(*ast.Ident); ok && ident.Name == "InsecureSkipVerify" {
			return "InsecureSkipVerify; verify the peer"
		}
		return ""
	}))
}

func sleepCall(s source, node ast.Node) string {
	if selected(s, node, "time", "Sleep") != "" {
		return "time.Sleep; wait on a timer, a channel or a context"
	}
	return ""
}

func sleepGuard(t tree) []string {
	return beyond(inspect(t.sources(isProduction), sleepCall), t.sleeps)
}

// bubbles are the function bodies that run on synctest's fake clock: a literal passed to synctest.Test, or a
// package function that is passed to it by name and used nowhere outside a bubble. A helper that a bubble merely
// calls is not proven to be one.
type bubbles map[ast.Node]bool

type testPackage struct {
	sources []source
	info    *types.Info
}

type noImports struct{}

func (noImports) Import(string) (*types.Package, error) { return nil, errors.ErrUnsupported }

func testPackages(tests []source) []testPackage {
	grouped := map[string][]source{}
	for _, s := range tests {
		key := path.Dir(s.name) + " " + s.file.Name.Name
		grouped[key] = append(grouped[key], s)
	}
	var out []testPackage
	for _, key := range slices.Sorted(maps.Keys(grouped)) {
		p := testPackage{
			grouped[key],
			&types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}},
		}
		files := make([]*ast.File, 0, len(p.sources))
		for _, s := range p.sources {
			files = append(files, s.file)
		}
		config := types.Config{Importer: noImports{}, Error: func(error) {}}
		_, _ = config.Check(key, p.sources[0].fset, files, p.info)
		out = append(out, p)
	}
	return out
}

func (p testPackage) funcs() map[types.Object]*ast.FuncDecl {
	out := map[types.Object]*ast.FuncDecl{}
	for _, s := range p.sources {
		for _, decl := range s.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				out[p.info.Defs[fn.Name]] = fn
			}
		}
	}
	return out
}

func (p testPackage) bubbles() bubbles {
	funcs := p.funcs()
	out := bubbles{}
	entries := map[*ast.Ident]bool{}
	for _, s := range p.sources {
		ast.Inspect(s.file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 || selected(s, call.Fun, "testing/synctest", "Test") == "" {
				return true
			}
			switch body := call.Args[1].(type) {
			case *ast.FuncLit:
				out[body] = true
			case *ast.Ident:
				if fn := funcs[p.info.Uses[body]]; fn != nil {
					out[fn] = true
					entries[body] = true
				}
			}
			return true
		})
	}
	for p.dropEscaped(out, funcs, entries) {
	}
	return out
}

func (p testPackage) dropEscaped(in bubbles, funcs map[types.Object]*ast.FuncDecl, entries map[*ast.Ident]bool) bool {
	dropped := false
	for _, s := range p.sources {
		ast.Inspect(s.file, func(node ast.Node) bool {
			if in[node] {
				return false
			}
			ident, ok := node.(*ast.Ident)
			if !ok || entries[ident] {
				return true
			}
			if fn := funcs[p.info.Uses[ident]]; fn != nil && in[fn] {
				delete(in, fn)
				dropped = true
			}
			return true
		})
	}
	return dropped
}

func testSleepGuard(t tree) []string {
	var hits []hit
	for _, p := range testPackages(t.sources(isTest)) {
		hits = append(hits, p.sleeps()...)
	}
	return beyond(hits, testSleeps())
}

func (p testPackage) sleeps() []hit {
	fake := p.bubbles()
	var hits []hit
	for _, s := range p.sources {
		ast.Inspect(s.file, func(node ast.Node) bool {
			if fake[node] {
				return false
			}
			if selected(s, node, "time", "Sleep") != "" {
				hits = append(hits, hit{s.name, s.at(node) + ": time.Sleep outside synctest.Test"})
			}
			return true
		})
	}
	return hits
}

func imported(spec *ast.ImportSpec) string {
	text, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return ""
	}
	return text
}

func stdLogGuard(t tree) []string {
	var out []string
	for _, s := range t.sources(func(name string) bool { return name != "main.go" }) {
		for _, spec := range s.file.Imports {
			if imported(spec) == "log" {
				out = append(out, s.at(spec)+": stdlib log outside main.go; log through zerolog or log/slog")
			}
		}
	}
	return out
}

func httpDefaultGuard(t tree) []string {
	cloneOnly := map[ast.Node]bool{}
	return messages(inspect(t.sources(isProduction), func(s source, node ast.Node) string {
		markCloneOnly(node, cloneOnly)
		if call := selected(s, node, "net/http", "DefaultClient", "Get", "Post", "PostForm", "Head"); call != "" {
			return call + " uses the default client, which has no timeout; use an owned http.Client"
		}
		if !cloneOnly[node] && selected(s, node, "net/http", "DefaultTransport") != "" {
			return "http.DefaultTransport is shared by the whole process; clone it or own a transport"
		}
		return ""
	}))
}

func markCloneOnly(node ast.Node, out map[ast.Node]bool) {
	switch n := node.(type) {
	case *ast.TypeAssertExpr:
		if only, ok := n.Type.(*ast.InterfaceType); ok && len(only.Methods.List) == 1 &&
			len(only.Methods.List[0].Names) == 1 && only.Methods.List[0].Names[0].Name == "Clone" {
			out[n.X] = true
		}
	case *ast.SelectorExpr:
		if assert, ok := n.X.(*ast.TypeAssertExpr); ok && n.Sel.Name == "Clone" {
			out[assert.X] = true
		}
	}
}

// answerGuard mirrors the depguard rules: only internal/nntp/answer.go and the answertest package construct NNTP
// proof answers, and only tests import answertest.
func answerGuard(t tree) []string {
	const (
		proof = modulePath + "/internal/nntp/internal/answer"
		fakes = modulePath + "/internal/nntp/answertest"
		home  = "internal/nntp/answer.go"
	)
	var out []string
	born := false
	for _, s := range t.sources(isProduction) {
		for _, spec := range s.file.Imports {
			switch target := imported(spec); {
			case target == fakes:
				out = append(out, s.at(spec)+": answertest builds NNTP proof answers for tests only")
			case target != proof:
			case s.name == home:
				born = true
			case !strings.HasPrefix(s.name, "internal/nntp/answertest/"):
				out = append(out, s.at(spec)+": only "+home+" constructs NNTP answers")
			}
		}
	}
	if !born {
		out = append(out, home+" no longer imports "+proof+", so this guard checks nothing")
	}
	return out
}

func testNameGuard(t tree) []string {
	var out []string
	for _, s := range t.sources(isTest) {
		base := path.Base(s.name)
		whiteBoxName := strings.HasSuffix(base, "_internal_test.go") || base == "export_test.go"
		blackBox := strings.HasSuffix(s.file.Name.Name, "_test")
		if whiteBoxName == blackBox {
			out = append(out, s.name+": package "+s.file.Name.Name+
				"; white-box tests are named *_internal_test.go or export_test.go, and only they")
		}
	}
	return out
}

func codegenGuard(t tree) []string {
	var hits []hit
	var out []string
	for _, s := range t.sources(isGo) {
		if ast.IsGenerated(s.file) {
			hits = append(hits, hit{s.name, s.name + ": generated code; no new codegen tools"})
		}
		for _, comment := range s.comments() {
			if strings.HasPrefix(comment.Text, "//go:generate") {
				out = append(out, s.at(comment)+": go:generate; hand-write small helpers")
			}
		}
	}
	return append(out, beyond(hits, generatedFiles())...)
}
