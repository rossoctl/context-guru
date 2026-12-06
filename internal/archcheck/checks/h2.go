package checks

import (
	"fmt"
	"go/ast"
	"go/token"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// H2 finds a numeric literal in a host package that looks like a calibrated number: a threshold,
// a default, a bound or a measured constant (CLAUDE.md, "What goes in the proxy": these are
// business logic and live in a library package). Past leaks are a fitted scale factor, a miss
// rate and a token floor. The marker id is h2.
//
// A float literal is a hit, except 0, 0.5, 1, 2, 100, a power of 1000 (1000.0, 0.001, 1e-6) and a
// power of ten written with an exponent (1e5, 1e-10: a rounding scale or a tolerance).
//
// An integer literal of three digits or more is a hit, except:
//   - 100 and every power of 1000 (1000, 1e6, 1e9 ... : percent and unit conversions);
//   - 3600, 86400, 604800 and the same in milliseconds, as an operand of * / % or of a comparison
//     (< <= > >= == !=), and 60000 as an operand of * / % only (time unit conversions);
//   - a power of 2 (128, 256, 4096 ...);
//   - a hex, binary or octal literal (bit masks, wire values, file modes);
//   - an operand of << (byte sizes such as 10<<20);
//   - an HTTP status code (100 to 599) in a status context: an argument of WriteHeader, Error,
//     Redirect or NotFound, a statement that names a "status" or a "code", or a return in an http
//     handler (a function with an http.ResponseWriter parameter);
//   - a number in a statement that names a "port", an "addr" or a "listen" (the condition and the
//     init clause of an if, switch or for count as the statement);
//   - an N in "N * time.Unit" when the product is at most one minute, or when the statement names
//     a "timeout" (a transport wait);
//   - an argument of a percentile function (pctl, percentile, quantile), and a literal in a
//     list named buckets, edges or ladder (display bins and histogram bounds are host code);
//   - an argument of make, an array length, an argument of time.Date;
//   - a literal anywhere inside the arguments of a flag definition (flag.Int, fs.Duration,
//     cmd.Flags().IntVar ...): the default is process wiring. The check is loose: the receiver
//     is the flag package, any name that has "flag" or ends in "fs", or a Flags() call, and a
//     literal nested at any depth in the call counts.
//
// One finding for each literal. H1 already reports a const or var whose value copies a library
// constant. H2 skips the literal of such a declaration, so one line never gets two findings.
// (When H1 hides its hit with a marker or a baseline, H2 hides it too.)
//
// What it cannot see: a number in a string ("0.95"), a number built from small parts (3 * 1000), a
// calibrated number below three digits (an int such as 40), a number from JSON or an embedded
// file, and a literal that passes as a unit by the rules above.
func init() {
	archcheck.Register(archcheck.Check{
		ID:    "h2",
		Doc:   `a numeric literal in a host package looks like a calibrated threshold, default or bound`,
		Mode:  archcheck.Report,
		Scope: archcheck.HostDirs,
		Run:   runH2,
	})
}

func runH2(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	var out []archcheck.Finding
	exempt := h2H1Exempt(pass, file)
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		defer func() { stack = append(stack, n) }()
		lit, ok := n.(*ast.BasicLit)
		if !ok || (lit.Kind != token.INT && lit.Kind != token.FLOAT) {
			return true
		}
		if exempt[lit] {
			return true
		}
		show, ok := h2Calibrated(lit, stack)
		if ok {
			out = append(out, archcheck.Finding{
				Pos: lit.Pos(),
				Msg: fmt.Sprintf("the number %s looks calibrated: move this threshold to a library package and reference it", show),
			})
		}
		return true
	})
	return out
}

