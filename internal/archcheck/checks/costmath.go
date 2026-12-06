package checks

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"
	"unicode"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// This file is the cost-math detector that H4 and A2 share. CLAUDE.md and the refactor-scan skill
// say: every savings and cost figure comes from rossoctl/accountant. A host or a library package
// only maps its rows and columns. A second formula is a duplicate.
//
// The detector finds two things:
//
//  1. Arithmetic: a float multiplication or division (*, /, *=, /=) where an operand is named
//     like money (price, cost, saving, rate, multiplier, usd, dollar), or has a type from the
//     accountant module, or is a field of such a type.
//  2. Literals: a cache price multiple (0.1, 1.25, 2.0) or a cache lifetime or ping time (300,
//     3600, 280, 240, 3360) in arithmetic or in a comparison with a token count, a price or a
//     duration. Only the package that owns the value may write it.
//
// What the detector does not see, besides the list in H4 and A2:
//
//   - A compound assignment whose operands have neutral names: x *= 1.25, x /= 300. Only the
//     arithmetic rule looks at an assignment, and it needs a money word or an accountant type.
//   - A power-of-ten display factor exempts the whole product chain: a * 100 * b is skipped, also
//     when b is a price.

const accountantModule = "github.com/rossoctl/accountant"

// moneyWords are the words (after the name is split by camel case, "_" and digits) that make a
// name look like money.
var moneyWords = map[string]bool{
	"price": true, "prices": true, "pricing": true, "priced": true,
	"cost": true, "costs": true,
	"saving": true, "savings": true, "saved": true,
	"rate": true, "rates": true,
	"multiplier": true, "multipliers": true, "multiple": true, "multiples": true,
	"usd": true, "dollar": true, "dollars": true,
}

