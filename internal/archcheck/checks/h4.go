package checks

import (
	"go/ast"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// H4 finds cost math in a host package. CLAUDE.md, "What goes in the proxy": cost, price, savings
// and accounting math is business logic. Every savings and cost figure comes from
// rossoctl/accountant. A host only maps its rows and columns.
//
// It reports a float multiplication or division (*, /, *=, /=) in non-test code where an operand
// is named like money (price, cost, saving, rate, multiplier, usd, dollar; the name is split by
// camel case), or has a type from the accountant module, or is a field of such a type. It uses
// type information. The detector is in costmath.go and is shared with A2.
//
// It skips display formatting: a factor that is a power of ten from 10 to 10000 (percent,
// rounding), and an average over a count (x / float64(len(y)), x / float64(n)). The count rule
// is a decision, not a proof: a mean of money over a count that is named n or count is skipped.
//
// It cannot see integer money (micro-dollars), arithmetic on a value with a neutral name
// (x * y), arithmetic that passes through a function call that is not in package math, or a
// formula that a host writes in SQL or JavaScript. It does not see a compound assignment with a
// neutral name (x *= 1.25, x /= 300). A power-of-ten display factor exempts the whole product
// chain (a * 100 * b).
func init() {
	archcheck.Register(archcheck.Check{
		ID:    "h4",
		Doc:   `a host package computes a cost, price, saving or rate; take the figure from the accountant`,
		Mode:  archcheck.Report,
		Scope: archcheck.HostDirs,
		Run:   runH4,
	})
}

func runH4(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	out := costArith(pass, file)
	for i := range out {
		out[i].Msg = "host code computes " + out[i].Msg + "; take the figure from the accountant"
	}
	return out
}
