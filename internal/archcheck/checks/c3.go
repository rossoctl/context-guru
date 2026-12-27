package checks

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/agent/bob"
	"github.com/rossoctl/context-guru/internal/archcheck"
)

// C3 finds a client that is chosen by the route path. CLAUDE.md, "Client-specific code", rule 1:
// "Find the client by its headers and User-Agent, not by the route path. A path may break a tie.
// One exception: an agent that owns a route, such as Bob's gateway." Rule 5: code in proxy/ or
// internal/ must not depend on the proxy's route paths.
//
// C3 is a rule of thumb. It runs in block mode since the traffic test on #1712 found no new finding. It uses type information. It reports, in
// non-test code outside agent/ and agent/<client>:
//
//  1. A path test and a client name in one place. A path test is a condition on a request path:
//     r.URL.Path (also RawPath, EscapedPath(), RequestURI), or a string named path, route, upPath,
//     urlPath, reqPath, routePath or upstreamPath, compared with a constant that starts with "/"
//     (== or !=), or given to a strings function (HasPrefix, HasSuffix, Contains and so on). The
//     bare name "path" counts only inside a function that takes an http.Request or an
//     http.ResponseWriter. The test is "in one place" with a client name when
//     - it is an "if" condition or a "case" of a switch, and the branch returns, assigns or passes
//     an agent.Client value, or names a client (an agent.Client* constant, or a constant string
//     that equals a client name from agent.ClientNames), or
//     - it is one operand of "&&" or "||", and the other operand names a client.
//  2. Any read of the route path in a library package (every package except the hosts proxy,
//     proxyapp, dash and cmd, and except examples and agent): "library code reads the route path;
//     take it from the host" (rule 5). The read is the URL.Path, URL.RawPath, URL.EscapedPath(),
//     URL.RequestURI() or RequestURI of a net/http.Request. A test-support package (see
//     c3IsTestSupport) is skipped for this rule only. A write of r.URL.Path counts as a read, as
//     library code that writes the path also depends on it.
//
// Exempt: the route of an agent that owns it. The test of such a route compares the path with a
// name from agent/bob (bob.ModelPath is Bob's model route, mounted at the host's root with the
// catch-all; see agent/bob/gateway.go and the mount in proxy/proxy.go), or calls a function of
// agent/bob (bob.IsProfile, bob.IsModelInfo). The marker "//arch:ok c3 <reason>" also works.
//
// What C3 does not find:
//   - A client chosen by a path that a helper hides: the helper's own body is checked, but a caller
//     that tests "isCodexRoute(r)" is not (the test has no path value in sight).
//   - A path held in a variable with another name, or in a struct field of another name.
//   - The mux pattern (Request.Pattern, PathValue) and the pattern strings of a route table.
//   - A client chosen by the route through data: a map from path to client, or a table.
//   - A client name that is a computed string, or a name that is a substring of a longer constant.
//   - A path test that has no client name in the same branch, even when a later line uses it.
func init() {
	archcheck.Register(archcheck.Check{
		ID:   "c3",
		Doc:  `a client is chosen by the route path; find it with agent.Identify from headers`,
		Mode: archcheck.Block,
		Run:  runC3,
	})
}

// c3ClientNames are the names a client has as a constant string. They come from agent.ClientNames,
// so this file names no client. A test fails when an agent.Client* constant is missing from it.
var c3ClientNames = lowerSet(agent.ClientNames())

// c3PathNames are the lower-case names of a string that holds a request path. "path" is generic,
// so it counts only in a handler (see c3Handler).
var c3PathNames = map[string]bool{
	"path": true, "route": true, "uppath": true, "urlpath": true, "reqpath": true,
	"routepath": true, "upstreampath": true,
}

// c3IsTestSupport says whether a package is a test-support package: its last path element is
// "testutil", or ends in "test" (dispatchtest, httptest). Such a package is a fake server or a
// contract kit. A fake server reads the path of the request it gets, as its job. The first scan of
// main found only two reads in the library (dispatch/dispatchtest and internal/testutil), and both
// were of this kind, so the read rule skips these packages. The first rule still applies there.
// The suffix test also skips a package such as "latest": a read there is not found.
func c3IsTestSupport(pkgPath string) bool {
	p := archcheck.RelDir(pkgPath)
	last := p[strings.LastIndex(p, "/")+1:]
	return last == "testutil" || strings.HasSuffix(last, "test")
}

