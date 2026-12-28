package checks

import (
	_ "embed"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
	"github.com/rossoctl/context-guru/internal/datadep"
)

// M1 compares what a component keeps with what its data-dependence row says. CLAUDE.md, "Metadata
// first": a component works from metadata only. Keeping customer content is a deliberate
// exception, and docs/data-dependence/components/<name>.md records it (its "Kind": none, metadata
// or content). The "Kind" cell is what the component KEEPS at the "Everything" level. Text that
// one request holds while it runs is not kept (docs/data-dependence.md, "Terms").
//
// M1 is a rule of thumb. It runs in block mode since the traffic test on #1712 found no new finding. It never edits a row: a change of a
// row needs the person in the row's "Decided by" cell. It finds, in the non-test files of a package
// below components/ that registers components:
//
//  1. Forward. A component whose row says "none" or "metadata" keeps customer content: a content
//     value reaches a store write (store.Put, store.PutStash, store.MarkSticky), a sync.Map or
//     atomic.Value write, a package-level variable, or a parameter that a same-package function
//     itself keeps. The finding is at the keeping call.
//  2. Reverse. A component whose row says "content" has no such flow in its files. The finding is
//     at the components.Register call.
//
// What counts as customer content (a "read"). Two lists, both from the files named here:
//   - fields of the bifrost chat schema, github.com/maximhq/bifrost/core/schemas
//     (chatcompletions.go): ChatMessageContent.ContentStr, ChatContentBlock.Text and Refusal,
//     ChatAssistantMessage.Refusal and Reasoning, ChatReasoningDetails.Summary and Text,
//     ChatAssistantMessageToolCallFunction.Arguments, ChatToolFunction.Description and
//     ChatInputFile.FileData;
//   - the helpers of the schema package of this repo that return such text: MessageText and
//     BlockText (schema/schema.go), ToolResultText and ContentText (schema/rawtext.go), the field
//     ToolCall.Args and the method ToolCall.Command (schema/toolcall.go).
//
// Two more sources, so that a component that works on a whole message or on the raw body is seen:
// a value of the type ChatMessage, ChatContentBlock, ChatMessageContent or ChatTool (or a slice or
// pointer of one) is content as a whole; and a gjson Get or GetBytes of a body key that holds the
// conversation (messages, system, tools, input, instructions, prompt, contents). A message is
// content for a JSON encoder, a string helper or a same-package function that returns content. A
// field of a message that is no content field (Role, Name, ToolCallID) is not content, and a call
// that only counts or classifies messages gives no content.
//
// A content value stays content as it passes through a string operation, a conversion, a slice or
// an index, a call, a variable, a range or a composite literal. This holds inside one function,
// and across the parameters of same-package functions. A content value stops being content when
// it becomes metadata: a value of bool or number type (a len, a count, a comparison, a token count
// from schema.TextTokens), or the result of a hash (crypto/*, hash/*, or a function whose name says
// hash, digest, checksum, fingerprint or contentkey; a function of this package with such a name
// turns a text into metadata, and a whole message is judged by the body of the function). A short
// hash of content is metadata (docs/data-dependence.md, "Terms"). So len(x.Text) and
// sha1.Sum([]byte(text)) are not a read.
//
// How far the flow goes. Each function runs to a fixed point (a safety cap of m1MaxRounds rounds),
// and the keep of a parameter is a fixed point over the calls. A recursive call counts as "keeps
// nothing" and "returns no content", so the part of a result that only a cycle (mutual recursion)
// can supply is missed. A result that leaned on such a cut call is not cached, except for the
// outermost call, which does cache its result.
//
// Which file belongs to which component. The file that calls components.Register("name", ...)
// gives a stem: the file name without ".go". A file belongs to the component whose stem equals its
// name, or is the longest "<stem>_" prefix of it (extract_sweep_apply.go belongs to the stem
// extract_sweep, not to extract). A file of no stem (common.go, state.go) belongs to no component.
//
// The row kinds come from the index m1_rows.txt (the name and the kind of each row), embedded in
// the vettool. "make archcheck-update" rewrites it. A stale index shows itself in the vet run, as a
// failure and not a report: on a package that registers a component, the check fails when a
// registered component has no line in the index, or, when it finds the row files on disk, when the
// index differs from them. Go's vet cache keys on Go files only, so a row edit alone does not
// re-run an unchanged package: TestM1IndexIsFresh (go test ./internal/archcheck/...) is the
// guard that always runs.
//
// What it cannot see (false negatives): content that a component reaches only through the raw
// JSON bytes of a body (gjson, a []byte of the request), such as toolschema and toolfilter; a
// parameter that is not a string, []byte or []string; a flow through a struct field, a channel, a
// closure called by name later, or a method value; a keep through an interface that is not
// store.Store; a value kept in a field of the component struct or of a per-request struct (only
// package-level variables count); logic in a shared file that belongs to no component (state.go,
// common.go) that reads content itself and keeps it without a call from a component file; a file
// whose name has no stem prefix (cache_aware_async.go for cache_aware_summarizer); text kept
// through a wrapper in another package.
//
// A false hit it can make: out[i] = content, *p = content and a.b.c = content make the whole
// variable (out, p, a) hold content, so a later keep of another part of it is reported. A write
// p.f = content to a field of a plain variable p is tracked by the field: a keep of p.g is not a hit.
func init() {
	archcheck.Register(archcheck.Check{
		ID:    "m1",
		Doc:   `a component keeps customer content, but its data-dependence row says none or metadata (or the row says content and the code keeps none)`,
		Mode:  archcheck.Block,
		Scope: []string{"components"},
		Run:   runM1,
	})
}

