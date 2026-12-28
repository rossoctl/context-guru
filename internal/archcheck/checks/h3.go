package checks

import (
	_ "embed"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// H3 finds a provider wire field that host code reads for its meaning. CLAUDE.md, "What goes in
// the proxy": reading a provider wire format for meaning (usage, cache tokens, stop reasons, tool
// calls, cache marks, server-held history) is business logic, and it lives in a library package.
//
// H3 is a rule of thumb. It runs in block mode since the traffic test on #1712 found no new finding. It finds, in a host package
// (archcheck.HostDirs), non-test files:
//
//  1. a string literal that equals a wire field name: `case "tool_use":`, `b.Type != "tool_use"`,
//     `"stop_reason"` in a body that the host builds or scans;
//  2. a gjson or sjson path argument with such a name in a segment: `Get("usage.input_tokens")`;
//  3. a struct tag `json:"stop_reason"` on a struct that the same package decodes (a call whose
//     name says unmarshal or decode: json, yaml or xml Unmarshal, a Decoder's Decode, a wrapper
//     such as decodeJSON) and never encodes (a struct that the host also encodes for a display
//     is a dashboard key, not a read).
//
// A write counts too: an sjson call, or a map[string]any body that the host builds, is a hit with
// the verb "uses".
//
// The wire field names come from the library packages that parse provider bodies (h3SourceDirs):
// the snake_case and camelCase string literals of their non-test files, plus "usage". The index
// h3_fields.txt holds the names, each with the first library file that holds it. "make
// archcheck-update" rewrites it. A stale index shows itself in the vet run: on a source package,
// the check reports each name that the index lacks. TestH3IndexIsFresh checks the whole file.
//
// What the check skips, so that a hit is a read and not a label:
//   - a key or a value of a map literal whose values are not interfaces (a lookup table, such as
//     an API parameter to an SQL column). A map[string]any is a body that the host builds, so it
//     stays a hit;
//   - the key argument of a method of net/url or net/http (a query parameter, a header);
//   - a literal that is only part of a longer string (SQL text, a message, a log key).
//
// What it cannot see (false negatives): a field name that is not in the index (a rare provider
// field, a plain one-word field such as "choices" or "input"); a name built at run time or in a
// constant of another package; a path in a plain []string that no gjson call takes in the same
// expression; a name inside a longer literal such as a JSON snippet (this holds for a JSON body
// that a gjson call takes as its first argument, too); a struct decoded in another package, or
// decoded by a function whose name does not say unmarshal or decode; the JavaScript of dash/ui.
func init() {
	archcheck.Register(archcheck.Check{
		ID:   "h3",
		Doc:  `host code reads a provider wire field (stop_reason, usage, cache_control, tool_use, ...) that a library package already parses`,
		Mode: archcheck.Block,
		// No scope: the check also runs on the source packages, for the freshness of the index.
		Run: runH3,
	})
}

//go:embed h3_fields.txt
var h3IndexRaw string

// h3SourceDirs are the library packages that parse a provider body. Their literals are the index.
// models/ and internal/modelinfo hold price and model-info tables, not the wire of a response.
// The consumers (kvcache, thread, tooldefer, expand) call these packages and add no field of their own.
var h3SourceDirs = []string{"schema", "accwire", "respfacts", "reqfacts", "providerusage"}

// h3Plain lists one-word names that count although they have no underscore. Every other one-word
// name (content, type, input, messages, ...) is too common in host code to prove a read.
var h3Plain = map[string]bool{"usage": true}

// h3Skip lists the snake_case literals of the source packages that are not provider fields, each
// with the reason. They are labels of the library's own records, log keys and reasons.
var h3Skip = map[string]string{
	"all_zero":          "a usage-gap label of respfacts, not a provider field",
	"no_body":           "a usage-gap label of respfacts",
	"unparsed_dialect":  "a usage-gap label of respfacts",
	"unreadable_body":   "a usage-gap label of respfacts",
	"valid_json":        "a usage-gap label of respfacts",
	"usage_at":          "a log attribute of respfacts",
	"usage_keys":        "a log attribute of respfacts",
	"usage_unaccounted": "a log record name of respfacts (cg.usage_unaccounted), not a provider field",
	"run_in_background": "a parameter of a client's Bash tool that respfacts reads, not a provider field",
	"top_level_keys":    "a log attribute of respfacts",
	"expand_restore":    "the name of an operator of the accountant, not a provider field",
}

var (
	h3Snake = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)+$`)
	h3Camel = regexp.MustCompile(`^[a-z]+([A-Z][a-z0-9]+)+$`)
	// h3Pathy matches a name or a dotted path. A sentence, an SQL text or a message never matches.
	h3Pathy = regexp.MustCompile(`^[A-Za-z0-9_.#@*]+$`)
)

// h3Field is one entry of the index: a name and the first library file that holds it.
type h3Field struct {
	Name string
	File string
}

// h3NameOf returns the field name that a literal holds, or "". A literal that is a JSON key
// (`"tool_calls"`, with its quotes, or `"tool_calls":`) holds the name too. A dotted path holds
// no single name: use h3Segments.
func h3NameOf(s string) string {
	t := strings.TrimSpace(s)
	t = strings.TrimSuffix(t, ":")
	if len(t) >= 2 && t[0] == '"' && t[len(t)-1] == '"' {
		t = t[1 : len(t)-1]
	}
	if t == "" || strings.ContainsAny(t, ". #*@") || !h3Pathy.MatchString(t) {
		return ""
	}
	return t
}

// h3Segments splits a path literal into its segments. It is nil when the literal is no path.
func h3Segments(s string) []string {
	if s == "" || !h3Pathy.MatchString(s) {
		return nil
	}
	return strings.Split(s, ".")
}

// h3Qualifies says whether a name can be a field name of the index.
func h3Qualifies(seg string) bool {
	if _, skip := h3Skip[seg]; skip {
		return false
	}
	return h3Shaped(seg)
}

// h3Shaped says whether a name has the shape of a field name, before the skip list applies.
func h3Shaped(seg string) bool {
	return h3Plain[seg] || h3Snake.MatchString(seg) || h3Camel.MatchString(seg)
}

func h3Strings(f *ast.File) []*ast.BasicLit {
	imports := map[*ast.BasicLit]bool{}
	for _, i := range f.Imports {
		imports[i.Path] = true
	}
	var out []*ast.BasicLit
	ast.Inspect(f, func(n ast.Node) bool {
		if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING && !imports[l] {
			out = append(out, l)
		}
		return true
	})
	return out
}

// h3FileNames returns the index names of one source file, with the literal that holds each. A
// dotted path counts for each of its qualifying segments.
func h3FileNames(f *ast.File) map[string]*ast.BasicLit {
	out := map[string]*ast.BasicLit{}
	for _, l := range h3Strings(f) {
		s, err := strconv.Unquote(l.Value)
		if err != nil {
			continue
		}
		s = strings.Trim(s, "\" :")
		for _, seg := range h3Segments(s) {
			if h3Qualifies(seg) {
				if _, ok := out[seg]; !ok {
					out[seg] = l
				}
			}
		}
	}
	return out
}

// h3BuildIndex reads the source packages below root and returns the index text. A name found in
// two files keeps the first file in sorted order.
func h3BuildIndex(root string) (string, error) {
	first := map[string]string{}
	for _, dir := range h3SourceDirs {
		ents, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			return "", err
		}
		for _, e := range ents {
			n := e.Name()
			if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, dir, n), nil, parser.ParseComments)
			if err != nil {
				return "", err
			}
			if ast.IsGenerated(f) {
				continue
			}
			rel := dir + "/" + n
			for name := range h3FileNames(f) {
				if cur, ok := first[name]; !ok || rel < cur {
					first[name] = rel
				}
			}
		}
	}
	names := make([]string, 0, len(first))
	for n := range first {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# Generated by \"make archcheck-update\". Do not edit by hand.\n")
	b.WriteString("# The provider wire fields of check h3: the snake_case and camelCase strings of the library\n")
	b.WriteString("# packages that parse provider bodies. One per line: name and first file, split by a tab.\n")
	for _, n := range names {
		b.WriteString(n + "\t" + first[n] + "\n")
	}
	return b.String(), nil
}