// c3IsAgent says whether a package is agent or agent/<client>. The agent packages own the client
// rules, so C3 reads nothing there.
func c3IsAgent(pkgPath string) bool {
	p := archcheck.RelDir(pkgPath)
	return p == "agent" || strings.HasPrefix(p, "agent/")
}

// c3IsBobPkg says whether a package path is agent/bob, where the route of Bob's gateway lives.
func c3IsBobPkg(path string) bool {
	return archcheck.RelDir(path) == "agent/bob"
}

func runC3(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	if pass == nil || pass.TypesInfo == nil || c3IsAgent(pass.Pkg.Path()) {
		return nil
	}
	w := &c3Walker{info: pass.TypesInfo, lib: c2IsLibrary(pass.Pkg.Path()) && !c3IsTestSupport(pass.Pkg.Path()), seen: map[token.Pos]bool{}}
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		w.visit(n, stack)
		return true
	})
	return w.out
}

type c3Walker struct {
	info *types.Info
	lib  bool
	seen map[token.Pos]bool
	out  []archcheck.Finding
}

func (w *c3Walker) add(pos token.Pos, msg string) {
	if w.seen[pos] {
		return
	}
	w.seen[pos] = true
	w.out = append(w.out, archcheck.Finding{Pos: pos, Msg: msg})
}

func (w *c3Walker) chosen(pos token.Pos, path string) {
	w.add(pos, "the client is chosen by route path ("+path+"); find it with agent.Identify from headers")
}

func (w *c3Walker) visit(n ast.Node, stack []ast.Node) {
	switch n := n.(type) {
	case *ast.SelectorExpr:
		if w.lib && w.isRequestPathRead(n) {
			w.add(n.Pos(), "library code reads the route path; take it from the host")
		}
	case *ast.CallExpr:
		if w.lib && w.isRequestPathCall(n) {
			w.add(n.Pos(), "library code reads the route path; take it from the host")
		}
	case *ast.IfStmt:
		if text, ok := w.pathTest(n.Cond, stack); ok {
			if w.branchNamesClient(n.Body) || (n.Else != nil && w.branchNamesClient(n.Else)) {
				w.chosen(n.Cond.Pos(), text)
			}
		}
	case *ast.CaseClause:
		sw := c3Switch(stack)
		if sw == nil || len(n.Body) == 0 && len(n.List) == 0 {
			return
		}
		text, ok := "", false
		for _, e := range n.List {
			if sw.Tag != nil {
				// switch <path> { case "/x": }
				if w.isPathValue(sw.Tag, stack) {
					if c, isc := w.constString(e); isc && strings.HasPrefix(c, "/") && !w.isBobRoute(e) {
						text, ok = c, true
					}
				}
			} else if t, k := w.pathTest(e, stack); k {
				text, ok = t, true
			}
		}
		if ok {
			body := &ast.BlockStmt{List: n.Body}
			if w.branchNamesClient(body) {
				w.chosen(n.Pos(), text)
			}
		}
	case *ast.BinaryExpr:
		if n.Op == token.LAND || n.Op == token.LOR {
			if text, ok := w.pathTest(n.X, stack); ok && w.namesClient(n.Y) {
				w.chosen(n.Pos(), text)
			} else if text, ok := w.pathTest(n.Y, stack); ok && w.namesClient(n.X) {
				w.chosen(n.Pos(), text)
			}
		}
	}
}

// c3Switch returns the switch statement of the case clause on top of the stack, or nil.
func c3Switch(stack []ast.Node) *ast.SwitchStmt {
	for i := len(stack) - 2; i >= 0; i-- {
		if sw, ok := stack[i].(*ast.SwitchStmt); ok {
			return sw
		}
		if _, ok := stack[i].(*ast.CaseClause); ok {
			return nil
		}
	}
	return nil
}

