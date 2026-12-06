package checks

import (
	_ "embed"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
	"github.com/rossoctl/context-guru/internal/archcheck/h1index"
)

// H1 finds a constant in a host package that a library package already has (CLAUDE.md, "Rules
// for a change in a host package", rule 3). It finds two cases:
//
//  1. The host constant has the same typed value as an exported library constant, and the value
//     is not trivial (0, 1, -1, "", booleans, ints below 10, common HTTP status codes).
//  2. The host constant has a name that starts with Default, Max or Min, and a library package
//     has an exported constant of the same name with any value. This finds a copy that differs.
//
// A host constant whose value is a reference to a library constant, with or without a type
// conversion, is not a copy. It cannot drift. The check skips it.
//
// The vettool sees only the package it analyzes and its imports. A host package that does not
// import the library with the twin would miss it. So the check reads an index of every exported
// library constant, h1_index.txt, which is embedded in the binary. "make archcheck-update"
// rewrites it. A stale index fails the vet run itself: on a library package, the check reports each
// exported constant that the index lacks or lists with another value. TestH1IndexIsFresh also
// checks the whole file. A constant that left the library stays in the index until the next
// update; only the test sees that.
func init() {
	archcheck.Register(archcheck.Check{
		ID:   "h1",
		Doc:  `a constant in a host package copies the value, or the name, of a library constant`,
		Mode: archcheck.Block,
		// No scope: the check also runs on library packages, for the freshness of the index.
		Run: runH1,
	})
}

// H1Hosts are the host directories. They are also the scope of H5.
var H1Hosts = []string{"proxy", "proxyapp", "dash", "cmd/context-guru-proxy"}

//go:embed h1_index.txt
var h1IndexText string

var (
	h1Once   sync.Once
	h1Index  []h1index.Entry
	h1ByName map[string][]h1index.Entry
	h1Lines  map[string]bool // exact index lines
	h1Keys   map[string]bool // "dir\tName" of each index line
)

func loadH1Index() {
	h1Once.Do(func() {
		var err error
		h1Index, err = h1index.Parse(h1IndexText)
		if err != nil {
			panic("archcheck h1: " + err.Error())
		}
		h1ByName = map[string][]h1index.Entry{}
		h1Lines, h1Keys = map[string]bool{}, map[string]bool{}
		for _, ln := range strings.Split(h1IndexText, "\n") {
			if ln != "" && !strings.HasPrefix(ln, "#") {
				h1Lines[ln] = true
				if f := strings.SplitN(ln, "\t", 3); len(f) == 3 {
					h1Keys[f[0]+"\t"+f[1]] = true
				}
			}
		}
		for _, e := range h1Index {
			h1ByName[e.Name] = append(h1ByName[e.Name], e)
		}
	})
}

func runH1(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	loadH1Index()
	dir := h1Dir(pass.Pkg.Path())
	if !h1index.IsHost(dir, H1Hosts) {
		return h1Fresh(pass, file, dir)
	}
	var out []archcheck.Finding
	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if name.Name == "_" {
					continue
				}
				val, typ, ok := h1Value(pass, gd.Tok, vs, i, name)
				if !ok {
					continue
				}
				// A reference to another constant cannot drift. It is not a copy.
				if i < len(vs.Values) && h1IsAlias(pass, vs.Values[i]) {
					continue
				}
				if e, found := h1Twin(name.Name, val, typ); found {
					out = append(out, archcheck.Finding{
						Pos: name.Pos(),
						Msg: fmt.Sprintf("%s = %s copies %s.%s; use the library constant", name.Name, h1Show(val, typ), e.Dir, e.Name),
					})
				}
			}
		}
	}
	return out
}

// h1Value returns the constant value and type of one declared name. A var counts only when its
// initializer is a constant expression.
func h1Value(pass *analysis.Pass, tok token.Token, vs *ast.ValueSpec, i int, name *ast.Ident) (constant.Value, types.Type, bool) {
	if tok == token.CONST {
		if c, ok := pass.TypesInfo.Defs[name].(*types.Const); ok {
			return c.Val(), c.Type(), true
		}
		return nil, nil, false
	}
	if i >= len(vs.Values) || len(vs.Values) != len(vs.Names) {
		return nil, nil, false
	}
	tv, ok := pass.TypesInfo.Types[vs.Values[i]]
	if !ok || tv.Value == nil {
		return nil, nil, false
	}
	typ := tv.Type
	if obj := pass.TypesInfo.Defs[name]; obj != nil {
		typ = obj.Type()
	}
	return tv.Value, typ, true
}

func h1Show(v constant.Value, t types.Type) string {
	s := h1index.Value(v)
	if v.Kind() == constant.String {
		s = v.String()
	}
	if n, ok := t.(*types.Named); ok && n.Obj().Name() == "Duration" {
		return s + " (" + t.String() + ")"
	}
	return s
}

var h1HTTPStatus = map[int64]bool{
	100: true, 200: true, 201: true, 202: true, 204: true, 206: true, 301: true, 302: true, 304: true, 307: true, 308: true,
	400: true, 401: true, 403: true, 404: true, 405: true, 408: true, 409: true, 410: true, 413: true, 415: true,
	422: true, 429: true, 500: true, 501: true, 502: true, 503: true, 504: true,
}

