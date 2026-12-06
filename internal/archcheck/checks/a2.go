package checks

import (
	"go/ast"
	"go/token"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// A2 finds a cost formula outside the accountant. Every savings and cost figure comes from
// rossoctl/accountant (the accountant is a separate module, so every package of this module is
// judged). A second formula is a duplicate (refactor-scan, "Where to look").
//
// It reports two things:
//
//  1. Arithmetic: the same detector as H4 (costmath.go), in library packages. A host package is
//     left to H4, so one site gives one finding.
//  2. Price-like literals, in every package, a host too: a cache price multiple (0.1, 1.25, 2.0
//     written as a float) or a cache lifetime or ping time (300, 3600, 280, 240, 3360) as an
//     operand of arithmetic or a comparison, when the other operand is a token count, a price or a
//     duration (a time.Duration, or a name such as ttl, idle, ping, secs). The package that owns
//     a value may write it:
//     internal/modelinfo for 0.1, 1.25, 2.0, 300 and 3600 (cachefrac.go, cachelifetime.go),
//     config for 240 (DefaultKeepAliveIdle), kvcache for 280 and 3360 (DefaultPingIdle). No other
//     package is exempt. cachelifetime.go writes the lifetimes as 5 * time.Minute and time.Hour,
//     so no 300 or 3600 literal is there; the owner rule covers the value.
//
// It skips the same display formatting as H4. It cannot see a literal that sits behind a named
// constant of a package that is not the owner, or a price that is computed in SQL. It does not
// see a compound assignment with a neutral name (x *= 1.25, x /= 300), and a power-of-ten display
// factor exempts the whole product chain (a * 100 * b).
func init() {
	archcheck.Register(archcheck.Check{
		ID:   "a2",
		Doc:  `a cost formula or a price-like literal outside the accountant`,
		Mode: archcheck.Report,
		Run:  runA2,
	})
}

func isHostDir(dir string) bool {
	for _, h := range archcheck.HostDirs {
		if dir == h || len(dir) > len(h) && dir[:len(h)+1] == h+"/" {
			return true
		}
	}
	return false
}

func runA2(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	if pass == nil || pass.TypesInfo == nil {
		return nil
	}
	var out []archcheck.Finding
	lits := priceLiterals(pass, file)
	at := map[token.Pos]bool{}
	for _, f := range lits {
		at[f.Pos] = true
	}
	if !isHostDir(archcheck.RelDir(pass.Pkg.Path())) {
		for _, f := range costArith(pass, file) {
			// One site gives one finding. The literal message says more.
			if at[f.Pos] {
				continue
			}
			f.Msg = "a cost formula outside the accountant: " + f.Msg
			out = append(out, f)
		}
	}
	for _, f := range lits {
		f.Msg = "a cost formula outside the accountant: " + f.Msg
		out = append(out, f)
	}
	return out
}