// pathTest looks in a condition for a test on a request path. It returns the text of the path (the
// constant it is compared with, or the expression), and false when there is no such test. A test
// that is exempt (the route of Bob's gateway) is not a path test.
func (w *c3Walker) pathTest(cond ast.Expr, stack []ast.Node) (string, bool) {
	var text string
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		if found {
			return false
		}
		switch n := n.(type) {
		case *ast.BinaryExpr:
			if n.Op == token.EQL || n.Op == token.NEQ {
				for _, pair := range [][2]ast.Expr{{n.X, n.Y}, {n.Y, n.X}} {
					if !w.isPathValue(pair[0], stack) {
						continue
					}
					if c, ok := w.constString(pair[1]); ok && strings.HasPrefix(c, "/") && !w.isBobRoute(pair[1]) {
						text, found = c, true
						return false
					}
				}
			}
		case *ast.CallExpr:
			if w.isBobCall(n) {
				return false
			}
			if w.isStringsPredicate(n) && len(n.Args) > 0 && w.isPathValue(n.Args[0], stack) {
				// strings.HasPrefix(path, bob.ModelPath): the route of Bob's gateway is exempt.
				for _, a := range n.Args[1:] {
					if w.isBobRoute(a) {
						return false
					}
				}
				text, found = types.ExprString(n.Args[0]), true
				if len(n.Args) > 1 {
					if c, ok := w.constString(n.Args[1]); ok {
						text = c
					}
				}
				return false
			}
		}
		return true
	})
	return text, found
}

// isStringsPredicate says whether a call is a function of the strings package that tests a string.
func (w *c3Walker) isStringsPredicate(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	fn, ok := w.info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "strings" {
		return false
	}
	switch fn.Name() {
	case "HasPrefix", "HasSuffix", "Contains", "ContainsAny", "EqualFold", "Index", "LastIndex", "Count":
		return true
	}
	return false
}

// isBobCall says whether a call is a call of a function of agent/bob (bob.IsProfile and so on).
func (w *c3Walker) isBobCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	obj := w.info.Uses[sel.Sel]
	return obj != nil && obj.Pkg() != nil && c3IsBobPkg(obj.Pkg().Path())
}

// isBobRoute says whether an expression is a name from agent/bob, or has the value of Bob's model
// route. That route is owned by an agent, so a test on it is exempt.
func (w *c3Walker) isBobRoute(e ast.Expr) bool {
	var id *ast.Ident
	switch e := e.(type) {
	case *ast.Ident:
		id = e
	case *ast.SelectorExpr:
		id = e.Sel
	}
	if id != nil {
		if obj := w.info.Uses[id]; obj != nil && obj.Pkg() != nil && c3IsBobPkg(obj.Pkg().Path()) {
			return true
		}
	}
	c, ok := w.constString(e)
	return ok && c == bob.ModelPath
}

func (w *c3Walker) constString(e ast.Expr) (string, bool) {
	tv, ok := w.info.Types[e]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

// isPathValue says whether e holds a request path.
func (w *c3Walker) isPathValue(e ast.Expr, stack []ast.Node) bool {
	e = ast.Unparen(e)
	if c, ok := e.(*ast.CallExpr); ok {
		// r.URL.EscapedPath()
		return w.isRequestPathCall(c)
	}
	if sel, ok := e.(*ast.SelectorExpr); ok && w.isRequestPathRead(sel) {
		return true
	}
	var name string
	switch e := e.(type) {
	case *ast.Ident:
		name = e.Name
	case *ast.SelectorExpr:
		name = e.Sel.Name
	default:
		return false
	}
	if !c3PathNames[strings.ToLower(name)] {
		return false
	}
	t := w.info.TypeOf(e)
	if t == nil {
		return false
	}
	if b, ok := types.Unalias(t).Underlying().(*types.Basic); !ok || b.Kind() != types.String {
		return false
	}
	if strings.EqualFold(name, "path") {
		return c3Handler(w.info, stack)
	}
	return true
}

// c3Handler says whether an enclosing function takes an http.Request or an http.ResponseWriter.
func c3Handler(info *types.Info, stack []ast.Node) bool {
	for _, n := range stack {
		var ft *ast.FuncType
		switch n := n.(type) {
		case *ast.FuncDecl:
			ft = n.Type
		case *ast.FuncLit:
			ft = n.Type
		default:
			continue
		}
		if ft.Params == nil {
			continue
		}
		for _, p := range ft.Params.List {
			t := info.TypeOf(p.Type)
			if ptr, ok := t.(*types.Pointer); ok {
				t = ptr.Elem()
			}
			if named, ok := types.Unalias(t).(*types.Named); ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "net/http" {
				switch named.Obj().Name() {
				case "Request", "ResponseWriter":
					return true
				}
			}
		}
	}
	return false
}

// isRequestURL says whether e is the URL field of a net/http.Request.
func (w *c3Walker) isRequestURL(e ast.Expr) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	return ok && w.isRequestField(sel, "URL")
}

