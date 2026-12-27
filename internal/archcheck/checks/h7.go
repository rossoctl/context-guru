package checks

import (
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// H7 finds a host function that fixes the order of library steps. CLAUDE.md, "What goes in the
// proxy": the order of the steps around a request (what runs before apply, and what each host must
// record after the response) is business logic. A host that fixes that order forces every other
// host (Cortex, bifrost) to copy it.
//
// This is a rule of thumb, so the check runs in report mode. It reads non-test files of the host
// packages (archcheck.HostDirs), with type information. In one function body (a function literal
// inside it counts as part of it) it finds a chain of library steps:
//
//   - A step is a call to a function or method of a library package of this module. A library
//     package is any package of the module that is not a host package and not under cmd/,
//     examples/ or internal/archcheck.
//   - Two steps are linked when the result of the first reaches the second: as an argument, as the
//     receiver, or through a local variable or a field (a := A(); B(a), or a := A(); b := f(a);
//     C(b), or x.f = A(); B(x.f)). A host function or a std function between them passes the value
//     on. A function literal has the value that its return statements give. Only "=" and ":="
//     cut the old link of a variable. "+=" and "++" keep it.
//     Statements of different branches count as one straight line, in source order, so an
//     assignment in a later branch cuts a link made in an earlier one.
//   - A chain is a path of linked steps. The check reports a chain with 3 or more steps from 3 or
//     more distinct library packages. It reports the best chain of a function once. The best
//     chain has the most packages, then the most steps, then the earliest first step, then the
//     names in string order (h7BestChain).
//
// So fan-out code is not a hit: three independent library calls in a row are not a chain.
// Two steps in the same package count as two steps, but the 3 packages must differ.
//
// A plain HTTP handler is a function with the parameters (http.ResponseWriter, *http.Request).
// CLAUDE.md allows it to decode the request, call one library function and encode the result. That
// is up to 3 steps. A handler is a hit only when its chain has 4 or more steps.
//
// A step that is a generic helper is not a step. It passes the value on, like a host function
// does. h7Generic lists the packages and the reason for each.
//
// What the check cannot see (false negatives): an order that two host functions share (A in one
// function, B in the next, linked through a struct field or a channel); a link through a field of
// a struct that the host stores and reads later; a chain that goes through a function value or an
// interface of the host (the callee has no fixed package); an order of side effects with no value
// between the steps (Start(); Wait(); Record()); and a chain that a host function hides in a
// helper in the same package, because each function is read alone; a chain longer than the search
// budget of one function (20000 paths); a write to a map or a deep field (m[k] = A(); B(m[k]), or
// a.b.c = A(); B(a.b.c)), which links no steps; and a function literal that reads a variable
// assigned later in the function. The literal is read at its source position, so that link is lost.
//
// The rule for a call that builds a function value (below) has 3 more limits:
//   - An option constructor inside a composite literal argument still counts as a step, for
//     example lib.New([]lib.Option{lib.WithA(x)}). Only a call that stands directly in the argument
//     list is a value. A closure inside a composite literal keeps the old rule.
//   - A function-returning call in an argument list that also acts now is no step. Examples:
//     lib.Register(lib.MakeHandler(db)), and the arguments of a defer or go call.
//   - A step made in the body of an earlier sibling closure counts as a host value for a later
//     closure argument.
//
// False hits to expect:
//   - A host that fills a record field by field (snap.A = lib.A(); snap.B = lib.B()) and then
//     passes the record to a library function links all those steps through the record. The handler
//     rule hides most of these, as a /stats handler is one.
//
// A call that builds a function value for another call to run is not a step. It is an input of the
// call that takes it. Two cases:
//
//   - A call that returns a function and stands directly in the argument list of another call:
//     a callback or an option (thread.New(thread.WithOnEvict(accrec.ForgetEvictedThread(em)))).
//     Building the value does nothing. The callee decides when the value runs, and so the order of
//     the run is the callee's, not the host's. The call passes its own inputs on, like a host
//     function does. A function that returns a function and is not an argument stays a step,
//     because it may act now (stop := lib.Start(); defer stop()).
//   - A function literal in the argument list. Its body is read: a chain of steps inside the body
//     is still a hit. The steps that its return statements give do not feed the call that takes
//     the literal (lib.Run(func() int { return other.F(x) })), because the callee runs the
//     literal. A value of the host that the body returns still feeds the call: with
//     r := lib.Parse(s), the call lib.Run(func() int { return r.N }) takes r.
//
// A function name or a method value in the argument list (lib.Run(pkg.F), lib.Run(x.M)) is no call,
// so it is no step.
func init() {
	archcheck.Register(archcheck.Check{
		ID:    "h7",
		Doc:   `a host function calls 3 or more library steps in a fixed order (each result feeds the next); move the sequence into a library function`,
		Mode:  archcheck.Report,
		Scope: archcheck.HostDirs,
		Run:   runH7,
	})
}

// h7Generic lists the library packages (module-relative) whose calls are not a step, each with the
// reason. The list comes from reading the calls of the host packages on main.
//
// A key is a module-relative directory (the whole package) or "dir.Name" for one function or
// method, with Name as "Func" or "Type.Method".
var h7Generic = map[string]string{
	"internal/logging":        "a logger that travels in a context (With, From). It decides nothing. It showed as a step because the request value that carries the context feeds later calls",
	"schema":                  "the provider-neutral message types and their accessors (WireFor, IsResponses, TextTokens). It is the data model of every step, not a step",
	"components.Report.Gate":  "sets a label on a report record that the host fills in itself",
	"components.Report.GateN": "sets a label and a count on a report record that the host fills in itself",
}

// h7ExemptDirs are not library packages and not hosts.
var h7ExemptDirs = []string{"cmd", "examples", "internal/archcheck"}

const h7Module = "github.com/rossoctl/context-guru"

var (
	h7StdMu    sync.Mutex
	h7StdCache = map[string]bool{}
)

// h7InGoroot says that an import path names a package of the standard library. It trusts
// runtime.GOROOT(). With a wrong root, a std path has no dot in its first element and counts as a
// library package, so every std call becomes a step. "go vet" always supplies a valid root.
func h7InGoroot(path string) bool {
	h7StdMu.Lock()
	defer h7StdMu.Unlock()
	if v, ok := h7StdCache[path]; ok {
		return v
	}
	st, err := os.Stat(filepath.Join(runtime.GOROOT(), "src", filepath.FromSlash(path)))
	v := err == nil && st.IsDir()
	h7StdCache[path] = v
	return v
}

// h7LibDir returns the module-relative directory of a library package, or "". The path of a
// package of this module starts with the module path. The testdata packages have a short path
// with no dot in the first element, and are not in the standard library.
func h7LibDir(path string) string {
	var dir string
	switch {
	case strings.HasPrefix(path, h7Module+"/"):
		dir = strings.TrimPrefix(path, h7Module+"/")
	default:
		if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") || h7InGoroot(path) {
			return ""
		}
		dir = path
	}
	if archcheck.IsHostDir(dir) {
		return ""
	}
	for _, e := range h7ExemptDirs {
		if dir == e || strings.HasPrefix(dir, e+"/") {
			return ""
		}
	}
	return dir
}

