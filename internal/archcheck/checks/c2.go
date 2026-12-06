package checks

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/internal/archcheck"
)

// C2 finds library code that reads a client header. CLAUDE.md, "Client-specific code", rule 2:
// "Library code takes the agent.Client value. It never reads User-Agent or a vendor header again."
//
// A library package is every package of the module except the host packages (proxy, proxyapp,
// dash, cmd, examples) and except agent and agent/<client>, where agent.Identify lives. The check
// uses type information, so a renamed import or a header held in a variable cannot hide a read.
//
// It reports:
//  1. a call of (*http.Request).UserAgent;
//  2. a read of http.Header (or textproto.MIMEHeader) by Get, Values or an index, when the key is
//     a constant that names User-Agent or a vendor header;
//  3. a read with a key that is not a constant. A computed key can hide a vendor header, so the
//     check cannot judge it. It counts as a finding and says "cannot check".
//
// A write (h.Set, h.Add, h.Del, h["k"] = v) and a header literal are not reads.
func init() {
	archcheck.Register(archcheck.Check{
		ID:   "c2",
		Doc:  `library code reads User-Agent or a vendor header; take agent.Client from the host instead`,
		Mode: archcheck.Block,
		Run:  runC2,
	})
}

// c2Excluded are the module-relative directories that may read client headers: proxy, proxyapp,
// dash, all of cmd, all of examples, and agent with agent/<client>, which own the client rules.
// It matches the host list of internal/boundary (hostPackages) for these directories only. It is
// stricter than boundary on purpose for internal/modelinfo/litellm, models/litellm and
// dispatch/dispatchtest: boundary treats them as hosts because they send requests, but they are
// not hosts of the client rules, so c2 judges them as library code. The list is not
// archcheck.HostDirs: that list is the hosts of CLAUDE.md only (cmd/context-guru-proxy, not all of
// cmd), and c2 also excludes examples, all of cmd, and agent. A library package that must
// read a header takes the agent.Client value from its host instead.
var c2Excluded = []string{"proxy", "proxyapp", "dash", "cmd", "examples", "agent"}

func c2IsLibrary(pkgPath string) bool {
	p := archcheck.RelDir(pkgPath)
	for _, e := range c2Excluded {
		if p == e || strings.HasPrefix(p, e+"/") {
			return false
		}
	}
	return true
}

// c2Exact and c2Prefix come from the agent package, which builds them from the constants of the
// agent packages. A new client header is covered when it is added there. This file names no
// client header. agent does not import archcheck, so the dependency has one direction.
var (
	c2Exact  = lowerSet(agent.ClientHeaders())
	c2Prefix = lowerList(agent.ClientHeaderPrefixes())
)

func lowerSet(in []string) map[string]bool {
	m := map[string]bool{}
	for _, s := range in {
		m[strings.ToLower(s)] = true
	}
	return m
}

func lowerList(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strings.ToLower(s)
	}
	return out
}

// c2IsClientHeader says whether a header key is in agent.ClientHeaders or starts with one of
// agent.ClientHeaderPrefixes. Other keys are generic: content-type, content-encoding,
// content-length, accept, accept-encoding, authorization, x-api-key, host, the protocol headers
// that a library copies to build a request (anthropic-version, anthropic-beta, openai-*), and the
// x-context-guru-* headers that a host sets for all clients (x-context-guru-session,
// x-request-kind).
func c2IsClientHeader(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if c2Exact[k] {
		return true
	}
	for _, p := range c2Prefix {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

func runC2(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	if pass == nil || pass.TypesInfo == nil || !c2IsLibrary(pass.Pkg.Path()) {
		return nil
	}
	info := pass.TypesInfo
	writes := map[ast.Expr]bool{} // index expressions on the left of an assignment
	var out []archcheck.Finding
	report := func(pos token.Pos, key ast.Expr) {
		if key == nil {
			out = append(out, archcheck.Finding{Pos: pos, Msg: `library code reads User-Agent; take agent.Client from the host instead`})
			return
		}
		tv, ok := info.Types[key]
		if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
			out = append(out, archcheck.Finding{Pos: pos, Msg: `library code reads a header with a computed key (cannot check); take agent.Client from the host instead`})
			return
		}
		name := constant.StringVal(tv.Value)
		if c2IsClientHeader(name) {
			out = append(out, archcheck.Finding{Pos: pos, Msg: `library code reads ` + name + `; take agent.Client from the host instead`})
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if n.Tok == token.ASSIGN || n.Tok == token.DEFINE {
				for _, l := range n.Lhs {
					writes[l] = true
				}
			}
		case *ast.CallExpr:
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			fn, ok := info.Uses[sel.Sel].(*types.Func)
			if !ok || fn.Pkg() == nil {
				return true
			}
			recv := c2Receiver(fn)
			switch {
			case fn.Pkg().Path() == "net/http" && recv == "Request" && fn.Name() == "UserAgent":
				report(n.Pos(), nil)
			case c2IsHeaderType(fn.Pkg().Path(), recv) && (fn.Name() == "Get" || fn.Name() == "Values"):
				arg := 0
				if s, ok := info.Selections[sel]; ok && s.Kind() == types.MethodExpr {
					arg = 1 // Header.Get(h, key)
				}
				if len(n.Args) > arg {
					report(n.Pos(), n.Args[arg])
				}
			}
		case *ast.IndexExpr:
			if writes[n] {
				return true
			}
			if named, ok := types.Unalias(info.TypeOf(n.X)).(*types.Named); ok && named.Obj().Pkg() != nil &&
				c2IsHeaderType(named.Obj().Pkg().Path(), named.Obj().Name()) {
				report(n.Pos(), n.Index)
			}
		}
		return true
	})
	return out
}

// c2Receiver returns the name of the named receiver type of a method, or "".
func c2Receiver(fn *types.Func) string {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return ""
	}
	t := sig.Recv().Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}

func c2IsHeaderType(pkgPath, name string) bool {
	return (pkgPath == "net/http" && name == "Header") || (pkgPath == "net/textproto" && name == "MIMEHeader")
}