// h2H1Exempt returns the literals that H1 already covers: the value of a const or var whose name
// H1 matches with a library constant. Without type information (the guard test), it returns none.
func h2H1Exempt(pass *analysis.Pass, file *ast.File) map[*ast.BasicLit]bool {
	out := map[*ast.BasicLit]bool{}
	if pass == nil || pass.TypesInfo == nil {
		return out
	}
	loadH1Index()
	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if name.Name == "_" || i >= len(vs.Values) {
					continue
				}
				val, typ, ok := h1Value(pass, gd.Tok, vs, i, name)
				if !ok || h1IsAlias(pass, vs.Values[i]) {
					continue
				}
				if _, found := h1Twin(name.Name, val, typ); found {
					ast.Inspect(vs.Values[i], func(n ast.Node) bool {
						if l, ok := n.(*ast.BasicLit); ok {
							out[l] = true
						}
						return true
					})
				}
			}
		}
	}
	return out
}

// h2Calibrated says whether one literal is a hit, and how to show it. stack holds the ancestors,
// the parent last.
func h2Calibrated(lit *ast.BasicLit, stack []ast.Node) (string, bool) {
	text := strings.ReplaceAll(lit.Value, "_", "")
	if lit.Kind == token.FLOAT {
		f, err := strconv.ParseFloat(text, 64)
		if err != nil || h2PlainFloat(f, text) || h2UnitValue(f, stack) {
			return "", false
		}
		if h2Skippable(stack) {
			return "", false
		}
		return lit.Value, true
	}
	// Integer. A prefix means a bit pattern, a wire value or a file mode.
	if len(text) > 1 && text[0] == '0' {
		return "", false
	}
	if len(text) < 3 {
		return "", false
	}
	n, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return "", false
	}
	if n.IsInt64() {
		v := n.Int64()
		if h2PlainInt(v) {
			return "", false
		}
		if v >= 100 && v <= 599 && h2StatusContext(lit, stack) {
			return "", false
		}
		if h2TimeProduct(v, lit, stack) || h2UnitValue(float64(v), stack) {
			return "", false
		}
	}
	if h2ShiftOperand(stack) || h2Skippable(stack) || h2ArrayLen(lit, stack) || h2Names(stack, "port", "addr", "listen") {
		return "", false
	}
	return lit.Value, true
}

// h2Skippable: a literal in a flag definition, make, time.Date, a percentile call or a list of
// display bins is not a calibrated number.
func h2Skippable(stack []ast.Node) bool {
	return h2InFlagCall(stack) || h2InCall(stack, "make") || h2InCall(stack, "Date") || h2InPercentile(stack) ||
		h2Names(stack, "buckets", "edges", "ladder")
}

func h2InPercentile(stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		if c, ok := stack[i].(*ast.CallExpr); ok {
			n := strings.ToLower(h2CalleeName(c))
			return strings.Contains(n, "pctl") || strings.Contains(n, "percentile") || strings.Contains(n, "quantile")
		}
		if _, ok := stack[i].(ast.Stmt); ok {
			return false
		}
	}
	return false
}

// unitValues holds the time units in seconds (hour, day, week) and the same in milliseconds.
var unitValues = func() map[float64]bool {
	m := map[float64]bool{}
	for _, sec := range []float64{3600, 86400, 604800} {
		m[sec] = true
		m[sec*1000] = true
	}
	return m
}()

// h2UnitValue: a time unit in seconds or milliseconds, in arithmetic or a comparison.
func h2UnitValue(f float64, stack []ast.Node) bool {
	if (!unitValues[f] && f != 60000) || len(stack) == 0 {
		return false
	}
	be, ok := stack[len(stack)-1].(*ast.BinaryExpr)
	if !ok {
		return false
	}
	switch be.Op {
	case token.MUL, token.QUO, token.REM:
		return true
	case token.GEQ, token.GTR, token.LSS, token.LEQ, token.EQL, token.NEQ:
		// A minute in milliseconds in a comparison is more often a limit than a unit.
		return f != 60000
	}
	return false
}

// h2PlainFloat: 0, 0.5, 1, 2, 100, the powers of 1000 and a power of ten with an exponent are not
// calibrated.
func h2PlainFloat(f float64, text string) bool {
	switch f {
	case 0, 0.5, 1, 2, 100:
		return true
	}
	if f <= 0 || math.IsInf(f, 0) || math.IsNaN(f) {
		return false
	}
	e := math.Log10(f)
	r := math.Round(e)
	if math.Abs(e-r) >= 1e-9 {
		return false
	}
	if strings.HasPrefix(strings.ToLower(text), "1e") {
		return true
	}
	return int(r)%3 == 0
}