// splitWords splits an identifier into lower-case words: "cacheReadRate" -> cache, read, rate;
// "SavedUSD" -> saved, usd; "cost_per_mtok" -> cost, per, mtok.
func splitWords(name string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(name)
	for i, r := range rs {
		switch {
		case r == '_' || unicode.IsDigit(r):
			flush()
		case unicode.IsUpper(r):
			// A new word starts at an upper-case letter after a lower-case one, and at the last
			// upper-case letter of a run that is followed by a lower-case one ("USDPrice").
			if i > 0 && (unicode.IsLower(rs[i-1]) || (unicode.IsUpper(rs[i-1]) && i+1 < len(rs) && unicode.IsLower(rs[i+1]))) {
				flush()
			}
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
	}
	flush()
	return words
}

func hasWord(name string, set map[string]bool) bool {
	for _, w := range splitWords(name) {
		if set[w] {
			return true
		}
	}
	return false
}

func fromAccountant(t types.Type) bool {
	for t != nil {
		switch u := types.Unalias(t).(type) {
		case *types.Pointer:
			t = u.Elem()
			continue
		case *types.Slice:
			t = u.Elem()
			continue
		case *types.Array:
			t = u.Elem()
			continue
		case *types.Map:
			t = u.Elem()
			continue
		case *types.Named:
			p := u.Obj().Pkg()
			return p != nil && (p.Path() == accountantModule || strings.HasPrefix(p.Path(), accountantModule+"/"))
		}
		return false
	}
	return false
}

func isNumeric(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsNumeric != 0
}

func isFloat(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsFloat != 0
}

func isConversion(info *types.Info, call *ast.CallExpr) bool {
	tv, ok := info.Types[call.Fun]
	return ok && tv.IsType()
}

func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// operand describes what the detector learned about one side of an operation.
type operand struct {
	names      []string // names that the side is called by
	accountant bool     // the side has a type from the accountant, or is a field of one
}

// describe collects the names and the accountant flag of an operand. It looks through parentheses,
// unary signs, conversions such as float64(x), the math package, indexes, and + and - (a sum of
// money is money). It does not look into a * or / operand: that operation is judged on its own.
func describe(info *types.Info, e ast.Expr, o *operand) {
	e = unparen(e)
	if t := info.TypeOf(e); t != nil && fromAccountant(t) && isNumeric(t) {
		o.accountant = true
	}
	switch e := e.(type) {
	case *ast.Ident:
		o.names = append(o.names, e.Name)
	case *ast.SelectorExpr:
		o.names = append(o.names, e.Sel.Name)
		if t := info.TypeOf(e.X); t != nil && fromAccountant(t) {
			o.accountant = true
		}
		// "price.In": the base names the thing when it is a value, not a package.
		if id, ok := e.X.(*ast.Ident); ok {
			if _, isPkg := info.Uses[id].(*types.PkgName); !isPkg {
				o.names = append(o.names, id.Name)
			}
		}
	case *ast.IndexExpr:
		describe(info, e.X, o)
	case *ast.StarExpr:
		describe(info, e.X, o)
	case *ast.UnaryExpr:
		describe(info, e.X, o)
	case *ast.BinaryExpr:
		if e.Op == token.ADD || e.Op == token.SUB {
			describe(info, e.X, o)
			describe(info, e.Y, o)
		}
	case *ast.CallExpr:
		switch {
		case isConversion(info, e):
			if len(e.Args) == 1 {
				describe(info, e.Args[0], o)
			}
		default:
			switch f := unparen(e.Fun).(type) {
			case *ast.Ident:
				o.names = append(o.names, f.Name)
			case *ast.SelectorExpr:
				if id, ok := f.X.(*ast.Ident); ok {
					if pn, isPkg := info.Uses[id].(*types.PkgName); isPkg && pn.Imported().Path() == "math" {
						for _, a := range e.Args {
							describe(info, a, o)
						}
						return
					}
				}
				o.names = append(o.names, f.Sel.Name)
				if t := info.TypeOf(f.X); t != nil && fromAccountant(t) {
					o.accountant = true
				}
			}
		}
	}
}

func (o operand) moneyName() string {
	for _, n := range o.names {
		if hasWord(n, moneyWords) {
			return n
		}
	}
	return ""
}

// constValue returns the constant value of an expression, or nil.
func constValue(info *types.Info, e ast.Expr) constant.Value {
	if tv, ok := info.Types[e]; ok && tv.Value != nil {
		return tv.Value
	}
	return nil
}

// displayFactor says whether a constant is a power of ten from 10 to 10000. Such a factor turns
// a ratio into a percent, or rounds a figure for display: x*100, math.Round(x*1000)/1000. It
// is not a cost formula. 1e6 is left out on purpose: it converts a price per million tokens.
func displayFactor(v constant.Value) bool {
	if v == nil || (v.Kind() != constant.Int && v.Kind() != constant.Float) {
		return false
	}
	f, _ := constant.Float64Val(v)
	for _, p := range []float64{10, 100, 1000, 10000} {
		if f == p {
			return true
		}
	}
	return false
}

// costArith finds each float multiplication or division with a money operand in file. It is the
// shared part of H4 and A2.
func costArith(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	if pass == nil || pass.TypesInfo == nil {
		return nil
	}
	info := pass.TypesInfo
	var out []archcheck.Finding
	judge := func(pos token.Pos, x, y ast.Expr, resType types.Type, whole ast.Node) {
		if displayFactor(constValue(info, x)) || displayFactor(constValue(info, y)) {
			return
		}
		// 100 * a / b, a / b * 100: a percent. The inner product holds the factor.
		if hasDisplayFactor(info, x) || hasDisplayFactor(info, y) {
			return
		}
		// float64(a) / float64(b) with two integer counts is a ratio of counts, not money.
		if isIntCount(info, x) && isIntCount(info, y) {
			return
		}
		var ox, oy operand
		describe(info, x, &ox)
		describe(info, y, &oy)
		acct := ox.accountant || oy.accountant
		if !acct && !isFloat(resType) {
			return
		}
		if !acct && ox.moneyName() == "" && oy.moneyName() == "" {
			return
		}
		if !acct && countAverage(info, x, y) {
			return
		}
		out = append(out, archcheck.Finding{Pos: pos, Msg: exprText(pass, whole)})
	}
	// An operand of a display factor is part of a percent or a rounding: a / b * 100.
	display := map[ast.Expr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BinaryExpr:
			if n.Op == token.MUL || n.Op == token.QUO {
				if displayFactor(constValue(info, n.X)) {
					display[unparen(n.Y)] = true
				}
				if displayFactor(constValue(info, n.Y)) {
					display[unparen(n.X)] = true
				}
				if display[n] {
					return true
				}
				if tv, ok := info.Types[n]; ok && tv.Value != nil {
					// A constant expression has no run-time arithmetic, but a named money
					// constant times a number is still a formula.
					if !(operandIsNamed(n.X) || operandIsNamed(n.Y)) {
						return true
					}
				}
				judge(n.Pos(), n.X, n.Y, info.TypeOf(n), n)
			}
		case *ast.AssignStmt:
			if (n.Tok == token.MUL_ASSIGN || n.Tok == token.QUO_ASSIGN) && len(n.Lhs) == 1 && len(n.Rhs) == 1 {
				judge(n.Pos(), n.Lhs[0], n.Rhs[0], info.TypeOf(n.Lhs[0]), n)
			}
		}
		return true
	})
	return out
}