// h1Trivial says whether a value is too common to count as a copy.
func h1Trivial(v constant.Value) bool {
	switch v.Kind() {
	case constant.Bool:
		return true
	case constant.String:
		return len(constant.StringVal(v)) < 3
	case constant.Int:
		n, ok := constant.Int64Val(v)
		return ok && (n > -10 && n < 10 || h1HTTPStatus[n])
	case constant.Float:
		f, _ := constant.Float64Val(v)
		return f == 0 || f == 1 || f == -1 || f == 0.5
	}
	return false
}

func h1HasPrefix(name string) bool {
	n := strings.ToUpper(name[:1]) + name[1:]
	return strings.HasPrefix(n, "Default") || strings.HasPrefix(n, "Max") || strings.HasPrefix(n, "Min")
}

func h1Untyped(t string) bool { return strings.HasPrefix(t, "untyped ") }

// h1Twin finds the library constant that the host constant copies. The same name wins. Then the
// name with most shared words wins. The index is sorted, so the choice is stable.
func h1Twin(name string, v constant.Value, typ types.Type) (h1index.Entry, bool) {
	exported := strings.ToUpper(name[:1]) + name[1:]
	if h1HasPrefix(name) {
		if es := h1ByName[exported]; len(es) > 0 {
			return es[0], true
		}
	}
	if h1Trivial(v) {
		return h1index.Entry{}, false
	}
	want := h1index.Value(v)
	ts := types.TypeString(typ, nil)
	var best *h1index.Entry
	bestScore := -1
	for i := range h1Index {
		e := &h1Index[i]
		if e.Value != want || e.Kind != v.Kind() {
			continue
		}
		if e.Type != ts && !h1Untyped(e.Type) && !h1Untyped(ts) {
			continue
		}
		if e.Name == exported {
			return *e, true
		}
		// A number is a common value (16, 4096, 30s), so the same value alone proves
		// nothing. These need a shared word in the names, as in maxOverrideIdle and MaxOverrideIdle.
		score := h1SharedWords(name, e.Name)
		if h1Weak(v, ts) && score == 0 {
			continue
		}
		if best == nil || score > bestScore {
			best, bestScore = e, score
		}
	}
	if best != nil {
		return *best, true
	}
	return h1index.Entry{}, false
}

// h1Weak says whether a value is common by chance: any number (int, float, duration). A string is
// specific enough to count alone.
func h1Weak(v constant.Value, _ string) bool {
	return v.Kind() == constant.Int || v.Kind() == constant.Float
}

var h1CamelBreak = regexp.MustCompile(`[A-Z]+[a-z0-9]*|[a-z0-9]+`)

// h1Stop are words that many constants share and that say nothing about what is copied.
var h1Stop = map[string]bool{
	"default": true, "max": true, "min": true, "ttl": true, "timeout": true, "interval": true,
	"age": true, "window": true, "duration": true, "after": true, "every": true, "for": true,
	"of": true, "the": true, "per": true, "limit": true, "gap": true, "span": true, "cache": true,
}

func h1Words(name string) map[string]bool {
	out := map[string]bool{}
	for _, w := range h1CamelBreak.FindAllString(name, -1) {
		w = strings.ToLower(w)
		if !h1Stop[w] {
			out[w] = true
		}
	}
	return out
}

func h1SharedWords(a, b string) int {
	wb := h1Words(b)
	n := 0
	for w := range h1Words(a) {
		if wb[w] {
			n++
		}
	}
	return n
}

// h1Dir is the module-relative directory of a package path.
func h1Dir(pkgPath string) string {
	p := pkgPath
	if i := strings.Index(p, " ["); i >= 0 {
		p = p[:i]
	}
	p = strings.TrimSuffix(p, "_test")
	p = strings.TrimPrefix(p, "github.com/rossoctl/context-guru")
	return strings.TrimPrefix(p, "/")
}

// h1IsAlias says whether an initializer is a reference to a constant, with or without a type
// conversion or parentheses around it: X = keepalive.Max, X = time.Duration(keepalive.Max).
func h1IsAlias(pass *analysis.Pass, e ast.Expr) bool {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.CallExpr:
			if len(x.Args) != 1 || !pass.TypesInfo.Types[x.Fun].IsType() {
				return false
			}
			e = x.Args[0]
		case *ast.Ident:
			_, ok := pass.TypesInfo.Uses[x].(*types.Const)
			return ok
		case *ast.SelectorExpr:
			_, ok := pass.TypesInfo.Uses[x.Sel].(*types.Const)
			return ok
		default:
			return false
		}
	}
}

// h1Fresh runs on a library package. It reports each exported constant of the file that the
// index lacks or lists with another value. So a stale index fails the vet run, not only a test.
func h1Fresh(pass *analysis.Pass, file *ast.File, dir string) []archcheck.Finding {
	if dir == "" || h1index.IsHost(dir, []string{"internal/archcheck"}) || strings.Contains(dir, "testdata") {
		return nil
	}
	var out []archcheck.Finding
	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			for _, name := range spec.(*ast.ValueSpec).Names {
				c, ok := pass.TypesInfo.Defs[name].(*types.Const)
				if !ok || !c.Exported() || h1Lines[h1index.Line(dir, name.Name, c)] {
					continue
				}
				what := "is not in the h1 index"
				if h1Keys[dir+"\t"+name.Name] {
					what = "has another value in the h1 index"
				}
				out = append(out, archcheck.Finding{
					Pos: name.Pos(),
					Msg: fmt.Sprintf("library constant %s %s: run \"make archcheck-update\"", name.Name, what),
				})
			}
		}
	}
	return out
}
