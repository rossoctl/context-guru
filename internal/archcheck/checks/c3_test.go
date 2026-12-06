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

func c3Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "c3" {
			return c
		}
	}
	t.Fatal("c3 is not registered")
	return archcheck.Check{}
}

// TestC3IsReportMode: C3 is a rule of thumb. It must not fail CI until the team switches it to
// block mode.
func TestC3IsReportMode(t *testing.T) {
	if m := c3Check(t).Mode; m != archcheck.Report {
		t.Errorf("c3 mode = %v, want report", m)
	}
}

// TestC3Testdata runs the analyzer in block mode with an empty baseline, so that a finding is a
// diagnostic that analysistest can match against the "want" comments. "c3lib" is a library
// package, "cmd/c3host" is a host and "agent/c3owner" is an agent package that must give no finding.
func TestC3Testdata(t *testing.T) {
	c := c3Check(t)
	c.Mode = archcheck.Block
	a := archcheck.NewAnalyzer(c, archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "c3lib", "cmd/c3host", "agent/c3owner", "c3support/dispatchtest")
}

// TestC3SeesTheTree is the guard that the check proves something. It loads the real module with
// type information and runs the check's own function on every non-test file. It requires that
//   - it read many files outside agent/, and many files of agent/ (which it must skip),
//   - it recognizes at least 10 reads of a request path (r.URL.Path), so its detector works,
//   - it finds at least the baseline count in every baseline file, and
//   - every file with a raw hit is in the baseline.
func TestC3IsTestSupport(t *testing.T) {
	cases := map[string]bool{
		"github.com/rossoctl/context-guru/internal/testutil":      true,
		"github.com/rossoctl/context-guru/dispatch/dispatchtest":  true,
		"github.com/rossoctl/context-guru/dispatch":               false,
		"github.com/rossoctl/context-guru/testutil2":              false,
		"github.com/rossoctl/context-guru/keepalive":              false,
		"github.com/rossoctl/context-guru/internal/testutil_test": true,
	}
	for p, want := range cases {
		if got := c3IsTestSupport(p); got != want {
			t.Errorf("c3IsTestSupport(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestC3SeesTheTree(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	c := c3Check(t)
	base, err := archcheck.LoadBaseline("c3")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
		packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatal(err)
	}
	var read, hostFiles, agentFiles, pathReads int
	raw := map[string]int{}
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Logf("package %s: %v", p.PkgPath, e)
		}
		if p.Types == nil || p.TypesInfo == nil {
			continue
		}
		isAgent := c3IsAgent(p.PkgPath)
		for _, f := range p.Syntax {
			name := p.Fset.Position(f.Pos()).Filename
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			switch {
			case isAgent:
				agentFiles++
			default:
				read++
				if !c2IsLibrary(p.PkgPath) {
					hostFiles++
				}
			}
			if !isAgent {
				w := &c3Walker{info: p.TypesInfo}
				ast.Inspect(f, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && w.isRequestPathRead(sel) {
						pathReads++
					}
					return true
				})
			}
			pass := &analysis.Pass{Fset: p.Fset, Files: []*ast.File{f}, Pkg: p.Types, TypesInfo: p.TypesInfo}
			if n := len(c.Run(pass, f)); n > 0 {
				rel, _ := filepath.Rel(root, name)
				raw[filepath.ToSlash(rel)] = n
			}
		}
	}
	if read < 300 {
		t.Errorf("the check read %d files outside agent/; it does not see the tree", read)
	}
	if hostFiles < 50 {
		t.Errorf("the check read %d host files; it does not see the hosts", hostFiles)
	}
	if agentFiles < 10 {
		t.Errorf("the check skipped %d agent files; the exclusion is not tested", agentFiles)
	}
	// The detector of a path read must work on the real tree: the hosts read r.URL.Path in many places.
	if pathReads < 10 {
		t.Errorf("the check saw %d reads of a request path in the tree; its detector does not work", pathReads)
	}
	for file, want := range base {
		if got := raw[file]; got < want {
			t.Errorf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want)
		}
	}
	// The baseline is the whole truth: a hit that no marker covers is in the baseline.
	for file, n := range raw {
		if base[file] == 0 {
			t.Errorf("%s: the scan finds %d, and the baseline lists none: run \"make archcheck-update\"", file, n)
		}
	}
	for file := range raw {
		d := filepath.ToSlash(filepath.Dir(file))
		if d == "agent" || strings.HasPrefix(d, "agent/") {
			t.Errorf("%s: an agent package gave a finding", file)
		}
	}
}