// hasDisplayFactor says whether an operand is a product or quotient with a display factor.
func hasDisplayFactor(info *types.Info, e ast.Expr) bool {
	b, ok := unparen(e).(*ast.BinaryExpr)
	if !ok || (b.Op != token.MUL && b.Op != token.QUO) {
		return false
	}
	return displayFactor(constValue(info, b.X)) || displayFactor(constValue(info, b.Y))
}

// isIntCount says whether an operand is a float conversion of an integer: float64(n).
func isIntCount(info *types.Info, e ast.Expr) bool {
	c, ok := unparen(e).(*ast.CallExpr)
	if !ok || !isConversion(info, c) || len(c.Args) != 1 || !isFloat(info.TypeOf(c)) {
		return false
	}
	t := info.TypeOf(c.Args[0])
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

func operandIsNamed(e ast.Expr) bool {
	switch unparen(e).(type) {
	case *ast.Ident, *ast.SelectorExpr:
		return true
	}
	return false
}

// countAverage says whether a division is an average over a count that is not money:
// total / float64(len(x)), total / float64(n). The divisor is a conversion of an integer count,
// and the dividend is a rate or a total of something else. A divisor that is a plain integer
// count names the average of a rate ("mean hit rate"), not a price.
func countAverage(info *types.Info, x, y ast.Expr) bool {
	_ = x
	c, ok := unparen(y).(*ast.CallExpr)
	if !ok {
		return false
	}
	if id, ok := unparen(c.Fun).(*ast.Ident); ok && id.Name == "float64" && len(c.Args) == 1 {
		arg := unparen(c.Args[0])
		if call, ok := arg.(*ast.CallExpr); ok {
			if f, ok := call.Fun.(*ast.Ident); ok && f.Name == "len" {
				return true
			}
		}
		if t := info.TypeOf(arg); t != nil {
			if b, ok := t.Underlying().(*types.Basic); ok && b.Info()&types.IsInteger != 0 {
				var o operand
				describe(info, arg, &o)
				for _, n := range o.names {
					switch strings.ToLower(n) {
					case "n", "count", "total", "num", "len":
						return true
					}
					if hasWord(n, map[string]bool{"count": true, "n": true, "num": true, "samples": true, "turns": true, "sessions": true, "requests": true}) {
						return true
					}
				}
			}
		}
	}
	return false
}

func exprText(pass *analysis.Pass, n ast.Node) string {
	var s string
	switch n := n.(type) {
	case ast.Expr:
		s = types.ExprString(n)
	case *ast.AssignStmt:
		s = types.ExprString(n.Lhs[0]) + " " + n.Tok.String() + " " + types.ExprString(n.Rhs[0])
	}
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 80 {
		s = s[:77] + "..."
	}
	return s
}

// literalFamily is one price-like literal of refactor-scan, with the packages that own it.
type literalFamily struct {
	name   string
	values []float64
	floats bool // the literal must be written as a float (0.1, 2.0); an int 2 is too common
	// homes are the module-relative directories that may write the value. The match is exact.
	homes []string
}

// The homes: internal/modelinfo names the cache price multiples (cachefrac.go) and the cache
// lifetimes (cachelifetime.go). That file writes the lifetimes as 5 * time.Minute and time.Hour,
// so no 300 or 3600 literal is there; the owner rule covers the value, not only the literal.
// config names the five-minute ping time DefaultKeepAliveIdle=240;
// kvcache names the simulator ping times DefaultPingIdle=280 s and DefaultPingIdle1h=3360 s.
var literalFamilies = []literalFamily{
	{name: "a cache price multiple", values: []float64{0.1, 1.25, 2.0}, floats: true, homes: []string{"internal/modelinfo"}},
	{name: "a cache lifetime", values: []float64{300, 3600}, homes: []string{"internal/modelinfo"}},
	{name: "a ping time", values: []float64{240}, homes: []string{"config"}},
	{name: "a ping time", values: []float64{280, 3360}, homes: []string{"kvcache"}},
}

var tokenWords = map[string]bool{"token": true, "tokens": true, "tok": true, "toks": true, "mtok": true}
var durationWords = map[string]bool{
	"ttl": true, "lifetime": true, "idle": true, "ping": true, "pings": true, "interval": true,
	"seconds": true, "secs": true, "sec": true, "duration": true, "elapsed": true, "gap": true, "age": true,
}

func isDuration(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "time" && n.Obj().Name() == "Duration"
}

// literalOf returns the literal that an operand writes, looking through parentheses, a sign and a
// conversion such as time.Duration(300).
func literalOf(info *types.Info, e ast.Expr) *ast.BasicLit {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.UnaryExpr:
			e = x.X
		case *ast.CallExpr:
			if !isConversion(info, x) || len(x.Args) != 1 {
				return nil
			}
			e = x.Args[0]
		case *ast.BasicLit:
			if x.Kind == token.INT || x.Kind == token.FLOAT {
				return x
			}
			return nil
		default:
			return nil
		}
	}
}