// WriteH3Index rewrites the h3 index from the tree below root.
func WriteH3Index(root string) error {
	text, err := h3BuildIndex(root)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "internal", "archcheck", "checks", "h3_fields.txt"), []byte(text), 0o644)
}

func parseH3Index(raw string) (map[string]h3Field, error) {
	out := map[string]h3Field{}
	for n, line := range strings.Split(raw, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, file, ok := strings.Cut(line, "\t")
		if !ok || name == "" || file == "" {
			return nil, fmt.Errorf("h3_fields.txt line %d: want a name and a file split by a tab", n+1)
		}
		out[name] = h3Field{Name: name, File: file}
	}
	return out, nil
}

var (
	h3Once      sync.Once
	h3Loaded    map[string]h3Field
	h3TestIndex map[string]h3Field // a test sets it to use its own fields
)

func h3Current() map[string]h3Field {
	if h3TestIndex != nil {
		return h3TestIndex
	}
	h3Once.Do(func() {
		var err error
		h3Loaded, err = parseH3Index(h3IndexRaw)
		if err != nil {
			panic("archcheck h3: " + err.Error())
		}
	})
	return h3Loaded
}

func h3InDirs(dir string, dirs []string) bool {
	for _, d := range dirs {
		if dir == d || strings.HasPrefix(dir, d+"/") {
			return true
		}
	}
	return false
}