//go:embed m1_rows.txt
var m1IndexRaw string

const (
	m1Module     = "github.com/rossoctl/context-guru"
	m1SchemasPkg = "github.com/maximhq/bifrost/core/schemas"
	m1SchemaPkg  = m1Module + "/schema"
	m1GjsonPkg   = "github.com/tidwall/gjson"
	m1StorePkg   = m1Module + "/store"
	m1CompPkg    = m1Module + "/components"
	// m1MaxRounds is the safety cap of the assignment fixed point in one function. A function
	// reaches the fixed point long before it; the cap only ends a pathological body.
	m1MaxRounds = 64
	// m1MsgLabel is the label of a value that is a whole message, not a field read.
	m1MsgLabel = "a chat message"
	// m1ParamLabel starts the label of a seed that stands for a parameter, in a summary.
	m1ParamLabel = "\x00param "
)

// m1Field is one content field of a struct.
type m1Field struct{ Pkg, Owner, Field, From string }

// m1Fields are the content fields. From is the file that declares the struct, relative to its package.
var m1Fields = []m1Field{
	{m1SchemasPkg, "ChatMessageContent", "ContentStr", "chatcompletions.go"},
	{m1SchemasPkg, "ChatContentBlock", "Text", "chatcompletions.go"},
	{m1SchemasPkg, "ChatContentBlock", "Refusal", "chatcompletions.go"},
	{m1SchemasPkg, "ChatAssistantMessage", "Refusal", "chatcompletions.go"},
	{m1SchemasPkg, "ChatAssistantMessage", "Reasoning", "chatcompletions.go"},
	{m1SchemasPkg, "ChatReasoningDetails", "Summary", "chatcompletions.go"},
	{m1SchemasPkg, "ChatReasoningDetails", "Text", "chatcompletions.go"},
	{m1SchemasPkg, "ChatAssistantMessageToolCallFunction", "Arguments", "chatcompletions.go"},
	{m1SchemasPkg, "ChatToolFunction", "Description", "chatcompletions.go"},
	{m1SchemasPkg, "ChatInputFile", "FileData", "chatcompletions.go"},
	{m1SchemaPkg, "ToolCall", "Args", "toolcall.go"},
}

// m1Func is one function or method of the schema package that returns content.
type m1Func struct{ Pkg, Name, From string }

var m1Funcs = []m1Func{
	{m1SchemaPkg, "MessageText", "schema.go"},
	{m1SchemaPkg, "BlockText", "schema.go"},
	{m1SchemaPkg, "ToolResultText", "rawtext.go"},
	{m1SchemaPkg, "ContentText", "rawtext.go"},
	{m1SchemaPkg, "Command", "toolcall.go"}, // the method ToolCall.Command
}

// m1BodyKeys are the top-level keys of a provider body that hold customer content: the
// conversation, the prompts and the tool declarations, in the Anthropic, OpenAI and Gemini shapes.
var m1BodyKeys = map[string]bool{
	"messages": true, "system": true, "tools": true, "input": true, "instructions": true,
	"prompt": true, "contents": true, "system_instruction": true,
}

// m1Hashy matches the name of a function whose result is a hash, a digest or a key made from one.
var m1Hashy = regexp.MustCompile(`(?i)hash|digest|checksum|fingerprint|contentkey`)

