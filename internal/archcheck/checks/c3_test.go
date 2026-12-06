package checks

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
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

// c3GuardProblems says what is wrong when the raw counts of a scan and the baseline disagree. The
// raw count is taken before the markers apply, so a file with a marked finding has a raw count
// above its baseline line. That is not a problem. A baseline line above the raw count is: the
// check does not see that file.
func c3GuardProblems(raw map[string]int, base archcheck.Baseline) []string {
	var out []string
	for file, want := range base {
		if got := raw[file]; got < want {
			out = append(out, fmt.Sprintf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want))
		}
	}
	return out
}

func TestC3GuardAcceptsAMarkedFinding(t *testing.T) {
	// A file with 2 raw findings, 1 covered by a marker: the baseline lists 1, then 0 (no line).
	if p := c3GuardProblems(map[string]int{"proxy/a.go": 2}, archcheck.Baseline{"proxy/a.go": 1}); len(p) != 0 {
		t.Errorf("a marked finding must pass the guard: %v", p)
	}
	if p := c3GuardProblems(map[string]int{"proxy/a.go": 1}, archcheck.Baseline{}); len(p) != 0 {
		t.Errorf("a fully marked file has no baseline line and must pass the guard: %v", p)
	}
	// A baseline line that the scan does not reach fails.
	if p := c3GuardProblems(map[string]int{}, archcheck.Baseline{"proxy/a.go": 1}); len(p) != 1 {
		t.Errorf("a baseline line with no finding must fail the guard, got %v", p)
	}
}

// TestC3CoversEveryAgentClientConstant is the drift guard. Every string constant named Client* in
// the agent package must be in agent.ClientNames, so that c3 names it as a client.
func TestC3CoversEveryAgentClientConstant(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedTypes}
	pkgs, err := packages.Load(cfg, "github.com/rossoctl/context-guru/agent")
	if err != nil || len(pkgs) != 1 || pkgs[0].Types == nil {
		t.Fatalf("cannot load the agent package: %v", err)
	}
	seen := 0
	for _, name := range pkgs[0].Types.Scope().Names() {
		c, ok := pkgs[0].Types.Scope().Lookup(name).(*types.Const)
		if !ok || !strings.HasPrefix(name, "Client") || c.Val().Kind() != constant.String {
			continue
		}
		seen++
		if v := constant.StringVal(c.Val()); !c3ClientNames[strings.ToLower(v)] {
			t.Errorf("agent.%s = %q is not in agent.ClientNames: add it there", name, v)
		}
	}
	if seen < 5 {
		t.Errorf("the scan saw %d Client constants in agent; it does not work", seen)
	}
}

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

// TestC3SeesTheTree is the guard that the check proves something. It loads the real module with
// type information and runs the check's own function on every non-test file. It requires that
//   - it read many files outside agent/, and many files of agent/ (which it must skip),
//   - it recognizes at least 10 reads of a request path (r.URL.Path), so its detector works,
//   - it finds at least the baseline count in every baseline file (see c3GuardProblems).
//
// A marker lowers a real count below the raw count, so the raw count may be larger than the
// baseline, never smaller. The vet run itself reports a hit above the baseline.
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
	for _, problem := range c3GuardProblems(raw, base) {
		t.Error(problem)
	}
	for file := range raw {
		d := filepath.ToSlash(filepath.Dir(file))
		if d == "agent" || strings.HasPrefix(d, "agent/") {
			t.Errorf("%s: an agent package gave a finding", file)
		}
	}
}
