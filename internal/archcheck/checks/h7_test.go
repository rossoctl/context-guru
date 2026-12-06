package checks

import (
	"go/types"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/packages"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

func h7Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "h7" {
			return c
		}
	}
	t.Fatal("h7 is not registered")
	return archcheck.Check{}
}

// TestH7IsReportMode pins the mode. A later change to Block is a decision, so this test changes with it.
func TestH7IsReportMode(t *testing.T) {
	if m := h7Check(t).Mode; m != archcheck.Report {
		t.Fatalf("h7 mode is %v, want report", m)
	}
}

// TestH7Testdata runs the analyzer on testdata with an empty baseline. "proxy/h7host" is a host
// package, "h7other" is not and holds a chain that must not hit, and the libraries are h7lib*.
// The test adds two generic entries of its own, one for a package and one for a method.
func TestH7Testdata(t *testing.T) {
	h7Generic["h7libg.Report.Gate"] = "test: a setter"
	h7Generic["h7libg.Pass"] = "test: a pass-through"
	t.Cleanup(func() {
		delete(h7Generic, "h7libg.Report.Gate")
		delete(h7Generic, "h7libg.Pass")
	})
	c := h7Check(t)
	c.Mode = archcheck.Block
	a := archcheck.NewAnalyzer(c, archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "proxy/h7host", "proxy/h7host2", "h7other", "h7liba")
}

// TestH7ChainChoiceIsStable runs the analyzer on the testdata several times and requires the same
// messages each time. The testdata has functions with 2 equal chains. A choice that depended on
// map order would show here.
func TestH7ChainChoiceIsStable(t *testing.T) {
	h7Generic["h7libg.Report.Gate"] = "test: a setter"
	h7Generic["h7libg.Pass"] = "test: a pass-through"
	t.Cleanup(func() {
		delete(h7Generic, "h7libg.Report.Gate")
		delete(h7Generic, "h7libg.Pass")
	})
	c := h7Check(t)
	c.Mode = archcheck.Block
	a := archcheck.NewAnalyzer(c, archcheck.Baseline{})
	messages := func() string {
		var out []string
		for _, r := range analysistest.Run(t, analysistest.TestData(), a, "proxy/h7host") {
			for _, d := range r.Diagnostics {
				out = append(out, d.Message)
			}
		}
		sort.Strings(out)
		return strings.Join(out, "\n")
	}
	first := messages()
	if !strings.Contains(first, "TieNames runs library steps") {
		t.Fatalf("the tie functions gave no hit:\n%s", first)
	}
	for i := 0; i < 4; i++ {
		if got := messages(); got != first {
			t.Fatalf("run %d gave other messages:\n%s\n--- first run:\n%s", i+2, got, first)
		}
	}
}

// TestH7GenericListHasReasons keeps the list honest: each entry has a reason.
func TestH7GenericListHasReasons(t *testing.T) {
	for k, why := range h7Generic {
		if strings.TrimSpace(why) == "" {
			t.Errorf("h7Generic[%q] has no reason", k)
		}
	}
}