// priceLiterals finds a price-like literal that sits in arithmetic or in a comparison with a
// token count, a price or a duration, in a package that does not own the value.
func priceLiterals(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	if pass == nil || pass.TypesInfo == nil {
		return nil
	}
	info := pass.TypesInfo
	dir := archcheck.RelDir(pass.Pkg.Path())
	var out []archcheck.Finding
	targets := literalTargets(file)
	ast.Inspect(file, func(n ast.Node) bool {
		be, ok := n.(*ast.BinaryExpr)
		if !ok {
			return true
		}
		// A timeout or a budget is a call limit, not a cache lifetime: "x = 300 * time.Second"
		// named timeout, or an argument of WithTimeout.
		if hasWord(targets[be], limitWords) {
			return true
		}
		switch be.Op {
		case token.MUL, token.QUO, token.ADD, token.SUB, token.LSS, token.GTR, token.LEQ, token.GEQ, token.EQL, token.NEQ:
		default:
			return true
		}
		for _, pair := range [2][2]ast.Expr{{be.X, be.Y}, {be.Y, be.X}} {
			lit := literalOf(info, unparen(pair[0]))
			if lit == nil {
				continue
			}
			// secs / 3600: a unit conversion, not a lifetime. The literal is the divisor.
			if be.Op == token.QUO && pair[0] == be.Y {
				continue
			}
			fam := matchLiteral(lit)
			if fam == nil || ownsLiteral(fam, dir) {
				continue
			}
			if what := literalContext(info, pair[1]); what != "" {
				out = append(out, archcheck.Finding{Pos: be.Pos(), Msg: lit.Value + " is " + fam.name + " next to " + what + ": " + exprText(pass, be)})
				return true
			}
		}
		return true
	})
	return out
}

var limitWords = map[string]bool{"timeout": true, "timeouts": true, "deadline": true, "budget": true}

// literalTargets maps each expression that is the whole right side of a declaration, an
// assignment, a struct field or a call argument to the name it is given: the declared name, or the
// called function. It lets the literal rule see "defaultTimeout = 300 * time.Second".
func literalTargets(file *ast.File) map[ast.Expr]string {
	m := map[ast.Expr]string{}
	name := func(e ast.Expr) string {
		switch e := unparen(e).(type) {
		case *ast.Ident:
			return e.Name
		case *ast.SelectorExpr:
			return e.Sel.Name
		}
		return ""
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ValueSpec:
			for i, v := range n.Values {
				if i < len(n.Names) {
					m[unparen(v)] = n.Names[i].Name
				}
			}
		case *ast.AssignStmt:
			if len(n.Lhs) == len(n.Rhs) {
				for i, v := range n.Rhs {
					m[unparen(v)] = name(n.Lhs[i])
				}
			}
		case *ast.KeyValueExpr:
			m[unparen(n.Value)] = name(n.Key)
		case *ast.CallExpr:
			for _, a := range n.Args {
				m[unparen(a)] = name(n.Fun)
			}
		}
		return true
	})
	return m
}

func matchLiteral(lit *ast.BasicLit) *literalFamily {
	v := constant.MakeFromLiteral(lit.Value, lit.Kind, 0)
	f, _ := constant.Float64Val(v)
	for i := range literalFamilies {
		fam := &literalFamilies[i]
		if fam.floats && lit.Kind != token.FLOAT {
			continue
		}
		for _, x := range fam.values {
			if f == x {
				return fam
			}
		}
	}
	return nil
}

func ownsLiteral(fam *literalFamily, dir string) bool {
	for _, h := range fam.homes {
		if dir == h {
			return true
		}
	}
	return false
}

// literalContext says what the other side of the operation is: "a duration", "a token count" or
// "a price", or "" when it is none of these.
func literalContext(info *types.Info, e ast.Expr) string {
	if t := info.TypeOf(e); t != nil && isDuration(t) {
		return "a duration"
	}
	var o operand
	describe(info, e, &o)
	for _, n := range o.names {
		switch {
		case hasWord(n, moneyWords):
			// A price name often holds a token word too, as in tokenPrice: it is a price.
			return "a price"
		case hasWord(n, tokenWords):
			return "a token count"
		case hasWord(n, durationWords):
			return "a duration"
		}
	}
	return ""
}