// m1Row is the index entry of one component: its row kind, "none", "metadata" or "content".
type m1Row struct{ Kind string }

// m1BuildIndex reads the row files below root and returns the index text.
func m1BuildIndex(root string) (string, error) {
	rows, err := datadep.Load(root, datadep.Components)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("no component rows below %s", root)
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		kind := strings.Trim(r.Fields["kind"], "*` ")
		if kind != "none" && kind != "metadata" && kind != "content" {
			return "", fmt.Errorf("%s: Kind %q, want one of none, metadata, content", r.File, r.Fields["kind"])
		}
		lines = append(lines, r.Fields["name"]+"\t"+kind)
	}
	sort.Strings(lines)
	var b strings.Builder
	b.WriteString("# Generated by \"make archcheck-update\". Do not edit by hand.\n")
	b.WriteString("# The kind of each row of docs/data-dependence/components, for check m1.\n")
	b.WriteString("# One per line: component name and kind (none, metadata or content), split by a tab.\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	return b.String(), nil
}

// WriteM1Index rewrites the m1 index from the row files below root.
func WriteM1Index(root string) error {
	text, err := m1BuildIndex(root)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "internal", "archcheck", "checks", "m1_rows.txt"), []byte(text), 0o644)
}

func parseM1Index(raw string) (map[string]m1Row, error) {
	out := map[string]m1Row{}
	for n, line := range strings.Split(raw, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, kind, ok := strings.Cut(line, "\t")
		if !ok || name == "" || (kind != "none" && kind != "metadata" && kind != "content") {
			return nil, fmt.Errorf("m1_rows.txt line %d: want a name and a kind (none, metadata or content) split by a tab", n+1)
		}
		out[name] = m1Row{Kind: kind}
	}
	return out, nil
}

var (
	m1Once      sync.Once
	m1Loaded    map[string]m1Row
	m1TestIndex map[string]m1Row // a test sets it to use its own rows
)

func m1Current() map[string]m1Row {
	if m1TestIndex != nil {
		return m1TestIndex
	}
	m1Once.Do(func() {
		var err error
		m1Loaded, err = parseM1Index(m1IndexRaw)
		if err != nil {
			panic("archcheck m1: " + err.Error())
		}
	})
	return m1Loaded
}

// m1Comp is one registered component of the package under analysis.
type m1Comp struct {
	Name    string
	Stem    string // the file name of the Register call, without ".go"
	RegFile string // the base name of that file
	RegPos  token.Pos
}

// m1FieldKey names a field of a variable, for a write such as p.f = content.
type m1FieldKey struct {
	obj   types.Object
	field string
}

// m1Hit is one place where content is kept.
type m1Hit struct {
	Pos   token.Pos
	Label string // what the content is, for example "ChatContentBlock.Text"
	Sink  string // where it goes, for example "store.Put"
}

// m1State is the analysis of one package. It is built once, on the first file.
type m1State struct {
	pass  *analysis.Pass
	info  *types.Info
	comps []m1Comp
	funcs map[types.Object]*ast.FuncDecl
	// fileOf maps a base file name to the component that owns it, or nil.
	owner map[string]*m1Comp
	// hits holds the hits of each component, by name, over all its files.
	hits map[string][]m1Hit
	// byFile holds the hits of one file, by base name.
	byFile map[string][]m1Hit

	kept      map[types.Object][]bool // the parameters that a function keeps
	inProg    map[types.Object]bool
	rets      map[types.Object]bool     // whether a function returns content
	fieldVars map[m1FieldKey]*types.Var // a stand-in variable for each written field p.f
	cuts      int                       // how often a recursive call was cut
	retProg   map[types.Object]bool
	stale     bool // the freshness of the index was judged
	analyzed  bool
}

var (
	m1StatesMu sync.Mutex
	m1States   = map[*types.Package]*m1State{}
)

func m1StateOf(pass *analysis.Pass) *m1State {
	m1StatesMu.Lock()
	defer m1StatesMu.Unlock()
	if st, ok := m1States[pass.Pkg]; ok {
		return st
	}
	st := &m1State{
		pass: pass, info: pass.TypesInfo,
		funcs: map[types.Object]*ast.FuncDecl{}, owner: map[string]*m1Comp{},
		hits: map[string][]m1Hit{}, byFile: map[string][]m1Hit{},
		kept: map[types.Object][]bool{}, inProg: map[types.Object]bool{},
		rets: map[types.Object]bool{}, retProg: map[types.Object]bool{},
		fieldVars: map[m1FieldKey]*types.Var{},
	}
	st.index()
	m1States[pass.Pkg] = st
	return st
}