// TestH7GenericNamesExist is the drift guard of h7Generic. Each key must name a package of this
// module (a whole-package entry), or a function or a method of one ("dir.Func", "dir.Type.Method").
// A rename in the library would otherwise leave a key that matches nothing: the false hit that
// the entry hides would come back, and nobody would see why.
func TestH7GenericNamesExist(t *testing.T) {
	if testing.Short() {
		t.Skip("loads the library packages with types")
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	// The testdata test adds its own keys and removes them again. The tests run one after the
	// other, so only the real keys are here.
	var dirs []string
	for key := range h7Generic {
		dir, _, _ := strings.Cut(key, ".")
		dirs = append(dirs, "./"+dir)
	}
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedTypes | packages.NeedImports}
	pkgs, err := packages.Load(cfg, dirs...)
	if err != nil {
		t.Fatal(err)
	}
	byDir := map[string]*packages.Package{}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			continue
		}
		byDir[strings.TrimPrefix(p.PkgPath, h7Module+"/")] = p
	}
	for key := range h7Generic {
		dir, rest, hasSym := strings.Cut(key, ".")
		p := byDir[dir]
		if p == nil {
			t.Errorf("h7Generic[%q]: no package %s in this module", key, dir)
			continue
		}
		if !hasSym {
			continue
		}
		typeName, method, isMethod := strings.Cut(rest, ".")
		obj := p.Types.Scope().Lookup(typeName)
		switch {
		case obj == nil:
			t.Errorf("h7Generic[%q]: package %s has no %s", key, dir, typeName)
		case !isMethod:
			if _, ok := obj.(*types.Func); !ok {
				t.Errorf("h7Generic[%q]: %s is not a function", key, typeName)
			}
		default:
			m, _, _ := types.LookupFieldOrMethod(types.NewPointer(obj.Type()), true, p.Types, method)
			if _, ok := m.(*types.Func); !ok {
				t.Errorf("h7Generic[%q]: %s has no method %s", key, typeName, method)
			}
		}
	}
}

// TestH7SeesTheHostPackages is the guard that the check proves something. It loads the real host
// packages with type information and runs the check's own function on each file. It requires that
//   - it read many files in every host directory, and
//   - it finds at least the baseline count in every baseline file.
//
// A marker lowers a real count below the raw count, so the raw count is never smaller.
func TestH7SeesTheHostPackages(t *testing.T) {
	if testing.Short() {
		t.Skip("loads the host packages with types")
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	c := h7Check(t)
	base, err := archcheck.LoadBaseline("h7")
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("the h7 baseline is empty: the check has nothing to prove")
	}
	var patterns []string
	for _, s := range c.Scope {
		patterns = append(patterns, "./"+s+"/...")
	}
	cfg := &packages.Config{
		Dir:  root,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]int{} // scope dir -> files read
	raw := map[string]int{}   // file -> raw findings
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			t.Fatalf("package %s does not load: %v", p.PkgPath, p.Errors[0])
		}
		pass := &analysis.Pass{Fset: p.Fset, Files: p.Syntax, Pkg: p.Types, TypesInfo: p.TypesInfo}
		for _, f := range p.Syntax {
			path := p.Fset.Position(f.Pos()).Filename
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			for _, scope := range c.Scope {
				if rel == scope || strings.HasPrefix(rel, scope+"/") {
					files[scope]++
				}
			}
			raw[rel] = len(c.Run(pass, f))
		}
	}
	for _, scope := range c.Scope {
		if files[scope] == 0 {
			t.Errorf("scope %s: the check read no Go file", scope)
		}
	}
	for file, want := range base {
		if got := raw[file]; got < want {
			t.Errorf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want)
		}
	}
}

func TestH7LibDir(t *testing.T) {
	cases := []struct{ path, want string }{
		{"github.com/rossoctl/context-guru/keepalive", "keepalive"},
		{"github.com/rossoctl/context-guru/components/offload", "components/offload"},
		{"github.com/rossoctl/context-guru/internal/tokens", "internal/tokens"},
		{"github.com/rossoctl/context-guru/proxy", ""},
		{"github.com/rossoctl/context-guru/proxy/sub", ""},
		{"github.com/rossoctl/context-guru/dash", ""},
		{"github.com/rossoctl/context-guru/cmd/context-guru-proxy", ""},
		{"github.com/rossoctl/context-guru/examples/x", ""},
		{"github.com/rossoctl/context-guru/internal/archcheck", ""},
		{"github.com/rossoctl/context-guru/proxyish", "proxyish"},
		{"net/http", ""},
		{"github.com/rossoctl/accountant", ""},
		{"golang.org/x/tools/go/analysis", ""},
		{"h7liba", "h7liba"},
	}
	for _, c := range cases {
		if got := h7LibDir(c.path); got != c.want {
			t.Errorf("h7LibDir(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}
