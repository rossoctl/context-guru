package checks

import (
	"bufio"
	_ "embed"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// C1 finds a client signal outside the agent packages. CLAUDE.md, "Client-specific code": a
// header, User-Agent value, tool name, marker or prompt phrase that only one client sends lives
// in agent.Identify and the agent packages, and nowhere else.
//
// The signals are the string literals of the non-test files in agent/<client>/. A vet analyzer sees
// only its own package, so the signals come from an index file, c1_signals.txt, embedded in the
// vettool. "make archcheck-update" writes the index. Two guards keep it fresh:
//   - the analyzer, when it runs on an agent/<client> package, reports each signal of the package
//     that the index lacks, so "make archcheck" fails before a stale index can hide a leak;
//   - TestC1IndexIsFresh compares the index with the tree, in both directions.
//
// The marker "//arch:ok c1 <reason>" works outside agent/, where a hit is reported. It does not keep
// a string of an agent file out of the index. To exempt such a string, add it to c1Skip, with a
// reason.
//
// What C1 does not find: a string that two clients share names only one client in the report (the
// first by client and file). A client string written only outside agent/ is not a signal, because
// no agent file holds it.
//
// Why an index and not a read of agent/ at analysis time: vet caches the result of a package by
// its own files and imports. A read of another directory would be invisible to the cache, and the
// result would depend on stale data. The embedded index is part of the vettool binary, and the
// vet cache is keyed by that binary.
func init() {
	archcheck.Register(archcheck.Check{
		ID:   "c1",
		Doc:  `a string that one client sends (a header, tool name, marker or prompt phrase) is outside the agent packages`,
		Mode: archcheck.Block,
		Run:  runC1,
	})
}

//go:embed c1_signals.txt
var c1IndexRaw string

// c1Signal is one entry of the index.
type c1Signal struct {
	Text   string // the string value
	Client string // the directory name under agent/
	File   string // module-relative path of the first file that holds it
}

// c1Minimum is the length of the shortest signal. A shorter string is too common to prove anything.
const c1Minimum = 4

// c1MaxLen is the longest signal. A longer literal is a template or a message, not a marker.
const c1MaxLen = 200

// c1ContainsMinimum is the length from which a signal also matches inside a longer literal.
const c1ContainsMinimum = 6

// c1Skip lists the strings of the agent packages that are not client signals, with the reason for
// each. Every string here is a name that many clients, providers or tables use. The list comes
// from the first scan of main: each entry matched code outside agent/ that was not a client rule.
var c1Skip = map[string]string{
	"usage":                       "the usage object of every provider response",
	"model":                       "the model field of every provider request",
	"data":                        "a generic field name (SSE data, list payloads)",
	"other":                       "a generic bucket label",
	"none":                        "a generic empty value",
	"prefix":                      "a generic cache or label word",
	"security":                    "a generic word",
	"router":                      "a generic word",
	"openai":                      "the name of a wire format, not of a client",
	"compaction":                  "a generic word for a request kind that every client can have",
	"event-stream":                "part of the media type text/event-stream",
	"User-Agent":                  "a header that every client sends; its value is the signal, not its name",
	"prompt_tokens":               "an OpenAI-format usage field that every provider sends",
	"cache_write":                 "a generic usage word used by the accountant and the stores",
	"cache_creation_input_tokens": "an Anthropic-format usage field that every provider sends",
	"model_name":                  "a generic field name",
	"instances":                   "a generic field name",
	"region":                      "a generic field name",
	"region_domain":               "a generic field name",
	"chatcmpl-":                   "the id prefix of the OpenAI chat format, not of a client",
	"/v1/model/info":              "a route of the OpenAI-compatible model-info API; Bob's own prefix route stays a signal",
	"alnum":                       "a generic label",
	"other-id":                    "a generic label",
}

// c1Skipped says whether a string is not a signal.
func c1Skipped(s string) bool {
	if len(s) < c1Minimum || len(s) > c1MaxLen || strings.ContainsAny(s, "\n\r") {
		return true
	}
	_, skip := c1Skip[s]
	return skip
}

// c1Word is a plain run of letters. Such a signal matches a whole literal only: "Read" must not
// match inside "Reading". A signal with a space, a hyphen, a bracket or another mark is a phrase,
// a header or a tag, and it also matches inside a longer literal. An underscore or a dot marks a
// JSON field or a body path, so those match a whole literal only too.
var c1Word = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

// c1Literals returns the string literals of a file, in order. An import path is not one.
func c1Literals(f *ast.File) []*ast.BasicLit {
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

// c1FileSignals returns the signal strings of one agent file.
func c1FileSignals(f *ast.File) map[string]*ast.BasicLit {
	out := map[string]*ast.BasicLit{}
	for _, l := range c1Literals(f) {
		s, err := strconv.Unquote(l.Value)
		if err != nil || c1Skipped(s) {
			continue
		}
		if _, ok := out[s]; !ok {
			out[s] = l
		}
	}
	return out
}

// c1AgentClient returns the client directory when dir is agent/<client> or below it.
func c1AgentClient(dir string) (string, bool) {
	rest, ok := strings.CutPrefix(dir, "agent/")
	if !ok || rest == "" {
		return "", false
	}
	client, _, _ := strings.Cut(rest, "/")
	return client, true
}

// c1Index is the parsed index and the lookup tables built from it.
type c1Index struct {
	exact    map[string]c1Signal
	contains []c1Signal // longest first, so the report is the same on every run
}

func newC1Index(sigs []c1Signal) *c1Index {
	ix := &c1Index{exact: map[string]c1Signal{}}
	for _, s := range sigs {
		if _, dup := ix.exact[s.Text]; dup {
			continue
		}
		ix.exact[s.Text] = s
		if len(s.Text) >= c1ContainsMinimum && !c1Word.MatchString(s.Text) {
			ix.contains = append(ix.contains, s)
		}
	}
	sort.Slice(ix.contains, func(i, j int) bool {
		a, b := ix.contains[i].Text, ix.contains[j].Text
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		return a < b
	})
	return ix
}

// match returns the signal that a literal holds.
func (ix *c1Index) match(lit string) (c1Signal, bool) {
	if len(lit) < c1Minimum {
		return c1Signal{}, false
	}
	if s, ok := ix.exact[lit]; ok {
		return s, true
	}
	for _, s := range ix.contains {
		if len(lit) > len(s.Text) && strings.Contains(lit, s.Text) {
			return s, true
		}
	}
	return c1Signal{}, false
}

// parseC1Index reads the index file. A line is: client, file and the quoted signal, split by tabs.
func parseC1Index(raw string) ([]c1Signal, error) {
	var out []c1Signal
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("c1_signals.txt line %d: want client, file and signal split by tabs", n)
		}
		text, err := strconv.Unquote(parts[2])
		if err != nil {
			return nil, fmt.Errorf("c1_signals.txt line %d: %w", n, err)
		}
		out = append(out, c1Signal{Text: text, Client: parts[0], File: parts[1]})
	}
	return out, sc.Err()
}

