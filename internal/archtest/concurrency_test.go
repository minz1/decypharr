package archtest_test

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path"
	"slices"
	"strings"
)

// governed are the files the concurrency rules apply to: everything except tests, package main, internal/task
// (which owns the goroutines and the root context) and test helpers (internal/testutil and packages named *test).
func governed(t tree) []source {
	all := t.sources(func(name string) bool {
		return isProduction(name) && !strings.HasPrefix(name, "internal/task/") &&
			!strings.HasPrefix(name, "internal/testutil/")
	})
	return slices.DeleteFunc(all, func(s source) bool {
		pkg := s.file.Name.Name
		return pkg == "main" || strings.HasSuffix(pkg, "test")
	})
}

func goroutineGuard(t tree) []string {
	return messages(inspect(governed(t), func(_ source, node ast.Node) string {
		if _, ok := node.(*ast.GoStmt); ok {
			return "bare go statement; start it through internal/task or a scoped sync.WaitGroup.Go"
		}
		return ""
	}))
}

func contextGuard(t tree) []string {
	return messages(inspect(governed(t), func(s source, node ast.Node) string {
		if call := selected(s, node, "context", "Background", "TODO"); call != "" {
			return call + "; derive the context from the caller or the owning task group"
		}
		return ""
	}))
}

// providerDeleteGuard keeps provider torrent deletion in one place: the holder decides when a torrent is deleted,
// and pkg/debrid implements the call. A DeleteTorrent call or method value of common.Client's two-argument shape
// anywhere else skips the holder's recount.
func providerDeleteGuard(t tree) []string {
	var found []string
	for _, s := range governed(t) {
		if strings.HasPrefix(s.name, "pkg/debrid/") || s.name == "pkg/manager/holder_actor.go" {
			continue
		}
		found = append(found, deleteSelectors(s)...)
	}
	return found
}

func deleteSelectors(s source) []string {
	var found []string
	managerCalls := make(map[*ast.SelectorExpr]bool)
	ast.Inspect(s.file, func(node ast.Node) bool {
		if call, ok := node.(*ast.CallExpr); ok && len(call.Args) != 2 {
			if sel, isSel := call.Fun.(*ast.SelectorExpr); isSel {
				managerCalls[sel] = true
			}
		}
		return true
	})
	ast.Inspect(s.file, func(node ast.Node) bool {
		sel, ok := node.(*ast.SelectorExpr)
		if ok && sel.Sel.Name == "DeleteTorrent" && !managerCalls[sel] {
			found = append(found, s.at(sel)+
				": DeleteTorrent on a provider client; release the torrent through the holder")
		}
		return true
	})
	return found
}

// keyedAskGuard reports every Ask call reachable from a function that takes a *keyed.Effects (a Handle method and
// its helpers, including the child functions they pass to Effects.Go and the functions wired into dependency
// fields), following calls and function values within the package. keyed.Ask refuses a call from a handler only
// when it carries the handler's own ctx, so an Ask with any other ctx blocks the key on itself until the timeout.
// Without type information a call into another package or on a local or parameter is not followed.
func keyedAskGuard(t tree) []string {
	packages := map[string][]*ast.File{}
	for _, s := range governed(t) {
		packages[path.Dir(s.name)] = append(packages[path.Dir(s.name)], s.file)
	}
	var found []string
	for _, dir := range slices.Sorted(maps.Keys(packages)) {
		files := packages[dir]
		decls, queue := handlerRoots(files)
		bound := fieldBindings(files, decls)
		seen := make(map[*ast.FuncDecl]bool)
		for len(queue) > 0 {
			fn := queue[0]
			queue = queue[1:]
			if !seen[fn] {
				seen[fn] = true
				queue = append(queue, scanForAsk(t.fset, fn, decls, bound, &found)...)
			}
		}
	}
	return found
}

// handlerRoots indexes a package's functions by name and returns those that take a *keyed.Effects.
func handlerRoots(files []*ast.File) (map[string][]*ast.FuncDecl, []*ast.FuncDecl) {
	decls := make(map[string][]*ast.FuncDecl)
	var roots []*ast.FuncDecl
	for _, file := range files {
		for _, d := range file.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				decls[fn.Name.Name] = append(decls[fn.Name.Name], fn)
				if takesEffects(fn) {
					roots = append(roots, fn)
				}
			}
		}
	}
	return decls, roots
}