func m1Base(pass *analysis.Pass, f *ast.File) string {
	return filepath.Base(pass.Fset.Position(f.Pos()).Filename)
}

func (st *m1State) nonTest() []*ast.File {
	var out []*ast.File
	for _, f := range st.pass.Files {
		n := m1Base(st.pass, f)
		if strings.HasSuffix(n, "_test.go") || ast.IsGenerated(f) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// index finds the registered components, the function declarations and the owner of each file.
func (st *m1State) index() {
	for _, f := range st.nonTest() {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				if obj := st.info.Defs[fd.Name]; obj != nil {
					st.funcs[obj] = fd
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			fn, ok := m1Callee(st.info, call).(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Pkg().Path() != m1CompPkg || fn.Name() != "Register" {
				return true
			}
			tv, ok := st.info.Types[call.Args[0]]
			if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
				return true
			}
			base := m1Base(st.pass, f)
			st.comps = append(st.comps, m1Comp{
				Name: constant.StringVal(tv.Value), Stem: strings.TrimSuffix(base, ".go"), RegFile: base, RegPos: call.Pos(),
			})
			return true
		})
	}
	sort.Slice(st.comps, func(i, j int) bool { return st.comps[i].RegPos < st.comps[j].RegPos })
	for _, f := range st.nonTest() {
		base := m1Base(st.pass, f)
		stem := strings.TrimSuffix(base, ".go")
		var best *m1Comp
		for i := range st.comps {
			c := &st.comps[i]
			if stem == c.Stem || strings.HasPrefix(stem, c.Stem+"_") {
				if best == nil || len(c.Stem) > len(best.Stem) {
					best = c
				}
			}
		}
		st.owner[base] = best
	}
}

// analyze finds the hits of every file that a component owns. It runs once.
func (st *m1State) analyze() {
	if st.analyzed || len(st.comps) == 0 {
		return
	}
	st.analyzed = true
	for _, f := range st.nonTest() {
		base := m1Base(st.pass, f)
		c := st.owner[base]
		if c == nil {
			continue
		}
		var hits []m1Hit
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				hits = append(hits, st.scan(fd.Body, nil)...)
			}
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].Pos < hits[j].Pos })
		st.byFile[base] = append(st.byFile[base], hits...)
		st.hits[c.Name] = append(st.hits[c.Name], hits...)
	}
}

// m1Callee returns the object that a call names: a function, a method or a builtin. It is nil for
// a call of a function value.
func m1Callee(info *types.Info, call *ast.CallExpr) types.Object {
	fun := ast.Unparen(call.Fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = f.X
	case *ast.IndexListExpr:
		fun = f.X
	}
	switch f := fun.(type) {
	case *ast.Ident:
		return info.Uses[f]
	case *ast.SelectorExpr:
		if s := info.Selections[f]; s != nil {
			return s.Obj()
		}
		return info.Uses[f.Sel]
	}
	return nil
}

func m1Deref(t types.Type) types.Type {
	for {
		p, ok := t.(*types.Pointer)
		if !ok {
			return t
		}
		t = p.Elem()
	}
}

// m1OwnerName is the name of the struct type that declares the selected field. It walks the
// embedded fields of a promoted one.
func m1OwnerName(s *types.Selection) string {
	t := s.Recv()
	idx := s.Index()
	for i := 0; i < len(idx)-1; i++ {
		st, ok := m1Deref(t).Underlying().(*types.Struct)
		if !ok {
			return ""
		}
		t = st.Field(idx[i]).Type()
	}
	if n, ok := m1Deref(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}

// m1Read returns the label of a content read that the expression itself is, or "".
func m1Read(info *types.Info, e ast.Expr) string {
	switch x := e.(type) {
	case *ast.SelectorExpr:
		s := info.Selections[x]
		if s == nil || s.Kind() != types.FieldVal {
			return ""
		}
		v, ok := s.Obj().(*types.Var)
		if !ok || v.Pkg() == nil {
			return ""
		}
		owner := m1OwnerName(s)
		for _, f := range m1Fields {
			if f.Pkg == v.Pkg().Path() && f.Owner == owner && f.Field == v.Name() {
				return f.Owner + "." + f.Field
			}
		}
	case *ast.CallExpr:
		fn, ok := m1Callee(info, x).(*types.Func)
		if !ok || fn.Pkg() == nil {
			return ""
		}
		for _, f := range m1Funcs {
			if f.Pkg == fn.Pkg().Path() && f.Name == fn.Name() {
				return "schema." + fn.Name()
			}
		}
		if fn.Pkg().Path() == m1GjsonPkg && (fn.Name() == "Get" || fn.Name() == "GetBytes") && len(x.Args) > 0 {
			// A raw body: the read of a key that holds the conversation, the tool declarations or the prompts.
			if tv, ok := info.Types[x.Args[len(x.Args)-1]]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
				path := constant.StringVal(tv.Value)
				if m1BodyKeys[strings.SplitN(path, ".", 2)[0]] {
					return "the body key " + path
				}
			}
		}
	}
	return ""
}

