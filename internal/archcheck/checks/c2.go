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

// c2Excluded are the module-relative directories that may read client headers: the host
// packages, and the agent packages that own the client rules.
var c2Excluded = []string{"proxy", "proxyapp", "dash", "cmd", "examples", "agent"}

const c2Module = "github.com/rossoctl/context-guru"

func c2IsLibrary(pkgPath string) bool {
	p := pkgPath
	if i := strings.Index(p, " ["); i >= 0 {
		p = p[:i]
	}
	p = strings.TrimSuffix(p, "_test")
	p = strings.TrimPrefix(strings.TrimPrefix(p, c2Module), "/")
	for _, e := range c2Excluded {
		if p == e || strings.HasPrefix(p, e+"/") {
			return false
		}
	}
	return true
}

// c2Exact are header names that only one client, or the HTTP client itself, sends. Each line
// names the file in agent/ that reads it today.
var c2Exact = map[string]bool{
	"user-agent":            true, // agent/identify.go, agent/codex/codex.go
	"originator":            true, // agent/codex/codex.go
	"session-id":            true, // agent/codex/codex.go (SessionHeader)
	"thread-id":             true, // agent/codex/codex.go (ThreadHeader)
	"x-task-id":             true, // agent/identify.go (TaskIDHeader, Bob)
	"x-context-guru-client": true, // agent/pi/pi.go (ClientHeader). Only Pi sends it, so it is a client header although it has the x-context-guru prefix.
}

// c2Prefix are vendor header families. A key matches when it equals the prefix, or starts with
// the prefix and a dash.
var c2Prefix = []string{
	"x-stainless",   // the Anthropic and OpenAI SDKs
	"anthropic",     // anthropic-version, anthropic-beta
	"openai",        // openai-organization, openai-beta
	"x-app",         // Claude Code
	"x-claude-code", // agent/claudecode/claudecode.go (AgentHeader)
	"x-codex",       // agent/codex/codex.go
	"x-opencode",    // agent/opencode/identify.go
	"x-pi",          // Pi
	"x-bob",         // Bob
}

// c2IsClientHeader says whether a header key names User-Agent or a vendor header. Other keys are
// generic: content-type, content-encoding, content-length, accept, accept-encoding,
// authorization, x-api-key, host, and the x-context-guru-* headers that a host sets for all
// clients (x-context-guru-session, x-request-kind), except x-context-guru-client.
func c2IsClientHeader(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if c2Exact[k] {
		return true
	}
	for _, p := range c2Prefix {
		if k == p || strings.HasPrefix(k, p+"-") {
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
