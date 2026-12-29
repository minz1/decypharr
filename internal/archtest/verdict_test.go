package archtest_test

import (
	"go/ast"
	"slices"
	"strings"
)

func goneVerdictSymbols() []string {
	return []string{
		"ContentMissingError", "SegmentHolesError", "VerdictOf", "joinedVerdict", "outcomeRuleErrorChain",
		"proofDoubt", "proofWithheldError", "untypedHoles", "verdictNode",
		"allowedAtAnySize", "proofNameAllowed", "refusesNamedFile", "refusesSample", "sampleNamed",
		"IsNotFoundEverywhere", "NotFoundEverywhereError", "isNoSuchArticle", "nntpError",
	}
}

func verdictSymbolsGuard(t tree) []string {
	gone := goneVerdictSymbols()
	return messages(inspect(t.sources(isGo), func(s source, node ast.Node) string {
		if ident, ok := node.(*ast.Ident); ok && slices.Contains(gone, ident.Name) {
			return ident.Name + " was deleted; fold a release verdict from proofs, never from an error"
		}
		if touchesUsenet(node) {
			return "Usenet.Touch was deleted"
		}
		if !strings.HasPrefix(s.name, "internal/core/usenet/") || isTest(s.name) {
			return ""
		}
		read := selected(s, node, modulePath+"/internal/nntp", "IsArticleNotFoundError", "IsYencDecodeError", "Error")
		if read == "" {
			return ""
		}
		return read + " in the NZB pipeline; branch on the nntp.Answer"
	}))
}

func touchesUsenet(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.FuncDecl:
		return n.Name.Name == "Touch" && n.Recv != nil && namesUsenet(n.Recv.List[0].Type)
	case *ast.SelectorExpr:
		return n.Sel.Name == "Touch" && namesUsenet(n.X)
	}
	return false
}

func namesUsenet(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return namesUsenet(e.X)
	case *ast.StarExpr:
		return namesUsenet(e.X)
	case *ast.SelectorExpr:
		return strings.EqualFold(e.Sel.Name, "usenet")
	case *ast.Ident:
		return strings.EqualFold(e.Name, "usenet")
	}
	return false
}