// isRequestField says whether sel selects the named field of a net/http.Request.
func (w *c3Walker) isRequestField(sel *ast.SelectorExpr, field string) bool {
	if sel.Sel.Name != field {
		return false
	}
	s, ok := w.info.Selections[sel]
	if !ok || s.Kind() != types.FieldVal {
		return false
	}
	t := s.Recv()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "net/http" && named.Obj().Name() == "Request"
}

// isRequestPathRead is r.URL.Path, r.URL.RawPath or r.RequestURI.
func (w *c3Walker) isRequestPathRead(sel *ast.SelectorExpr) bool {
	switch sel.Sel.Name {
	case "Path", "RawPath":
		return w.isRequestURL(sel.X)
	case "RequestURI":
		return w.isRequestField(sel, "RequestURI")
	}
	return false
}

// isRequestPathCall is r.URL.EscapedPath() or r.URL.RequestURI().
func (w *c3Walker) isRequestPathCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "EscapedPath" && sel.Sel.Name != "RequestURI") {
		return false
	}
	return w.isRequestURL(sel.X)
}

// isClientType says whether t is agent.Client.
func isClientType(t types.Type) bool {
	if t == nil {
		return false
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Name() == "Client" && archcheck.RelDir(named.Obj().Pkg().Path()) == "agent"
}

// namesClient says whether an expression holds a client name: an agent.Client* constant, or a
// constant string equal to a client name.
func (w *c3Walker) namesClient(e ast.Node) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		ex, ok := n.(ast.Expr)
		if !ok {
			return true
		}
		switch ex := ex.(type) {
		case *ast.Ident, *ast.SelectorExpr, *ast.BasicLit:
			var id *ast.Ident
			switch x := ex.(type) {
			case *ast.Ident:
				id = x
			case *ast.SelectorExpr:
				id = x.Sel
			}
			if id != nil {
				if c, ok := w.info.Uses[id].(*types.Const); ok && c.Pkg() != nil && c3IsAgent(c.Pkg().Path()) && strings.HasPrefix(c.Name(), "Client") {
					found = true
					return false
				}
			}
			if v, ok := w.constString(ex); ok && c3ClientNames[strings.ToLower(v)] {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// branchNamesClient says whether a branch returns, assigns or passes an agent.Client value, or
// names a client.
func (w *c3Walker) branchNamesClient(b ast.Node) bool {
	if w.namesClient(b) {
		return true
	}
	found := false
	isClient := func(e ast.Expr) bool { return isClientType(w.info.TypeOf(e)) }
	ast.Inspect(b, func(n ast.Node) bool {
		if found {
			return false
		}
		switch n := n.(type) {
		case *ast.ReturnStmt:
			for _, e := range n.Results {
				found = found || isClient(e)
			}
		case *ast.AssignStmt:
			for _, e := range n.Rhs {
				found = found || isClient(e)
			}
		case *ast.CallExpr:
			for _, e := range n.Args {
				found = found || isClient(e)
			}
		case *ast.CompositeLit:
			found = found || isClient(n)
			for _, e := range n.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					e = kv.Value
				}
				found = found || isClient(e)
			}
		}
		return !found
	})
	return found
}