var (
	c1Once      sync.Once
	c1Loaded    *c1Index
	c1TestIndex *c1Index // a test sets it to use its own signals
)

func c1Current() *c1Index {
	if c1TestIndex != nil {
		return c1TestIndex
	}
	c1Once.Do(func() {
		sigs, err := parseC1Index(c1IndexRaw)
		if err != nil {
			panic("archcheck c1: " + err.Error())
		}
		c1Loaded = newC1Index(sigs)
	})
	return c1Loaded
}

func runC1(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	return c1Scan(archcheck.RelDir(pass.Pkg.Path()), file)
}

// c1Scan is the check on one file of the package in module-relative directory dir.
func c1Scan(dir string, file *ast.File) []archcheck.Finding {
	ix := c1Current()
	if _, inAgent := c1AgentClient(dir); inAgent {
		// An agent package is where signals live. Here the check proves that the index is complete.
		var out []archcheck.Finding
		for text, lit := range c1FileSignals(file) {
			if _, ok := ix.exact[text]; !ok {
				out = append(out, archcheck.Finding{
					Pos: lit.Pos(),
					Msg: fmt.Sprintf("the c1 index lacks the agent string %s: run \"make archcheck-update\"", c1Short(text)),
				})
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Pos < out[j].Pos })
		return out
	}
	if dir == "agent" || strings.HasPrefix(dir, "agent/") {
		return nil
	}
	var out []archcheck.Finding
	for _, l := range c1Literals(file) {
		s, err := strconv.Unquote(l.Value)
		if err != nil {
			continue
		}
		if sig, ok := ix.match(s); ok {
			out = append(out, archcheck.Finding{
				Pos: l.Pos(),
				Msg: fmt.Sprintf("%s is a %s signal (%s); use agent.Identify / the agent package", c1Short(sig.Text), sig.Client, sig.File),
			})
		}
	}
	return out
}

// c1Short quotes a string and cuts it at 60 bytes.
func c1Short(s string) string {
	if len(s) > 60 {
		s = s[:60] + "..."
	}
	return strconv.Quote(s)
}

// c1BuildIndex reads agent/<client>/ below root and returns the index text. The order is fixed:
// by signal, then by client and file. A signal in two files keeps the first one.
func c1BuildIndex(root string) (string, error) {
	agentDir := filepath.Join(root, "agent")
	entries, err := os.ReadDir(agentDir)
	if err != nil {
		return "", err
	}
	first := map[string]c1Signal{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		client := e.Name()
		err := filepath.WalkDir(filepath.Join(agentDir, client), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments)
			if err != nil {
				return err
			}
			if ast.IsGenerated(f) {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			for text := range c1FileSignals(f) {
				cur, ok := first[text]
				if !ok || client+"\x00"+rel < cur.Client+"\x00"+cur.File {
					first[text] = c1Signal{Text: text, Client: client, File: rel}
				}
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	all := make([]c1Signal, 0, len(first))
	for _, s := range first {
		all = append(all, s)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Text < all[j].Text })
	var b strings.Builder
	b.WriteString("# Generated by \"make archcheck-update\". Do not edit by hand.\n")
	b.WriteString("# The client signals of check c1: the strings of agent/<client>/, one per line:\n")
	b.WriteString("# client, file and the quoted string, split by tabs.\n")
	for _, s := range all {
		b.WriteString(s.Client + "\t" + s.File + "\t" + strconv.Quote(s.Text) + "\n")
	}
	return b.String(), nil
}

// WriteC1Index rewrites the c1 index from the tree below root. "make archcheck-update" calls it
// before it builds the vettool.
func WriteC1Index(root string) error {
	text, err := c1BuildIndex(root)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "internal", "archcheck", "checks", "c1_signals.txt"), []byte(text), 0o644)
}
