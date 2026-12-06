package checks

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// A3 finds a hand-made token estimate. Bytes become tokens only through the accountant's live
// request ratio. A fixed divisor and the BilledDeltaFactor table are not sources of an estimate.
//
// It uses type information and reports, in non-test code of every package:
//  1. a division by the constant 3, 3.5 or 4 (also "/="), when the dividend is a len(...) call
//     or an identifier or field whose name holds "bytes", "size", "chars", "len" or "length".
//     Conversions, parentheses and "+ constant" around the dividend do not hide it: len(x)/4,
//     float64(n)/4, (bytes+3)/4;
//  2. any reference to BilledDeltaFactor from a package other than the one that defines it.
//
// A divisor held in a named constant is seen: the type checker folds it. The check does not see a
// divisor held in a variable, a multiplication by 0.25, a shift, a division whose dividend has
// another name (for example "n/4"), a size read by a method call (x.Len() / 4), a chain where no
// single step divides by 3, 3.5 or 4 (such as len(x)/2/2), or a call through a function value.
// It also does not judge intent: a division by 4 that is not a token estimate (a split of a
// budget, a quarter of a window) can match when its dividend is named like a size.
func init() {
	archcheck.Register(archcheck.Check{
		ID:   "a3",
		Doc:  `a token estimate by a fixed divisor, or a use of BilledDeltaFactor; use the accountant's live request ratio`,
		Mode: archcheck.Block,
		Run:  runA3,
	})
}

var a3Names = []string{"bytes", "size", "chars", "len", "length"}

func a3NamedLikeSize(name string) bool {
	n := strings.ToLower(name)
	for _, w := range a3Names {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// a3Divisor says whether e is the constant 3, 3.5 or 4.
func a3Divisor(info *types.Info, e ast.Expr) bool {
	tv, ok := info.Types[e]
	if !ok || tv.Value == nil {
		return false
	}
	if k := tv.Value.Kind(); k != constant.Int && k != constant.Float {
		return false
	}
	f, _ := constant.Float64Val(tv.Value)
	return f == 3 || f == 3.5 || f == 4
}

// a3Dividend says whether e is a size: a len call, or a name that holds a size word. It looks
// through parentheses, conversions such as float64(x), and "x + constant" / "x - constant".
func a3Dividend(info *types.Info, e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.ParenExpr:
		return a3Dividend(info, e.X)
	case *ast.Ident:
		return a3IsVar(info, e) && a3NamedLikeSize(e.Name)
	case *ast.SelectorExpr:
		return a3IsVar(info, e.Sel) && a3NamedLikeSize(e.Sel.Name)
	case *ast.BinaryExpr:
		if e.Op == token.ADD || e.Op == token.SUB {
			if tv, ok := info.Types[e.Y]; ok && tv.Value != nil {
				return a3Dividend(info, e.X)
			}
			if tv, ok := info.Types[e.X]; ok && tv.Value != nil {
				return a3Dividend(info, e.Y)
			}
		}
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok {
			if b, ok := info.Uses[id].(*types.Builtin); ok && b.Name() == "len" {
				return true
			}
		}
		if tv, ok := info.Types[e.Fun]; ok && tv.IsType() && len(e.Args) == 1 {
			return a3Dividend(info, e.Args[0])
		}
	}
	return false
}

// a3IsVar says whether an identifier is a variable or a field (not a type, a function or a constant).
func a3IsVar(info *types.Info, id *ast.Ident) bool {
	obj := info.Uses[id]
	if obj == nil {
		obj = info.Defs[id]
	}
	_, ok := obj.(*types.Var)
	return ok
}

func runA3(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	if pass == nil || pass.TypesInfo == nil {
		return nil
	}
	info := pass.TypesInfo
	here := archcheck.RelDir(pass.Pkg.Path())
	var out []archcheck.Finding
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BinaryExpr:
			if n.Op == token.QUO && a3Divisor(info, n.Y) && a3Dividend(info, n.X) {
				out = append(out, archcheck.Finding{Pos: n.Pos(), Msg: a3Text(n) + " estimates tokens by a fixed divisor; use the accountant's live request ratio"})
			}
		case *ast.AssignStmt:
			if n.Tok == token.QUO_ASSIGN && len(n.Lhs) == 1 && len(n.Rhs) == 1 && a3Divisor(info, n.Rhs[0]) && a3Dividend(info, n.Lhs[0]) {
				out = append(out, archcheck.Finding{Pos: n.Pos(), Msg: a3Text(n.Lhs[0]) + " /= " + a3Text(n.Rhs[0]) + " estimates tokens by a fixed divisor; use the accountant's live request ratio"})
			}
		case *ast.Ident:
			if n.Name != "BilledDeltaFactor" {
				return true
			}
			obj := info.Uses[n]
			if obj == nil || obj.Pkg() == nil || archcheck.RelDir(obj.Pkg().Path()) == here {
				return true
			}
			out = append(out, archcheck.Finding{Pos: n.Pos(), Msg: "BilledDeltaFactor is not a token estimate source; use the accountant's live request ratio"})
		}
		return true
	})
	return out
}

func a3Text(n ast.Node) string {
	return types.ExprString(n.(ast.Expr))
}
