package archtest_test

import (
	"errors"
	"go/ast"
	"go/types"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

const coreDir = "internal/core/"

func under(name string, dirs ...string) bool {
	return slices.ContainsFunc(dirs, func(dir string) bool { return strings.HasPrefix(name, dir) })
}

type moduleImporter struct {
	tree   tree
	loaded map[string]*types.Package
}

func (m moduleImporter) Import(importPath string) (*types.Package, error) {
	if pkg, seen := m.loaded[importPath]; seen {
		if pkg == nil {
			return nil, errors.ErrUnsupported
		}
		return pkg, nil
	}
	m.loaded[importPath] = nil
	dir, inModule := strings.CutPrefix(importPath, modulePath+"/")
	if !inModule {
		return nil, errors.ErrUnsupported
	}
	pkg := m.check(dir, true, nil)
	m.loaded[importPath] = pkg
	return pkg, nil
}

func (m moduleImporter) check(dir string, declarationsOnly bool, info *types.Info) *types.Package {
	var files []*ast.File
	for _, s := range m.tree.sources(isProduction) {
		if path.Dir(s.name) == dir {
			files = append(files, s.file)
		}
	}
	config := types.Config{Importer: m, IgnoreFuncBodies: declarationsOnly, Error: func(error) {}}
	pkg, _ := config.Check(modulePath+"/"+dir, m.tree.fset, files, info)
	return pkg
}

func errorChainGuard(t tree) []string {
	policy := t.sources(func(name string) bool {
		return isProduction(name) &&
			under(name, coreDir+"grab/", coreDir+"outbox/", coreDir+"usenet/verdict/")
	})
	packages := moduleImporter{t, map[string]*types.Package{}}
	infos := map[string]*types.Info{}
	var out []string
	for _, s := range policy {
		dir := path.Dir(s.name)
		if infos[dir] == nil {
			infos[dir] = &types.Info{
				Types: map[ast.Expr]types.TypeAndValue{},
				Defs:  map[*ast.Ident]types.Object{},
				Uses:  map[*ast.Ident]types.Object{},
			}
			packages.check(dir, false, infos[dir])
		}
		out = append(out, errorReads(s, infos[dir])...)
	}
	return out
}

func errorReads(s source, info *types.Info) []string {
	calls := map[ast.Expr]*ast.CallExpr{}
	chained := map[ast.Expr]bool{}
	return messages(inspect([]source{s}, func(s source, node ast.Node) string {
		switch n := node.(type) {
		case *ast.CallExpr:
			calls[ast.Unparen(n.Fun)] = n
		case *ast.TypeAssertExpr:
			if holdsError(info, n.X) {
				return "type assertion on a value that can hold an error; branch on a sealed outcome"
			}
		case *ast.SelectorExpr:
			chained[ast.Unparen(n.X)] = true
			if read := selected(s, n, "errors", "Is", "As", "AsType", "Unwrap"); read != "" {
				return read + "; branch on a sealed outcome"
			}
			if call := calls[n]; n.Sel.Name == "Error" && readsErrorText(info, n, call, call != nil && chained[call]) {
				return "error text read; branch on a sealed outcome"
			}
		}
		return ""
	}))
}

func readsErrorText(info *types.Info, sel *ast.SelectorExpr, call *ast.CallExpr, chained bool) bool {
	if typ := info.TypeOf(sel.X); known(typ) {
		return isError(typ) || isError(types.NewPointer(typ))
	}
	return call != nil && len(call.Args) == 0 && !chained
}

func holdsError(info *types.Info, operand ast.Expr) bool {
	typ := info.TypeOf(operand)
	return !known(typ) || isError(typ) || types.AssignableTo(types.Universe.Lookup("error").Type(), typ)
}

func known(typ types.Type) bool { return typ != nil && typ != types.Typ[types.Invalid] }

func isError(typ types.Type) bool {
	contract, ok := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
	return ok && types.Implements(typ, contract)
}

func destructiveCallGuard(t tree) []string {
	destructive := []string{"DeleteTorrent", "BlocklistAndFail", "DeleteEpisodeFile"}
	outside := t.sources(func(name string) bool {
		return isProduction(name) && under(name, coreDir) &&
			!under(name, coreDir+"outbox/", coreDir+"provider/", coreDir+"arr/")
	})
	return messages(inspect(outside, func(_ source, node ast.Node) string {
		var name string
		switch n := node.(type) {
		case *ast.SelectorExpr:
			name = n.Sel.Name
		case *ast.CallExpr:
			if ident, ok := ast.Unparen(n.Fun).(*ast.Ident); ok {
				name = ident.Name
			}
		}
		if slices.Contains(destructive, name) {
			return name + " outside the outbox; return an intent and let internal/core/outbox execute it"
		}
		return ""
	}))
}

func TestSealedOutcomeZeroValuesFailClosed(t *testing.T) {
	t.Parallel()
	var observation outcome.Observation
	var verdict outcome.ReleaseVerdict
	var answer nntp.Answer
	if observation.Kind() != outcome.ObsInvalid {
		t.Errorf("the zero observation is %v, want invalid", observation)
	}
	if verdict.Kind() != outcome.VerdictNone {
		t.Errorf("the zero verdict is %v, want none", verdict)
	}
	if answer.Kind() != nntp.AnswerNone {
		t.Errorf("the zero NNTP answer is %v, want none", answer)
	}
	if got := outcome.VerdictOnRelease(observation); got != verdict {
		t.Errorf("the zero observation condemns the release: %v", got)
	}
	acts := []outcome.ObservationKind{
		outcome.ObsReady, outcome.ObsConfirmedAbsent, outcome.ObsProviderRejected,
	}
	if slices.Contains(acts, observation.Kind()) {
		t.Errorf("the zero observation reads as %v", observation)
	}
	blocklists := []outcome.VerdictKind{outcome.VerdictArticlesMissing, outcome.VerdictProviderRejected}
	if slices.Contains(blocklists, verdict.Kind()) {
		t.Errorf("the zero verdict reads as %v", verdict)
	}
	if proofs := []nntp.AnswerKind{nntp.AnswerFound, nntp.AnswerMissing}; slices.Contains(proofs, answer.Kind()) {
		t.Errorf("the zero NNTP answer reads as %v", answer)
	}
}