// h2PlainInt: 100, a power of 1000 and a power of 2 are not calibrated.
func h2PlainInt(v int64) bool {
	if v <= 0 {
		return false
	}
	if v&(v-1) == 0 || v == 100 {
		return true
	}
	for p := int64(1000); p > 0 && p <= v; p *= 1000 {
		if p == v {
			return true
		}
	}
	return false
}

// h2ShiftOperand: 10<<20 and 1<<n are sizes.
func h2ShiftOperand(stack []ast.Node) bool {
	if len(stack) == 0 {
		return false
	}
	be, ok := stack[len(stack)-1].(*ast.BinaryExpr)
	return ok && be.Op == token.SHL
}

var timeUnits = map[string]time.Duration{
	"Nanosecond": time.Nanosecond, "Microsecond": time.Microsecond, "Millisecond": time.Millisecond,
	"Second": time.Second, "Minute": time.Minute, "Hour": time.Hour,
}

// h2TimeProduct: N * time.Unit is a transport wait when the product is at most one minute.
func h2TimeProduct(v int64, lit *ast.BasicLit, stack []ast.Node) bool {
	if len(stack) == 0 {
		return false
	}
	be, ok := stack[len(stack)-1].(*ast.BinaryExpr)
	if !ok || be.Op != token.MUL {
		return false
	}
	other := be.X
	if other == ast.Expr(lit) {
		other = be.Y
	}
	sel, ok := other.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "time" {
		return false
	}
	unit, ok := timeUnits[sel.Sel.Name]
	if !ok {
		return false
	}
	return v <= int64(time.Minute/unit) || h2Names(stack, "timeout", "timeouts")
}

// h2ArrayLen: [256]byte is a layout.
func h2ArrayLen(lit *ast.BasicLit, stack []ast.Node) bool {
	if len(stack) == 0 {
		return false
	}
	at, ok := stack[len(stack)-1].(*ast.ArrayType)
	return ok && at.Len == ast.Expr(lit)
}

// h2CalleeName returns the function name of a call: "Int" for fs.Int, "make" for make.
func h2CalleeName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// h2InCall says whether the literal is an argument of a call to the named function. It looks at
// the nearest enclosing call only.
func h2InCall(stack []ast.Node, name string) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		if c, ok := stack[i].(*ast.CallExpr); ok {
			return h2CalleeName(c) == name
		}
		if _, ok := stack[i].(ast.Stmt); ok {
			return false
		}
	}
	return false
}

var flagMethods = map[string]bool{
	"Int": true, "IntVar": true, "Int64": true, "Int64Var": true, "Uint": true, "UintVar": true,
	"Uint64": true, "Uint64Var": true, "Float64": true, "Float64Var": true,
	"Duration": true, "DurationVar": true,
}

// h2InFlagCall: a default in a flag definition is process wiring. The receiver is the flag
// package, a variable whose name has "flag" or ends in "fs", or a call of Flags() or
// PersistentFlags().
func h2InFlagCall(stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		c, ok := stack[i].(*ast.CallExpr)
		if !ok {
			if _, isStmt := stack[i].(ast.Stmt); isStmt {
				return false
			}
			continue
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || !flagMethods[sel.Sel.Name] {
			continue
		}
		switch x := sel.X.(type) {
		case *ast.Ident:
			n := strings.ToLower(x.Name)
			if strings.Contains(n, "flag") || strings.HasSuffix(n, "fs") {
				return true
			}
		case *ast.CallExpr:
			if m := h2CalleeName(x); m == "Flags" || m == "PersistentFlags" {
				return true
			}
		}
	}
	return false
}

var httpStatusCall = map[string]bool{"WriteHeader": true, "Error": true, "Redirect": true, "NotFound": true}

