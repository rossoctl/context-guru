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

func c2Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "c2" {
			return c
		}
	}
	t.Fatal("c2 is not registered")
	return archcheck.Check{}
}

// TestC2Testdata runs the analyzer with an empty baseline. The package "c2lib" is a library and
// holds the hits, the near misses and the markers. "proxyapp", "agent" and "agent/claude" are host or
// agent packages: they read client headers and must produce no finding.
func TestC2Testdata(t *testing.T) {
	a := archcheck.NewAnalyzer(c2Check(t), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "c2lib", "proxyapp", "agent", "agent/claude")
}

func TestC2IsLibrary(t *testing.T) {
	cases := map[string]bool{
		"github.com/rossoctl/context-guru/keepalive":                                           true,
		"github.com/rossoctl/context-guru/internal/record":                                     true,
		"github.com/rossoctl/context-guru/components/all":                                      true,
		"github.com/rossoctl/context-guru/agentx":                                              true,
		"github.com/rossoctl/context-guru/proxy":                                               false,
		"github.com/rossoctl/context-guru/proxy/sub":                                           false,
		"github.com/rossoctl/context-guru/proxyapp/eventsexport":                               false,
		"github.com/rossoctl/context-guru/dash":                                                false,
		"github.com/rossoctl/context-guru/cmd/context-guru-proxy":                              false,
		"github.com/rossoctl/context-guru/examples/x":                                          false,
		"github.com/rossoctl/context-guru/agent":                                               false,
		"github.com/rossoctl/context-guru/agent/codex":                                         false,
		"github.com/rossoctl/context-guru/agent [github.com/rossoctl/context-guru/agent.test]": false,
		"github.com/rossoctl/context-guru/keepalive_test":                                      true,
	}
	for p, want := range cases {
		if got := c2IsLibrary(p); got != want {
			t.Errorf("c2IsLibrary(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestC2IsClientHeader(t *testing.T) {
	yes := []string{"User-Agent", "user-agent", "X-Stainless-Os", "Anthropic-Version", "anthropic-beta", "OpenAI-Project",
		"x-app", "X-Codex-Turn-Metadata", "x-codex-parent-thread-id", "x-opencode-session-id", "x-pi", "x-pi-foo", "x-bob-x",
		"Originator", "session-id", "thread-id", "x-task-id", "x-claude-code-agent-id", "x-context-guru-client"}
	no := []string{"Content-Type", "Content-Encoding", "Authorization", "Accept", "x-api-key", "x-context-guru-session",
		"x-request-kind", "X-Pipeline", "X-Application", "X-Pi2", "x-session-id", ""}
	for _, k := range yes {
		if !c2IsClientHeader(k) {
			t.Errorf("%q should be a client header", k)
		}
	}
	for _, k := range no {
		if c2IsClientHeader(k) {
			t.Errorf("%q should be generic", k)
		}
	}
}

// TestC2SeesTheLibraryPackages is the guard that the check proves something. It loads the real
// module with type information and runs the check's own function on every non-test file. It
// requires that
//   - it read many library files, and many agent and host files (which it must skip), and
//   - it finds at least the baseline count in every baseline file.
//
// A marker lowers a real count below the raw count, so the raw count is never smaller.
func TestC2SeesTheLibraryPackages(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	c := c2Check(t)
	base, err := archcheck.LoadBaseline("c2")
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("the c2 baseline is empty: the check has nothing to prove")
	}
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
		packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatal(err)
	}
	var libFiles, skipped int
	raw := map[string]int{}
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Logf("package %s: %v", p.PkgPath, e)
		}
		if p.Types == nil || p.TypesInfo == nil {
			continue
		}
		lib := c2IsLibrary(p.PkgPath)
		for _, f := range p.Syntax {
			name := p.Fset.Position(f.Pos()).Filename
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			if !lib {
				skipped++
			} else {
				libFiles++
			}
			pass := &analysis.Pass{Fset: p.Fset, Files: []*ast.File{f}, Pkg: p.Types, TypesInfo: p.TypesInfo}
			if n := len(c.Run(pass, f)); n > 0 {
				rel, _ := filepath.Rel(root, name)
				raw[filepath.ToSlash(rel)] = n
			}
		}
	}
	if libFiles < 200 {
		t.Errorf("the check read %d library files; it does not see the library", libFiles)
	}
	if skipped < 50 {
		t.Errorf("the check skipped %d host and agent files; the exclusion is not tested", skipped)
	}
	for file, want := range base {
		if got := raw[file]; got < want {
			t.Errorf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want)
		}
	}
	// No excluded package may give a finding.
	for file := range raw {
		d := filepath.ToSlash(filepath.Dir(file))
		for _, e := range c2Excluded {
			if d == e || strings.HasPrefix(d, e+"/") {
				t.Errorf("%s: an excluded package gave a finding", file)
			}
		}
	}
}