// m1IsMetadata says that a type cannot carry content: a bool or a number.
func m1IsMetadata(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&(types.IsBoolean|types.IsNumeric) != 0
}

// m1IsMessageType says that a type is a message of the chat schema, or a slice or pointer of one.
// A value of such a type holds customer content as a whole, so it is a source without a field read.
func m1IsMessageType(t types.Type) bool {
	for t != nil {
		switch u := t.(type) {
		case *types.Pointer:
			t = u.Elem()
		case *types.Slice:
			t = u.Elem()
		case *types.Array:
			t = u.Elem()
		case *types.Named:
			o := u.Obj()
			if o.Pkg() == nil || o.Pkg().Path() != m1SchemasPkg {
				return false
			}
			switch o.Name() {
			case "ChatMessage", "ChatContentBlock", "ChatMessageContent", "ChatTool":
				return true
			}
			return false
		default:
			return false
		}
	}
	return false
}

// m1IsSerializer says that a call turns a whole message into a text that holds it: a JSON encoder
// or a string or bytes helper. Any other call on a message (a counter, a classifier, a key
// maker) is not known to hand the content on, so its result is not content.
func m1IsSerializer(callee types.Object) bool {
	if callee == nil {
		return true // a conversion or a builtin such as append
	}
	p := callee.Pkg()
	if p == nil {
		return true
	}
	switch p.Path() {
	case "encoding/json", "github.com/bytedance/sonic", "fmt", "bytes", "strings", "github.com/tidwall/sjson":
		return true
	}
	return false
}

// m1IsHash says that a call turns its arguments into a hash.
func m1IsHash(callee types.Object) bool {
	if callee == nil {
		return false
	}
	if p := callee.Pkg(); p != nil {
		path := p.Path()
		if path == "hash" || strings.HasPrefix(path, "hash/") || strings.HasPrefix(path, "crypto/") {
			return true
		}
	}
	return m1Hashy.MatchString(callee.Name())
}

