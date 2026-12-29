package archtest_test

import (
	"errors"
	"go/ast"
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

const (
	coreDir    = "internal/core/"
	adapterDir = "internal/v3/"
)

func under(name string, dirs ...string) bool {
	return slices.ContainsFunc(dirs, func(dir string) bool { return strings.HasPrefix(name, dir) })
}

type standardLibrary struct {
	mu       sync.Mutex
	importer types.Importer
}

func newStandardLibrary() *standardLibrary {
	return &standardLibrary{importer: importer.ForCompiler(token.NewFileSet(), "gc", exportData)}
}

func exportData(importPath string) (io.ReadCloser, error) {
	name, err := exec.Command("go", "list", "-export", "-f", "{{.Export}}", "--", importPath).Output()
	if err != nil {
		return nil, err
	}
	return os.Open(strings.TrimSpace(string(name)))
}

type moduleImporter struct {
	tree   tree
	loaded map[string]*types.Package
}

func (m moduleImporter) Import(importPath string) (*types.Package, error) {
	dir, inModule := strings.CutPrefix(importPath, modulePath+"/")
	root, _, _ := strings.Cut(importPath, "/")
	switch {
	case !inModule && strings.Contains(root, "."):
		return nil, errors.ErrUnsupported
	case !inModule:
		return m.tree.standard.importer.Import(importPath)
	}
	pkg, seen := m.loaded[importPath]
	if !seen {
		m.loaded[importPath] = nil
		pkg = m.check(dir, true, nil)
		m.loaded[importPath] = pkg
	}
	if pkg == nil {
		return nil, errors.ErrUnsupported
	}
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
	t.standard.mu.Lock()
	defer t.standard.mu.Unlock()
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

type use struct {
	call    *ast.CallExpr
	chained bool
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
			call := calls[n]
			if readsError(info, n, use{call, call != nil && chained[call]}) {
				return "error " + n.Sel.Name + " read; branch on a sealed outcome"
			}
		}
		return ""
	}))
}

func readsError(info *types.Info, sel *ast.SelectorExpr, u use) bool {
	name := sel.Sel.Name
	if name != "Error" && name != "Unwrap" {
		return false
	}
	if ident, ok := sel.X.(*ast.Ident); ok {
		if _, isPackage := info.Uses[ident].(*types.PkgName); isPackage {
			return false
		}
	}
	if typ := info.TypeOf(sel.X); known(typ) {
		if isError(typ) || isError(types.NewPointer(typ)) {
			return true
		}
		return name == "Unwrap" && unwrapsError(typ)
	}
	switch {
	case u.call != nil && len(u.call.Args) > 0:
		return false
	case name == "Unwrap":
		return u.call != nil
	}
	return !u.chained
}

func unwrapsError(typ types.Type) bool {
	obj, _, _ := types.LookupFieldOrMethod(typ, true, nil, "Unwrap")
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return false
	}
	res := sig.Results().At(0).Type()
	if isError(res) {
		return true
	}
	slice, ok := res.(*types.Slice)
	return ok && isError(slice.Elem())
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

func verdictDecodeGuard(t tree) []string {
	t.standard.mu.Lock()
	defer t.standard.mu.Unlock()
	guarded := t.sources(func(name string) bool {
		return isProduction(name) && under(name, coreDir, adapterDir) &&
			!under(name, coreDir+"store/", coreDir+"outbox/", coreDir+"outcome/")
	})
	packages := moduleImporter{t, map[string]*types.Package{}}
	infos := map[string]*types.Info{}
	var out []string
	for _, s := range guarded {
		dir := path.Dir(s.name)
		if infos[dir] == nil {
			infos[dir] = &types.Info{
				Types: map[ast.Expr]types.TypeAndValue{},
				Defs:  map[*ast.Ident]types.Object{},
				Uses:  map[*ast.Ident]types.Object{},
			}
			packages.check(dir, false, infos[dir])
		}
		out = append(out, verdictDecodes(s, infos[dir])...)
	}
	return out
}

func verdictDecodes(s source, info *types.Info) []string {
	return messages(inspect([]source{s}, func(s source, node ast.Node) string {
		switch n := node.(type) {
		case *ast.SelectorExpr:
			if n.Sel.Name == "UnmarshalText" && holdsReleaseVerdict(info.TypeOf(n.X)) {
				return "ReleaseVerdict.UnmarshalText outside store/outbox; mint verdicts from sealed evidence"
			}
		case *ast.CallExpr:
			sel, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr)
			if !ok || selected(s, sel, "encoding/json", "Unmarshal") == "" || len(n.Args) < 2 {
				return ""
			}
			if holdsReleaseVerdict(info.TypeOf(n.Args[1])) {
				return "json.Unmarshal into ReleaseVerdict outside store/outbox; mint verdicts from sealed evidence"
			}
		}
		return ""
	}))
}

func holdsReleaseVerdict(typ types.Type) bool {
	if !known(typ) {
		return false
	}
	typ = types.Unalias(typ)
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = types.Unalias(ptr.Elem())
	}
	named, ok := typ.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Name() == "ReleaseVerdict" &&
		named.Obj().Pkg().Path() == modulePath+"/internal/core/outcome/internal/sealed"
}

func destructiveCallGuard(t tree) []string {
	guarded := t.sources(func(name string) bool {
		return isProduction(name) && under(name, coreDir, adapterDir) && !under(name, coreDir+"outbox/")
	})
	var out []string
	for _, s := range guarded {
		for _, decl := range s.file.Decls {
			owner := ""
			if fn, ok := decl.(*ast.FuncDecl); ok {
				owner = fn.Name.Name
			}
			ast.Inspect(decl, func(node ast.Node) bool {
				if name := destructive(node); name != "" && (name != owner || !implements(s.name, name)) {
					out = append(out, s.at(node)+": "+name+
						" outside the outbox; return an intent and let internal/core/outbox execute it")
				}
				return true
			})
		}
	}
	return out
}

func implements(file, method string) bool {
	switch method {
	case "DeleteTorrent":
		return under(file, coreDir+"provider/")
	case "BlocklistAndFail", "FailGrab", "DeleteEpisodeFile":
		return under(file, coreDir+"arr/")
	}
	return false
}

func destructive(node ast.Node) string {
	var name string
	switch n := node.(type) {
	case *ast.SelectorExpr:
		name = n.Sel.Name
	case *ast.CallExpr:
		if ident, ok := ast.Unparen(n.Fun).(*ast.Ident); ok {
			name = ident.Name
		}
	}
	methods := []string{"DeleteTorrent", "BlocklistAndFail", "FailGrab", "DeleteEpisodeFile", "RemoveAll"}
	if slices.Contains(methods, name) {
		return name
	}
	return ""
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
