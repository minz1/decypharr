package archtest_test

import (
	"go/ast"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// appendstoreGuard keeps every appendstore behind internal/kvstore, whose ForEach works around appendstore's
// concurrent-scan race. A store opened directly would scan unguarded.
func appendstoreGuard(t tree) []string {
	outside := t.sources(func(name string) bool { return !strings.HasPrefix(name, "internal/kvstore/") })
	return messages(inspect(outside, func(_ source, node ast.Node) string {
		sel, ok := node.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Open" {
			return ""
		}
		if pkg, isIdent := sel.X.(*ast.Ident); isIdent && pkg.Name == "appendstore" {
			return "appendstore.Open; open stores with kvstore.Open"
		}
		return ""
	}))
}

func lintSkipGuard(t tree) []string {
	skip := regexp.MustCompile(`^//\s*(nolint|lint:ignore|lint:file-ignore|revive:disable|exhaustive:ignore)\b|#nosec`)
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
	return beyond(inspect(t.sources(isProduction), sleepCall), productionSleeps())
}

// bubbles are the function bodies that run on synctest's fake clock: a literal passed to synctest.Test, or a
// package function passed to it by name. A helper that a bubble merely calls is not proven to be one.
type bubbles struct {
	literals map[*ast.FuncLit]bool
	named    map[string]bool
}

func scope(s source, name string) string {
	return path.Dir(s.name) + " " + s.file.Name.Name + "." + name
}

func synctestBubbles(tests []source) bubbles {
	b := bubbles{map[*ast.FuncLit]bool{}, map[string]bool{}}
	for _, s := range tests {
		ast.Inspect(s.file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 || selected(s, call.Fun, "testing/synctest", "Test") == "" {
				return true
			}
			switch body := call.Args[1].(type) {
			case *ast.FuncLit:
				b.literals[body] = true
			case *ast.Ident:
				b.named[scope(s, body.Name)] = true
			}
			return true
		})
	}
	return b
}

func (b bubbles) holds(s source, node ast.Node) bool {
	switch n := node.(type) {
	case *ast.FuncLit:
		return b.literals[n]
	case *ast.FuncDecl:
		return n.Recv == nil && b.named[scope(s, n.Name.Name)]
	}
	return false
}

func testSleepGuard(t tree) []string {
	tests := t.sources(isTest)
	fake := synctestBubbles(tests)
	var hits []hit
	for _, s := range tests {
		ast.Inspect(s.file, func(node ast.Node) bool {
			if fake.holds(s, node) {
				return false
			}
			if selected(s, node, "time", "Sleep") != "" {
				hits = append(hits, hit{s.name, s.at(node) + ": time.Sleep outside synctest.Test"})
			}
			return true
		})
	}
	return beyond(hits, testSleeps())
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
	return messages(inspect(t.sources(isProduction), func(s source, node ast.Node) string {
		call := selected(s, node, "net/http", "DefaultClient", "Get", "Post", "PostForm", "Head")
		if call != "" {
			return call + " uses the default client, which has no timeout; use an owned http.Client"
		}
		return ""
	}))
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