// taint returns the label of the content that an expression holds, or "".
func (st *m1State) taint(e ast.Expr, tv map[types.Object]string) string {
	if e == nil {
		return ""
	}
	if m1IsMetadata(st.info.TypeOf(e)) {
		return ""
	}
	if l := m1Read(st.info, e); l != "" {
		return l
	}
	if m1IsMessageType(st.info.TypeOf(e)) {
		return m1MsgLabel
	}
	switch x := e.(type) {
	case *ast.Ident:
		if o := st.info.ObjectOf(x); o != nil {
			if tv[o] != "" {
				return tv[o]
			}
			// p used as a whole holds what was written to any of its fields.
			for k, fv := range st.fieldVars {
				if k.obj == o && tv[fv] != "" {
					return tv[fv]
				}
			}
		}
	case *ast.ParenExpr:
		return st.taint(x.X, tv)
	case *ast.StarExpr:
		return st.taint(x.X, tv)
	case *ast.UnaryExpr:
		return st.taint(x.X, tv)
	case *ast.SelectorExpr:
		if m1IsMessageType(st.info.TypeOf(x.X)) {
			return "" // a field of a message that is no content field (Role, Name, ToolCallID, ...)
		}
		if id, ok := x.X.(*ast.Ident); ok {
			// p.f holds what p holds as a whole, or what was written to p.f. A write to another field does not count.
			if o := st.info.ObjectOf(id); o != nil {
				if tv[o] != "" {
					return tv[o]
				}
				if fv := st.fieldVars[m1FieldKey{o, x.Sel.Name}]; fv != nil {
					return tv[fv]
				}
				return ""
			}
		}
		return st.taint(x.X, tv)
	case *ast.IndexExpr:
		return st.taint(x.X, tv)
	case *ast.SliceExpr:
		return st.taint(x.X, tv)
	case *ast.TypeAssertExpr:
		return st.taint(x.X, tv)
	case *ast.KeyValueExpr:
		return st.taint(x.Value, tv)
	case *ast.BinaryExpr:
		if l := st.taint(x.X, tv); l != "" {
			return l
		}
		return st.taint(x.Y, tv)
	case *ast.CompositeLit:
		for _, el := range x.Elts {
			if l := st.taint(el, tv); l != "" {
				return l
			}
		}
	case *ast.CallExpr:
		if cal := m1Callee(st.info, x); m1IsHash(cal) {
			if _, own := st.funcs[cal]; !own { // a function of this package is judged by its body
				return ""
			}
		}
		callee := m1Callee(st.info, x)
		serial := m1IsSerializer(callee)
		if fd, ok := st.funcs[callee]; ok && callee != nil {
			serial = st.returnsContent(callee, fd)
		}
		_, own := st.funcs[callee]
		hashyOwn := own && m1IsHash(callee)
		for _, a := range x.Args {
			l := st.taint(a, tv)
			if l == "" || (l == m1MsgLabel && !serial) {
				continue
			}
			if hashyOwn && l != m1MsgLabel {
				continue // a hash helper of this package turns a text into metadata; a message is judged by the body
			}
			return l
		}
		// A method of a content value (strings.Builder aside): x.f(...) holds what x holds.
		if sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); ok && st.info.Selections[sel] != nil {
			return st.taint(sel.X, tv)
		}
	}
	return ""
}

// m1KeepAPI names a call that keeps its arguments beyond the request, or "".
func m1KeepAPI(callee types.Object) string {
	fn, ok := callee.(*types.Func)
	if !ok || fn.Pkg() == nil {
		return ""
	}
	path, name := fn.Pkg().Path(), fn.Name()
	switch path {
	case m1StorePkg:
		if strings.HasPrefix(name, "Put") || name == "MarkSticky" {
			return "store." + name
		}
	case "sync":
		switch name {
		case "Store", "LoadOrStore", "Swap", "CompareAndSwap":
			return "sync.Map." + name
		}
	case "sync/atomic":
		if name == "Store" || name == "Swap" || name == "CompareAndSwap" {
			return "atomic." + name
		}
	}
	return ""
}

// m1RootVar returns the package-level variable that an assignment target is rooted in, or nil.
func (st *m1State) rootVar(e ast.Expr) *types.Var {
	for {
		switch x := ast.Unparen(e).(type) {
		case *ast.IndexExpr:
			e = x.X
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				if _, isPkg := st.info.ObjectOf(id).(*types.PkgName); isPkg {
					e = x.Sel // a qualified name: the variable of another package
					continue
				}
			}
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.Ident:
			v, ok := st.info.ObjectOf(x).(*types.Var)
			if !ok || v.IsField() || v.Pkg() == nil || v.Parent() != v.Pkg().Scope() {
				return nil
			}
			return v
		default:
			return nil
		}
	}
}

// fieldVar returns the stand-in variable of a written field p.f.
func (st *m1State) fieldVar(o types.Object, field string) *types.Var {
	k := m1FieldKey{o, field}
	if v, ok := st.fieldVars[k]; ok {
		return v
	}
	v := types.NewVar(token.NoPos, nil, o.Name()+"."+field, types.Typ[types.String])
	st.fieldVars[k] = v
	return v
}

// scan finds, in a body, the places where content (from a read, or from a seed) is kept.
func (st *m1State) scan(body *ast.BlockStmt, seeds map[types.Object]string) []m1Hit {
	hits, _ := st.scanTV(body, seeds)
	return hits
}

