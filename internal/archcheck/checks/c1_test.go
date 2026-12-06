package checks

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

func c1Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "c1" {
			return c
		}
	}
	t.Fatal("c1 is not registered")
	return archcheck.Check{}
}

func withC1Index(t *testing.T, sigs []c1Signal) {
	t.Helper()
	c1TestIndex = newC1Index(sigs)
	t.Cleanup(func() { c1TestIndex = nil })
}

// TestC1Testdata runs the analyzer with its own small index. Hits are in "c1lib" and "c1cmd". The
// package agent/fakeclient is the home of the signals: only a signal missing from the index is
// reported there.
func TestC1Testdata(t *testing.T) {
	withC1Index(t, []c1Signal{
		{Text: "x-fake-session-id", Client: "fake", File: "agent/fakeclient/f.go"},
		{Text: "[Fake interrupted by user", Client: "fake", File: "agent/fakeclient/f.go"},
		{Text: "FakeTool", Client: "fake", File: "agent/fakeclient/f.go"},
	})
	a := archcheck.NewAnalyzer(c1Check(t), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "c1lib", "c1cmd", "agent/fakeclient")
}

func TestC1Matching(t *testing.T) {
	ix := newC1Index([]c1Signal{
		{Text: "Read", Client: "cc", File: "f"},
		{Text: "x-cc-agent-id", Client: "cc", File: "f"},
		{Text: "[Image #", Client: "cc", File: "f"},
		{Text: "metadata.user_id", Client: "cc", File: "f"},
	})
	cases := []struct {
		lit  string
		want bool
	}{
		{"Read", true},
		{"Reading", false},
		{"read", false},
		{"x-cc-agent-id", true},
		{"the x-cc-agent-id header", true},
		{"x-cc-agent-ids", true},
		{"[Image #3]", true},
		{"metadata.user_id", true},
		{"a metadata.user_id b", false}, // a path or field matches a whole literal only
	}
	for _, c := range cases {
		_, got := ix.match(c.lit)
		if got != c.want {
			t.Errorf("match(%q) = %v, want %v", c.lit, got, c.want)
		}
	}
}

func TestC1SkipRules(t *testing.T) {
	for _, s := range []string{"abc", "usage", "model", "a\nb", strings.Repeat("x", c1MaxLen+1)} {
		if !c1Skipped(s) {
			t.Errorf("%q must be skipped", s)
		}
	}
	for _, s := range []string{"Bash", "x-codex-turn-metadata", "[Request interrupted by user"} {
		if c1Skipped(s) {
			t.Errorf("%q must be a signal", s)
		}
	}
	for s, why := range c1Skip {
		if why == "" {
			t.Errorf("skip entry %q has no reason", s)
		}
	}
}

// TestC1IndexIsFresh compares the embedded index with the tree. A stale line in either direction
// fails. The analyzer catches a missing signal in a vet run too, but only this test sees a line
// that no longer has a source.
func TestC1IndexIsFresh(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	want, err := c1BuildIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if want != c1IndexRaw {
		t.Fatal("internal/archcheck/checks/c1_signals.txt is stale: run \"make archcheck-update\"")
	}
}

// TestC1SeesTheAgentPackages is the guard that the check proves something. An empty index would
// make every scan clean. The test requires the index to hold signals of every agent/<client>
// directory, and the check to scan many non-test files outside agent/. It also requires that
// the scan finds at least the baseline count in every baseline file.
func TestC1SeesTheAgentPackages(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	ix := c1Current()
	if len(ix.exact) < 50 {
		t.Fatalf("the c1 index holds %d signals: too few", len(ix.exact))
	}
	byClient := map[string]int{}
	for _, s := range ix.exact {
		byClient[s.Client]++
	}
	entries, err := os.ReadDir(filepath.Join(root, "agent"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// A client with no string of its own (a package of imports only) has no line. That is allowed
		// for "all" only, the package that registers the others.
		if byClient[e.Name()] == 0 && e.Name() != "all" {
			t.Errorf("the c1 index has no signal of agent/%s", e.Name())
		}
	}
	base, err := archcheck.LoadBaseline("c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("the c1 baseline is empty: the check has nothing to prove")
	}
	scanned := 0
	raw := map[string]int{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".claude", "node_modules", "testdata", "vendor":
				return filepath.SkipDir
			}
			if rel == "agent" || strings.HasPrefix(rel, "agent/") || rel == "bin" || strings.HasPrefix(rel, "bin/") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		scanned++
		raw[rel] = len(c1Scan(filepath.ToSlash(filepath.Dir(rel)), f))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 200 {
		t.Errorf("the scan read %d files outside agent/: too few", scanned)
	}
	for file, want := range base {
		if got := raw[file]; got < want {
			t.Errorf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want)
		}
	}
}

// TestC1GeneratedFilesAreNotSignals builds the index of the testdata tree. A generated file is
// skipped, and an ordinary file is read.
func TestC1GeneratedFilesAreNotSignals(t *testing.T) {
	root, err := filepath.Abs("testdata/src")
	if err != nil {
		t.Fatal(err)
	}
	// c1BuildIndex reads root/agent/<client>.
	text, err := c1BuildIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "x-generated-only-header") {
		t.Error("a string of a generated file is in the index")
	}
	if !strings.Contains(text, "x-fake-session-id") {
		t.Error("the index lacks the string of an ordinary file")
	}
}

// TestC1ImportsOnly drops the import spec nodes and nothing else: a literal that equals an import
// path, elsewhere in the same file, stays.
func TestC1ImportsOnly(t *testing.T) {
	src := "package p\nimport \"net/http\"\nvar a = \"net/http\"\nvar b = http.StatusOK\n"
	f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	lits := c1Literals(f)
	if len(lits) != 1 || lits[0].Value != `"net/http"` {
		t.Fatalf("got %d literals, want the one in var a", len(lits))
	}
}
