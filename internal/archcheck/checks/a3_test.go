package checks

import (
	"go/ast"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/packages"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

func a3Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "a3" {
			return c
		}
	}
	t.Fatal("a3 is not registered")
	return archcheck.Check{}
}

// TestA3Testdata runs the analyzer with an empty baseline. "a3lib" holds hits, near misses and a
// marker. "a3tokens" defines BilledDeltaFactor and may use it.
func TestA3Testdata(t *testing.T) {
	a := archcheck.NewAnalyzer(a3Check(t), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "a3lib", "a3tokens")
}

// TestA3SeesTheModule is the guard that the check proves something. It loads the real module with
// type information, runs the check's function on every non-test file and requires that it read
// many files and finds at least the baseline count in every baseline file.
func TestA3SeesTheModule(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	c := a3Check(t)
	base, err := archcheck.LoadBaseline("a3")
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("the a3 baseline is empty: the check has nothing to prove")
	}
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
		packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatal(err)
	}
	var files int
	raw := map[string]int{}
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Logf("package %s: %v", p.PkgPath, e)
		}
		if p.Types == nil || p.TypesInfo == nil {
			continue
		}
		for _, f := range p.Syntax {
			name := p.Fset.Position(f.Pos()).Filename
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			files++
			pass := &analysis.Pass{Fset: p.Fset, Files: []*ast.File{f}, Pkg: p.Types, TypesInfo: p.TypesInfo}
			if n := len(c.Run(pass, f)); n > 0 {
				rel, _ := filepath.Rel(root, name)
				raw[filepath.ToSlash(rel)] = n
			}
		}
	}
	if files < 400 {
		t.Errorf("the check read %d files; it does not see the module", files)
	}
	for file, want := range base {
		if got := raw[file]; got < want {
			t.Errorf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want)
		}
	}
}