// scanTV is scan that also returns the variables that hold content.
func (st *m1State) scanTV(body *ast.BlockStmt, seeds map[types.Object]string) ([]m1Hit, map[types.Object]string) {
	tv := map[types.Object]string{}
	for o, l := range seeds {
		tv[o] = l
	}
	set := func(lhs ast.Expr, label string) bool {
		// p.f = x makes the field p.f hold content, not the other fields of p.
		if sel, ok := lhs.(*ast.SelectorExpr); ok && label != "" && !m1IsMessageType(st.info.TypeOf(sel.X)) {
			if id, ok := sel.X.(*ast.Ident); ok {
				if o := st.info.ObjectOf(id); o != nil {
					if _, isPkg := o.(*types.PkgName); !isPkg {
						fv := st.fieldVar(o, sel.Sel.Name)
						if tv[fv] != "" {
							return false
						}
						tv[fv] = label
						return true
					}
				}
			}
		}
		// out[i] = x and *p = x make out and p hold content.
		for {
			switch y := lhs.(type) {
			case *ast.IndexExpr:
				lhs = y.X
				continue
			case *ast.SelectorExpr:
				lhs = y.X
				continue
			case *ast.StarExpr:
				lhs = y.X
				continue
			case *ast.ParenExpr:
				lhs = y.X
				continue
			}
			break
		}
		id, ok := lhs.(*ast.Ident)
		if !ok || id.Name == "_" || label == "" {
			return false
		}
		o := st.info.ObjectOf(id)
		if o == nil || tv[o] != "" {
			return false
		}
		tv[o] = label
		return true
	}
	for round := 0; round < m1MaxRounds; round++ {
		changed := false
		ast.Inspect(body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				if len(x.Lhs) == len(x.Rhs) {
					for i := range x.Lhs {
						if set(x.Lhs[i], st.taint(x.Rhs[i], tv)) {
							changed = true
						}
					}
				} else if len(x.Rhs) == 1 {
					l := st.taint(x.Rhs[0], tv)
					for _, lh := range x.Lhs {
						if set(lh, l) {
							changed = true
						}
					}
				}
			case *ast.ValueSpec:
				if len(x.Names) == len(x.Values) {
					for i := range x.Names {
						if set(x.Names[i], st.taint(x.Values[i], tv)) {
							changed = true
						}
					}
				} else if len(x.Values) == 1 {
					l := st.taint(x.Values[0], tv)
					for _, nm := range x.Names {
						if set(nm, l) {
							changed = true
						}
					}
				}
			case *ast.RangeStmt:
				if x.Value != nil && set(x.Value, st.taint(x.X, tv)) {
					changed = true
				}
			}
			return true
		})
		if !changed {
			break
		}
	}

	var hits []m1Hit
	seen := map[token.Pos]bool{}
	add := func(pos token.Pos, label, sink string) {
		if !seen[pos] {
			seen[pos] = true
			hits = append(hits, m1Hit{Pos: pos, Label: label, Sink: sink})
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			callee := m1Callee(st.info, x)
			if api := m1KeepAPI(callee); api != "" {
				for _, a := range x.Args {
					if l := st.taint(a, tv); l != "" {
						add(x.Pos(), l, api)
						break
					}
				}
				return true
			}
			fn, ok := st.funcs[callee]
			if !ok {
				return true
			}
			kept := st.keptParams(callee, fn)
			for i, a := range x.Args {
				j := i
				if j >= len(kept) {
					j = len(kept) - 1 // a variadic parameter takes the rest
				}
				if j >= 0 && kept[j] {
					if l := st.taint(a, tv); l != "" {
						add(x.Pos(), l, fn.Name.Name+" (it keeps the argument)")
						break
					}
				}
			}
		case *ast.AssignStmt:
			if len(x.Lhs) != len(x.Rhs) {
				return true
			}
			for i, lh := range x.Lhs {
				if v := st.rootVar(lh); v != nil {
					if l := st.taint(x.Rhs[i], tv); l != "" {
						add(x.Pos(), l, "the package variable "+v.Name())
					}
				}
			}
		}
		return true
	})
	return hits, tv
}

// returnsContent says that a same-package function hands content back: one of its return values
// holds content, when a whole message goes in. A recursive call counts as "no".
func (st *m1State) returnsContent(obj types.Object, fd *ast.FuncDecl) bool {
	if r, ok := st.rets[obj]; ok {
		return r
	}
	if st.retProg[obj] {
		st.cuts++
		return false
	}
	cuts := st.cuts
	st.retProg[obj] = true
	defer delete(st.retProg, obj)
	_, tv := st.scanTV(fd.Body, nil)
	found := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			for _, r := range x.Results {
				if st.taint(r, tv) != "" {
					found = true
				}
			}
		}
		return !found
	})
	if st.cuts == cuts || len(st.retProg) == 1 { // a result that leaned on a cut call is not final: do not cache it, unless it is the outermost
		st.rets[obj] = found
	}
	return found
}