func runH3(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	dir := archcheck.RelDir(pass.Pkg.Path())
	ix := h3Current()
	switch {
	case h3InDirs(dir, archcheck.HostDirs):
		return h3Host(pass, file, ix)
	case h3InDirs(dir, h3SourceDirs):
		// A source package is where the names live. Here the check proves that the index is complete.
		var out []archcheck.Finding
		for name, lit := range h3FileNames(file) {
			if _, ok := ix[name]; !ok {
				out = append(out, archcheck.Finding{
					Pos: lit.Pos(),
					Msg: fmt.Sprintf("the h3 index lacks the wire field %q: run \"make archcheck-update\"", name),
				})
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Pos < out[j].Pos })
		return out
	}
	return nil
}

// h3Msg is the message of a hit. verb is "reads" or, for a write (an sjson call, a map[string]any
// body that the host builds), "uses".
func h3Msg(f h3Field, verb string) string {
	return fmt.Sprintf("host code %s provider field %s; parse it in a library package (%s) and pass the result", verb, f.Name, f.File)
}

// h3Host is the check on one file of a host package.
func h3Host(pass *analysis.Pass, file *ast.File, ix map[string]h3Field) []archcheck.Finding {
	var out []archcheck.Finding
	info := pass.TypesInfo
	decoded := h3Decoded(pass)

	// Literals that a gjson or sjson call takes as a path, and literals that are not a read.
	pathArg := map[*ast.BasicLit]bool{}
	skip := map[*ast.BasicLit]bool{}
	write := map[*ast.BasicLit]bool{} // a literal that the host writes into a body
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg := h3CalleePkg(info, sel)
			for _, a := range x.Args {
				l, ok := a.(*ast.BasicLit)
				if !ok || l.Kind != token.STRING {
					continue
				}
				switch pkg {
				case "github.com/tidwall/gjson":
					pathArg[l] = true
				case "github.com/tidwall/sjson":
					pathArg[l] = true
					write[l] = true
				case "net/url", "net/http":
					skip[l] = true
				}
			}
		case *ast.CompositeLit:
			if m, ok := h3Under(info.TypeOf(x)).(*types.Map); ok {
				for _, e := range x.Elts {
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						for _, side := range []ast.Expr{kv.Key, kv.Value} {
							if l, ok := side.(*ast.BasicLit); ok {
								if h3IsInterface(m.Elem()) {
									write[l] = true // a body that the host builds
								} else {
									skip[l] = true // a lookup table
								}
							}
						}
					}
				}
			}
		}
		return true
	})

	for _, l := range h3Strings(file) {
		if skip[l] {
			continue
		}
		s, err := strconv.Unquote(l.Value)
		if err != nil {
			continue
		}
		verb := "reads"
		if write[l] {
			verb = "uses"
		}
		if pathArg[l] {
			for _, seg := range h3Segments(s) {
				if f, ok := ix[seg]; ok {
					out = append(out, archcheck.Finding{Pos: l.Pos(), Msg: h3Msg(f, verb)})
					break
				}
			}
			continue
		}
		if name := h3NameOf(s); name != "" {
			if f, ok := ix[name]; ok {
				out = append(out, archcheck.Finding{Pos: l.Pos(), Msg: h3Msg(f, verb)})
			}
		}
	}

	// Struct tags of a struct that the package decodes.
	ast.Inspect(file, func(n ast.Node) bool {
		st, ok := n.(*ast.StructType)
		if !ok {
			return true
		}
		t, _ := info.TypeOf(st).(*types.Struct)
		if t == nil || !decoded[t] {
			return true
		}
		for _, fld := range st.Fields.List {
			if fld.Tag == nil {
				continue
			}
			raw, err := strconv.Unquote(fld.Tag.Value)
			if err != nil {
				continue
			}
			name, _, _ := strings.Cut(reflect.StructTag(raw).Get("json"), ",")
			if f, ok := ix[name]; ok && name != "" {
				out = append(out, archcheck.Finding{Pos: fld.Tag.Pos(), Msg: h3Msg(f, "reads")})
			}
		}
		return true
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].Pos < out[j].Pos })
	return out
}