// h7Step is one library call.
type h7Step struct {
	id     int
	pos    token.Pos
	dir    string // the library package
	name   string // "pkg.Func" or "pkg.Type.Method"
	inputs []int  // the steps whose result reaches this one
}

type h7Walker struct {
	pass  *analysis.Pass
	steps []*h7Step
	memo  map[*ast.CallExpr][]int
	taint map[types.Object][]int
	// ret collects the steps that reach a return value of the function literal being read.
	ret []int
}

func h7Union(sets ...[]int) []int {
	var out []int
	seen := map[int]bool{}
	for _, s := range sets {
		for _, v := range s {
			if !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}

// stmts walks the statements of a body in source order. It evaluates each expression once.
func (w *h7Walker) stmts(n ast.Node) {
	ast.Inspect(n, func(c ast.Node) bool {
		switch s := c.(type) {
		case *ast.AssignStmt:
			var rhs [][]int
			for _, r := range s.Rhs {
				rhs = append(rhs, w.eval(r))
			}
			for _, l := range s.Lhs {
				w.evalLHS(l)
			}
			for i, l := range s.Lhs {
				src := h7Union(rhs...)
				if len(s.Lhs) == len(s.Rhs) {
					src = rhs[i]
				}
				w.assign(l, src, s.Tok == token.ASSIGN || s.Tok == token.DEFINE)
			}
			return false
		case *ast.ValueSpec:
			var rhs [][]int
			for _, r := range s.Values {
				rhs = append(rhs, w.eval(r))
			}
			for i, l := range s.Names {
				src := h7Union(rhs...)
				if len(s.Names) == len(s.Values) {
					src = rhs[i]
				}
				w.assign(l, src, true)
			}
			return false
		case *ast.ReturnStmt:
			for _, r := range s.Results {
				w.ret = h7Union(w.ret, w.eval(r))
			}
			return false
		case *ast.RangeStmt:
			src := w.eval(s.X)
			if s.Key != nil {
				w.assign(s.Key, src, false)
			}
			if s.Value != nil {
				w.assign(s.Value, src, false)
			}
			w.stmts(s.Body)
			return false
		case ast.Expr:
			w.eval(s)
			return false
		}
		return true
	})
}

func (w *h7Walker) evalLHS(l ast.Expr) {
	if _, ok := l.(*ast.Ident); !ok {
		w.eval(l)
	}
}

func (w *h7Walker) assign(l ast.Expr, src []int, overwrite bool) {
	var obj types.Object
	switch x := l.(type) {
	case *ast.Ident:
		obj = w.pass.TypesInfo.ObjectOf(x)
	case *ast.SelectorExpr:
		// a field write: x.f = A(). The value flows into x.
		if id, ok := x.X.(*ast.Ident); ok {
			obj = w.pass.TypesInfo.ObjectOf(id)
			overwrite = false
		}
	}
	if obj == nil {
		return
	}
	if overwrite {
		w.taint[obj] = src
	} else {
		w.taint[obj] = h7Union(w.taint[obj], src)
	}
}

// eval returns the steps whose result reaches the value of an expression.
func (w *h7Walker) eval(e ast.Expr) []int {
	switch x := e.(type) {
	case nil:
		return nil
	case *ast.Ident:
		return w.taint[w.pass.TypesInfo.ObjectOf(x)]
	case *ast.FuncLit:
		// The value of a literal is what its body returns: a call of the literal yields it.
		saved := w.ret
		w.ret = nil
		w.stmts(x.Body)
		out := w.ret
		w.ret = saved
		return out
	case *ast.CallExpr:
		return w.call(x)
	}
	var out []int
	ast.Inspect(e, func(c ast.Node) bool {
		if c == e {
			return true
		}
		if ce, ok := c.(ast.Expr); ok {
			out = h7Union(out, w.eval(ce))
			return false
		}
		return true
	})
	return out
}

func (w *h7Walker) call(c *ast.CallExpr) []int {
	if v, ok := w.memo[c]; ok {
		return v
	}
	w.memo[c] = nil // a guard against a cycle
	return w.callAs(c, false)
}

// evalArg returns the steps that reach the value of one argument of a call. A call that builds a
// function value is no step there, and a function literal does not give its returns to the call.
//
// The rule assumes that building a function value does nothing. The limits are in the doc of the
// check, in the paragraph on a call that builds a function value.
func (w *h7Walker) evalArg(a ast.Expr) []int {
	switch x := ast.Unparen(a).(type) {
	case *ast.FuncLit:
		first := len(w.steps)
		saved := w.ret
		w.ret = nil
		w.stmts(x.Body) // a chain inside the body still counts
		var out []int
		for _, id := range w.ret {
			if id < first { // a value of the host that the body returns, not a step of the body
				out = append(out, id)
			}
		}
		w.ret = saved
		return out
	case *ast.CallExpr:
		if h7IsFuncValue(w.pass.TypesInfo.TypeOf(x)) {
			if v, ok := w.memo[x]; ok {
				return v
			}
			w.memo[x] = nil
			return w.callAs(x, true)
		}
	}
	return w.eval(a)
}

// h7IsFuncValue says that a type is a function type, such as func(...) or a named option type.
func h7IsFuncValue(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

// callAs reads a call. With asValue, the call only builds a function value for the call that takes
// it, so it is no step: it passes its inputs on.
func (w *h7Walker) callAs(c *ast.CallExpr, asValue bool) []int {
	in := w.eval(c.Fun)
	for _, a := range c.Args {
		in = h7Union(in, w.evalArg(a))
	}
	out := in
	if asValue {
		w.memo[c] = out
		return out
	}
	if fn, ok := typeutil.Callee(w.pass.TypesInfo, c).(*types.Func); ok && fn.Pkg() != nil {
		if dir := h7LibDir(fn.Pkg().Path()); dir != "" && !h7IsGeneric(dir, fn) {
			s := &h7Step{id: len(w.steps), pos: c.Pos(), dir: dir, name: h7Name(fn), inputs: in}
			w.steps = append(w.steps, s)
			out = []int{s.id}
		}
	}
	w.memo[c] = out
	return out
}

func h7IsGeneric(dir string, fn *types.Func) bool {
	if h7Generic[dir] != "" {
		return true
	}
	name := h7Name(fn)
	_, rest, _ := strings.Cut(name, ".") // drop the package name
	return h7Generic[dir+"."+rest] != ""
}

func h7Name(fn *types.Func) string {
	name := fn.Name()
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		t := sig.Recv().Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		if n, ok := t.(*types.Named); ok {
			name = n.Obj().Name() + "." + name
		}
	}
	return fn.Pkg().Name() + "." + name
}

// h7IsHandler says that a function has the parameters (http.ResponseWriter, *http.Request).
func h7IsHandler(pass *analysis.Pass, ft *ast.FuncType) bool {
	if ft.Params == nil {
		return false
	}
	var types_ []string
	for _, f := range ft.Params.List {
		t := pass.TypesInfo.TypeOf(f.Type)
		if t == nil {
			return false
		}
		n := len(f.Names)
		if n == 0 {
			n = 1
		}
		for i := 0; i < n; i++ {
			types_ = append(types_, t.String())
		}
	}
	return len(types_) == 2 && types_[0] == "net/http.ResponseWriter" && types_[1] == "*net/http.Request"
}

// h7BestChain returns the best chain of the steps. A chain needs at least minSteps steps and
// minPkgs distinct packages. Among the chains, the rule is, in this order:
//
//  1. the most distinct packages;
//  2. the most steps, so the message shows the fullest order;
//  3. the earliest position of the first step in the source;
//  4. the names of the steps, joined, in string order.
//
// The rule uses only the chain itself, never the order of a traversal, so the same code always
// gives the same chain. A chain is a path from a step that has no input to a step that feeds
// nothing on the path.
func h7BestChain(steps []*h7Step, minSteps, minPkgs int) []*h7Step {
	var best []*h7Step // in the order of the run: the first step first
	budget := 20000
	var walk func(s *h7Step, path []*h7Step)
	walk = func(s *h7Step, path []*h7Step) {
		if budget <= 0 {
			return
		}
		budget--
		path = append(path, s)
		if len(s.inputs) == 0 {
			if len(path) >= minSteps {
				chain := make([]*h7Step, len(path))
				for i, p := range path {
					chain[len(path)-1-i] = p // the path was built from the last step back
				}
				if h7Pkgs(chain) >= minPkgs && (best == nil || h7Better(chain, best)) {
					best = chain
				}
			}
			return
		}
		for _, in := range s.inputs {
			walk(steps[in], path)
		}
	}
	for _, s := range steps {
		walk(s, nil)
	}
	return best
}

func h7Pkgs(chain []*h7Step) int {
	pk := map[string]bool{}
	for _, p := range chain {
		pk[p.dir] = true
	}
	return len(pk)
}

func h7Names(chain []*h7Step) string {
	names := make([]string, len(chain))
	for i, s := range chain {
		names[i] = s.name
	}
	return strings.Join(names, " -> ")
}

// h7Better says that chain a ranks above chain b by the rule of h7BestChain.
func h7Better(a, b []*h7Step) bool {
	if pa, pb := h7Pkgs(a), h7Pkgs(b); pa != pb {
		return pa > pb
	}
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	if a[0].pos != b[0].pos {
		return a[0].pos < b[0].pos
	}
	return h7Names(a) < h7Names(b)
}

func runH7(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	var out []archcheck.Finding
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		w := &h7Walker{pass: pass, memo: map[*ast.CallExpr][]int{}, taint: map[types.Object][]int{}}
		w.stmts(fd.Body)
		minSteps := 3
		if h7IsHandler(pass, fd.Type) {
			minSteps = 4
		}
		chain := h7BestChain(w.steps, minSteps, 3)
		if chain == nil {
			continue
		}
		out = append(out, archcheck.Finding{
			Pos: fd.Name.Pos(),
			Msg: h7FuncName(fd) + " runs library steps " + h7Names(chain) + " in a fixed order; move the sequence into a library function so every host in this module gets it",
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Pos < out[j].Pos })
	return out
}

func h7FuncName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if ix, ok := t.(*ast.IndexExpr); ok {
		t = ix.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}