func takesEffects(fn *ast.FuncDecl) bool {
	for _, field := range fn.Type.Params.List {
		if strings.Contains(types.ExprString(field.Type), "keyed.Effects[") {
			return true
		}
	}
	return false
}

// fieldBindings maps a field of a dependency struct (a composite literal of a type named *deps) to the package
// functions the literal stores in it (`fail: m.failLater`), so a handler calling a dependency field reaches the
// function wired into it.
func fieldBindings(files []*ast.File, decls map[string][]*ast.FuncDecl) map[string][]*ast.FuncDecl {
	bound := make(map[string][]*ast.FuncDecl)
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			lit, ok := node.(*ast.CompositeLit)
			if !ok || lit.Type == nil || !strings.HasSuffix(strings.ToLower(types.ExprString(lit.Type)), "deps") {
				return true
			}
			for _, elt := range lit.Elts {
				kv, isKV := elt.(*ast.KeyValueExpr)
				if !isKV {
					continue
				}
				if field, isIdent := kv.Key.(*ast.Ident); isIdent {
					bound[field.Name] = append(bound[field.Name], named(kv.Value, decls)...)
				}
			}
			return true
		})
	}
	return bound
}

// named are the package functions an expression names.
func named(expr ast.Expr, decls map[string][]*ast.FuncDecl) []*ast.FuncDecl {
	var out []*ast.FuncDecl
	ast.Inspect(expr, func(v ast.Node) bool {
		switch n := v.(type) {
		case *ast.SelectorExpr:
			out = append(out, decls[n.Sel.Name]...)
		case *ast.Ident:
			out = append(out, decls[n.Name]...)
		}
		return true
	})
	return out
}

// receiver is fn's receiver name and type name ("" for a function).
func receiver(fn *ast.FuncDecl) (string, string) {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return "", ""
	}
	field := fn.Recv.List[0]
	typ := field.Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	switch t := typ.(type) {
	case *ast.IndexExpr:
		typ = t.X
	case *ast.IndexListExpr:
		typ = t.X
	}
	name := ""
	if len(field.Names) > 0 {
		name = field.Names[0].Name
	}
	return name, types.ExprString(typ)
}

// methodsOf are the decls whose receiver type is typ.
func methodsOf(decls []*ast.FuncDecl, typ string) []*ast.FuncDecl {
	var out []*ast.FuncDecl
	for _, d := range decls {
		if _, t := receiver(d); t == typ {
			out = append(out, d)
		}
	}
	return out
}

// scanForAsk records every Ask selector in fn's body and returns the package functions fn names: a call or value on
// fn's receiver resolves to the receiver type's methods and the functions wired into its dependency fields, a
// selector on any other identifier (an import, a local, a parameter) to nothing, and a longer chain or a bare name
// to every package function of that name.
func scanForAsk(
	fset *token.FileSet,
	fn *ast.FuncDecl,
	decls, bound map[string][]*ast.FuncDecl,
	found *[]string,
) []*ast.FuncDecl {
	recvName, recvType := receiver(fn)
	var next []*ast.FuncDecl
	var visit func(ast.Node) bool
	visit = func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.SelectorExpr:
			if n.Sel.Name == "Ask" {
				*found = append(*found, fset.Position(n.Sel.Pos()).String()+": Ask in "+fn.Name.Name+
					", reachable from a keyed handler; send a message and handle the reply as one instead")
			}
			x, isIdent := n.X.(*ast.Ident)
			switch {
			case isIdent && recvName != "" && x.Name == recvName:
				next = append(next, methodsOf(decls[n.Sel.Name], recvType)...)
				next = append(next, bound[n.Sel.Name]...)
			case !isIdent:
				next = append(next, decls[n.Sel.Name]...)
				next = append(next, bound[n.Sel.Name]...)
				ast.Inspect(n.X, visit)
			}
			return false
		case *ast.Ident:
			next = append(next, decls[n.Name]...)
		}
		return true
	}
	ast.Inspect(fn.Body, visit)
	return next
}