// h3CalleePkg returns the package path of the function or method that a selector names.
func h3CalleePkg(info *types.Info, sel *ast.SelectorExpr) string {
	if obj := info.Uses[sel.Sel]; obj != nil && obj.Pkg() != nil {
		return obj.Pkg().Path()
	}
	if s := info.Selections[sel]; s != nil && s.Obj() != nil && s.Obj().Pkg() != nil {
		return s.Obj().Pkg().Path()
	}
	return ""
}

func h3Under(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	return t.Underlying()
}

func h3IsInterface(t types.Type) bool {
	_, ok := h3Under(t).(*types.Interface)
	return ok
}

var (
	h3DecodedMu    sync.Mutex
	h3DecodedCache = map[*types.Package]map[*types.Struct]bool{}
)

// h3Decoded returns the struct types that the package decodes and never encodes. A decoded type is
// a value that a call passes to a function whose name says unmarshal or decode (json, yaml and xml
// Unmarshal, a Decoder's Decode, a wrapper such as decodeJSON), with each struct type reachable
// from it through a field. An encoded type is a value that any call passes to a
// function whose name says JSON, Marshal or Encode (json.Marshal, writeJSON, ...), with the same
// reach. A struct that the host both decodes and encodes is its own record (an archive, an API
// payload), and its tags are the dashboard's names, not a provider's.
func h3Decoded(pass *analysis.Pass) map[*types.Struct]bool {
	h3DecodedMu.Lock()
	defer h3DecodedMu.Unlock()
	if m, ok := h3DecodedCache[pass.Pkg]; ok {
		return m
	}
	reach := func(into map[*types.Struct]bool, t types.Type) {
		var walk func(t types.Type)
		seen := map[types.Type]bool{}
		walk = func(t types.Type) {
			if t == nil || seen[t] {
				return
			}
			seen[t] = true
			switch u := t.(type) {
			case *types.Pointer:
				walk(u.Elem())
			case *types.Slice:
				walk(u.Elem())
			case *types.Array:
				walk(u.Elem())
			case *types.Map:
				walk(u.Elem())
			case *types.Named:
				walk(u.Underlying())
			case *types.Struct:
				into[u] = true
				for i := 0; i < u.NumFields(); i++ {
					walk(u.Field(i).Type())
				}
			}
		}
		walk(t)
	}
	decoded, encoded := map[*types.Struct]bool{}, map[*types.Struct]bool{}
	for _, f := range pass.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var name string
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			case *ast.Ident:
				name = fn.Name
			default:
				return true
			}
			// A call whose name says unmarshal or decode decodes each pointer-like argument:
			// json.Unmarshal, yaml.Unmarshal, xml.Unmarshal, (*json.Decoder).Decode and a wrapper such
			// as decodeJSON(b, &v). The test comes first: "Unmarshal" holds "marshal", and
			// "decodeJSON" holds "json". Any other name with json, marshal or encode in it encodes.
			l := strings.ToLower(name)
			switch {
			case strings.Contains(l, "unmarshal") || strings.Contains(l, "decode"):
				for _, a := range call.Args {
					reach(decoded, pass.TypesInfo.TypeOf(a))
				}
			case strings.Contains(l, "json") || strings.Contains(l, "marshal") || strings.Contains(l, "encode"):
				for _, a := range call.Args {
					reach(encoded, pass.TypesInfo.TypeOf(a))
				}
			}
			return true
		})
	}
	out := map[*types.Struct]bool{}
	for t := range decoded {
		if !encoded[t] {
			out[t] = true
		}
	}
	h3DecodedCache[pass.Pkg] = out
	return out
}

// h3RawCount is the count of the literal rule on one file without type information. The guard
// test uses it: it is an upper bound of what the analyzer finds in the file.
func h3RawCount(f *ast.File, ix map[string]h3Field) int {
	n := 0
	for _, l := range h3Strings(f) {
		s, err := strconv.Unquote(l.Value)
		if err != nil {
			continue
		}
		if _, ok := ix[h3NameOf(s)]; ok {
			n++
			continue
		}
		for _, seg := range h3Segments(s) {
			if _, ok := ix[seg]; ok {
				n++
				break
			}
		}
	}
	// A struct tag is a literal too. The raw count takes each tag without the decode test.
	ast.Inspect(f, func(x ast.Node) bool {
		if fld, ok := x.(*ast.Field); ok && fld.Tag != nil {
			if raw, err := strconv.Unquote(fld.Tag.Value); err == nil {
				name, _, _ := strings.Cut(reflect.StructTag(raw).Get("json"), ",")
				if _, ok := ix[name]; ok && name != "" {
					n++
				}
			}
		}
		return true
	})
	return n
}