// h2StatusContext: a number from 100 to 599 is a status code when it is an argument of
// WriteHeader, Error or Redirect, or when its statement names a "status" or a "code".
func h2StatusContext(lit *ast.BasicLit, stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		if c, ok := stack[i].(*ast.CallExpr); ok && httpStatusCall[h2CalleeName(c)] {
			return true
		}
		if _, ok := stack[i].(ast.Stmt); ok {
			break
		}
	}
	return h2Names(stack, "status", "code") || h2HandlerReturn(stack)
}

// h2HandlerReturn: a return in an http handler, a function (declared or literal) with an
// http.ResponseWriter parameter, gives a status code.
func h2HandlerReturn(stack []ast.Node) bool {
	returns := false
	for i := len(stack) - 1; i >= 0; i-- {
		var ft *ast.FuncType
		switch f := stack[i].(type) {
		case *ast.ReturnStmt:
			returns = true
			continue
		case *ast.FuncDecl:
			ft = f.Type
		case *ast.FuncLit:
			ft = f.Type
		default:
			continue
		}
		if !returns || ft.Params == nil {
			return false
		}
		for _, p := range ft.Params.List {
			if sel, ok := p.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "ResponseWriter" {
				return true
			}
		}
		return false
	}
	return false
}

var camelWord = regexp.MustCompile(`[A-Z]+[a-z0-9]*|[a-z0-9]+`)

// h2Names says whether the statement around the literal names a word of the given list. It reads
// the identifiers of the nearest statement (the tag of a switch, the condition of an if, the
// signature of the function for a return). A word is a part of a camelCase or snake_case name.
func h2Names(stack []ast.Node, words ...string) bool {
	var scope []ast.Node
scan:
	for i := len(stack) - 1; i >= 0; i-- {
		switch s := stack[i].(type) {
		case *ast.IfStmt:
			scope = append(nodes(s.Init), nodes(s.Cond)...)
			break scan
		case *ast.SwitchStmt:
			scope = append(nodes(s.Init), nodes(s.Tag)...)
			break scan
		case *ast.ForStmt:
			scope = append(nodes(s.Init), nodes(s.Cond)...)
			break scan
		case *ast.RangeStmt:
			scope = nodes(s.X)
			break scan
		case *ast.CaseClause:
			// The tag of the switch is two levels up: switch, block, clause. A switch with no
			// tag has the conditions in the clause itself.
			for _, e := range s.List {
				scope = append(scope, e)
			}
			if i >= 2 {
				if sw, ok := stack[i-2].(*ast.SwitchStmt); ok {
					scope = append(scope, nodes(sw.Tag)...)
				}
			}
			break scan
		case *ast.ReturnStmt:
			// The nearest function says what the return means: its name (a declaration) and its
			// signature (a declaration or a literal).
			for j := i - 1; j >= 0; j-- {
				if fd, ok := stack[j].(*ast.FuncDecl); ok {
					if h2HasWord(fd.Name.Name, words) {
						return true
					}
					scope = nodes(fd.Type)
					break
				}
				if fl, ok := stack[j].(*ast.FuncLit); ok {
					scope = nodes(fl.Type)
					break
				}
			}
			break scan
		case *ast.BlockStmt:
			break scan
		case ast.Stmt:
			scope = nodes(s)
			break scan
		case *ast.ValueSpec:
			scope = nodes(s)
			break scan
		case *ast.KeyValueExpr:
			scope = nodes(s.Key)
			break scan
		}
	}
	found := false
	for _, sc := range scope {
		ast.Inspect(sc, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && h2HasWord(id.Name, words) {
				found = true
			}
			return !found
		})
	}
	return found
}

// nodes wraps one node in a slice. A nil interface gives an empty slice.
func nodes[T ast.Node](n T) []ast.Node {
	var zero T
	if any(n) == any(zero) {
		return nil
	}
	return []ast.Node{n}
}

func h2HasWord(name string, words []string) bool {
	for _, w := range camelWord.FindAllString(name, -1) {
		w = strings.ToLower(w)
		for _, want := range words {
			if w == want {
				return true
			}
		}
	}
	return false
}