// keptParams says, for each parameter of a same-package function, whether the function keeps it.
// A recursive call counts as "keeps nothing", so a cycle ends.
func (st *m1State) keptParams(obj types.Object, fd *ast.FuncDecl) []bool {
	if k, ok := st.kept[obj]; ok {
		return k
	}
	sig, ok := obj.Type().(*types.Signature)
	if !ok {
		return nil
	}
	out := make([]bool, sig.Params().Len())
	if st.inProg[obj] {
		st.cuts++
		return out
	}
	cuts := st.cuts
	st.inProg[obj] = true
	defer delete(st.inProg, obj)
	for i := 0; i < sig.Params().Len(); i++ {
		p := sig.Params().At(i)
		if !m1CarriesText(p.Type()) {
			continue
		}
		for _, h := range st.scan(fd.Body, map[types.Object]string{p: m1ParamLabel + p.Name()}) {
			if strings.HasPrefix(h.Label, m1ParamLabel) {
				out[i] = true
				break
			}
		}
	}
	if st.cuts == cuts || len(st.inProg) == 1 {
		st.kept[obj] = out
	}
	return out
}

// m1CarriesText says that a parameter type can hold a text: a string, a []byte or a []string.
func m1CarriesText(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Info()&types.IsString != 0
	case *types.Slice:
		b, ok := u.Elem().Underlying().(*types.Basic)
		return ok && (b.Kind() == types.Byte || b.Info()&types.IsString != 0)
	}
	return false
}

func m1KindPhrase(kind string) string {
	if kind == "none" {
		return "it keeps nothing"
	}
	return "it keeps metadata only"
}

func runM1(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	st := m1StateOf(pass)
	if len(st.comps) == 0 {
		return nil
	}
	base := m1Base(pass, file)
	ix := m1Current()

	// The index must hold every component that this package registers, and, on disk, match the rows.
	// A stale index fails the vet run itself (pass.Report).
	if base == st.comps[0].RegFile && !st.stale {
		st.stale = true
		for _, c := range st.comps {
			if _, ok := ix[c.Name]; !ok {
				pass.Report(analysis.Diagnostic{Pos: c.RegPos, Message: fmt.Sprintf(
					"[arch:m1] the m1 index has no row for component %q: add docs/data-dependence/components/%s.md, then run \"make archcheck-update\"", c.Name, c.Name)})
			}
		}
		if m1TestIndex == nil && strings.HasPrefix(pass.Pkg.Path(), m1Module+"/") {
			if root := m1ModuleRoot(filepath.Dir(pass.Fset.Position(file.Pos()).Filename)); root != "" {
				if want, err := m1BuildIndex(root); err == nil && want != m1IndexRaw {
					pass.Report(analysis.Diagnostic{Pos: st.comps[0].RegPos, Message: "[arch:m1] internal/archcheck/checks/m1_rows.txt is stale against docs/data-dependence/components: run \"make archcheck-update\""})
				}
			}
		}
	}

	st.analyze()
	var out []archcheck.Finding
	if c := st.owner[base]; c != nil {
		if row, ok := ix[c.Name]; ok && row.Kind != "content" {
			for _, h := range st.byFile[base] {
				out = append(out, archcheck.Finding{Pos: h.Pos, Msg: fmt.Sprintf(
					"component %s reads %s (customer content) and keeps it (%s), but docs/data-dependence/components/%s.md says %s; update the row (the 'Decided by' person must confirm), or stop keeping the content",
					c.Name, h.Label, h.Sink, c.Name, m1KindPhrase(row.Kind))})
			}
		}
	}
	for _, c := range st.comps {
		if c.RegFile != base {
			continue
		}
		if row, ok := ix[c.Name]; ok && row.Kind == "content" && len(st.hits[c.Name]) == 0 {
			out = append(out, archcheck.Finding{Pos: c.RegPos, Msg: fmt.Sprintf(
				"component %s: docs/data-dependence/components/%s.md says it keeps customer content, but no content reaches a store, a cache or a package variable in its files; update the row (the 'Decided by' person must confirm), or check that the rule sees the keep",
				c.Name, c.Name)})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Pos < out[j].Pos })
	return out
}

// m1ModuleRoot walks up from dir to the folder that holds go.mod. It returns "" when none does.
func m1ModuleRoot(dir string) string {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		up := filepath.Dir(d)
		if up == d {
			return ""
		}
		d = up
	}
}
