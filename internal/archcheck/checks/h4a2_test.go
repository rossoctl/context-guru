package checks

import (
	"go/ast"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/packages"

	"github.com/rossoctl/context-guru/internal/archcheck"
	"path/filepath"
)

func costCheck(t *testing.T, id string) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("%s is not registered", id)
	return archcheck.Check{}
}

// blocking returns the check in Block mode. This keeps the test independent of the shipped mode.
func blocking(c archcheck.Check) archcheck.Check {
	c.Mode = archcheck.Block
	return c
}

// TestH4IsBlockMode pins the shipped mode of H4.
func TestH4IsBlockMode(t *testing.T) {
	if m := costCheck(t, "h4").Mode; m != archcheck.Block {
		t.Errorf("h4 mode = %v, want block", m)
	}
}

// TestA2IsBlockMode pins the shipped mode of A2.
func TestA2IsBlockMode(t *testing.T) {
	if m := costCheck(t, "a2").Mode; m != archcheck.Block {
		t.Errorf("a2 mode = %v, want block", m)
	}
}

// TestH4Testdata runs H4 with an empty baseline. "proxyapp/h4cost" holds the hits, the near misses
// and the markers. "a2lib" is not a host package, so H4 is silent there.
func TestH4Testdata(t *testing.T) {
	a := archcheck.NewAnalyzer(blocking(costCheck(t, "h4")), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "proxyapp/h4cost", "h4lib")
}

// TestA2Testdata runs A2 with an empty baseline. "a2lib" is a library. "proxy/a2host" is a host:
// A2 reports its literals but not its arithmetic. The owner packages hold no finding for their own
// values: internal/modelinfo, config and kvcache.
func TestA2Testdata(t *testing.T) {
	a := archcheck.NewAnalyzer(blocking(costCheck(t, "a2")), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "a2lib", "proxy/a2host", "internal/modelinfo", "config", "kvcache")
}

func TestSplitWords(t *testing.T) {
	cases := map[string]string{
		"cacheReadRate":    "cache read rate",
		"SavedUSD":         "saved usd",
		"USDPrice":         "usd price",
		"cost_per_mtok":    "cost per mtok",
		"perSavedTokenUSD": "per saved token usd",
		"price2":           "price",
		"integrate":        "integrate",
		"rated":            "rated",
	}
	for in, want := range cases {
		if got := strings.Join(splitWords(in), " "); got != want {
			t.Errorf("splitWords(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestCostChecksSeeTheModule is the guard that the checks prove something. It loads the real module
// with type information and runs both checks' own functions on every non-test file. It requires
// that
//   - H4 read many host files and A2 read many library files, with type information, and
//   - each check finds at least the baseline count in every baseline file.
//
// A marker lowers a real count below the raw count, so the raw count is never smaller.
func TestCostChecksSeeTheModule(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
		packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatal(err)
	}
	type scan struct {
		check archcheck.Check
		files int
		raw   map[string]int
	}
	h4, a2 := &scan{check: costCheck(t, "h4"), raw: map[string]int{}}, &scan{check: costCheck(t, "a2"), raw: map[string]int{}}
	for _, p := range pkgs {
		if p.Types == nil || p.TypesInfo == nil {
			continue
		}
		dir := archcheck.RelDir(p.PkgPath)
		for _, f := range p.Syntax {
			name := p.Fset.Position(f.Pos()).Filename
			if strings.HasSuffix(name, "_test.go") || ast.IsGenerated(f) {
				continue
			}
			pass := &analysis.Pass{Fset: p.Fset, Files: []*ast.File{f}, Pkg: p.Types, TypesInfo: p.TypesInfo}
			rel, _ := filepath.Rel(root, name)
			rel = filepath.ToSlash(rel)
			for _, s := range []*scan{h4, a2} {
				if len(s.check.Scope) > 0 && !inHostScope(dir) {
					continue
				}
				s.files++
				if n := len(s.check.Run(pass, f)); n > 0 {
					s.raw[rel] = n
				}
			}
		}
	}
	for _, s := range []*scan{h4, a2} {
		base, err := archcheck.LoadBaseline(s.check.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(base) == 0 {
			t.Fatalf("the %s baseline is empty: the check has nothing to prove", s.check.ID)
		}
		min := 150
		if s.check.ID == "h4" {
			min = 100
		}
		if s.files < min {
			t.Errorf("%s read %d files; it does not see the module", s.check.ID, s.files)
		}
		for file, want := range base {
			if got := s.raw[file]; got < want {
				t.Errorf("%s: %s finds %d, the baseline lists %d: the check does not see this file", file, s.check.ID, got, want)
			}
		}
	}
	// The scope of H4 is not checked here: the framework applies it, not H4's Run, and
	// TestOutOfScopeAndTestFilesAreSkipped proves it.
}

func inHostScope(dir string) bool {
	return archcheck.IsHostDir(dir)
}
