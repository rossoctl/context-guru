package checks

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

func h8Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "h8" {
			return c
		}
	}
	t.Fatal("h8 is not registered")
	return archcheck.Check{}
}

// TestH8Testdata runs the analyzer with an empty baseline. It covers a direct import, a blank and
// a renamed import, a chain of 2 and 3 packages, a marker that breaks a chain, and the near misses:
// a host that imports a host, cmd/, examples/, internal/archcheck, a test file, and the names
// proxyish and dashboard, which only start like a host directory.
func TestH8Testdata(t *testing.T) {
	a := archcheck.NewAnalyzer(h8Check(t), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a,
		"h8direct", "h8blank", "h8mid", "h8top", "h8marked", "h8above", "h8clean",
		"proxy/h8host", "proxy/h8host2", "dash/h8host", "cmd/h8tool", "examples/h8ex", "internal/archcheck/h8x")
}

func skipPass(t *testing.T, path, filename string) *analysis.Pass {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, "package p\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	return &analysis.Pass{Fset: fset, Files: []*ast.File{f}, Pkg: types.NewPackage(path, "p")}
}

func TestH8Skip(t *testing.T) {
	const mod = "github.com/rossoctl/context-guru/"
	goroot := filepath.Join(runtime.GOROOT(), "src")
	cases := []struct {
		path, file string
		skip       bool
	}{
		{mod + "agent", "/w/agent/a.go", false},
		{mod + "internal/store", "/w/internal/store/a.go", false},
		{mod + "proxyish", "/w/proxyish/a.go", false},
		{mod + "dashboard", "/w/dashboard/a.go", false},
		{"h8direct", "/w/testdata/src/h8direct/a.go", false}, // a testdata package has a bare path
		{mod + "proxy", "/w/proxy/a.go", true},
		{mod + "proxy/sub", "/w/proxy/sub/a.go", true},
		{mod + "proxyapp", "/w/proxyapp/a.go", true},
		{mod + "dash/ui", "/w/dash/ui/a.go", true},
		{mod + "cmd/context-guru-proxy", "/w/cmd/context-guru-proxy/a.go", true},
		{mod + "cmd/gen-datadep", "/w/cmd/gen-datadep/a.go", true},
		{mod + "examples/demo", "/w/examples/demo/a.go", true},
		{mod + "internal/archcheck/checks", "/w/internal/archcheck/checks/a.go", true},
		{"golang.org/x/tools/go/analysis", "/m/golang.org/x/tools/analysis.go", true},
		{"github.com/foo/proxy", "/m/github.com/foo/proxy/a.go", true},
		{"net/http", filepath.Join(goroot, "net/http/client.go"), true}, // the standard library
		{"unicode", filepath.Join(goroot, "unicode/tables.go"), true},
	}
	for _, c := range cases {
		if got := skipH8(skipPass(t, c.path, c.file)); got != c.skip {
			t.Errorf("skipH8(%q, %q) = %v, want %v", c.path, c.file, got, c.skip)
		}
	}
	if skipH8(&analysis.Pass{Fset: token.NewFileSet(), Pkg: types.NewPackage("h8empty", "p")}) {
		t.Error("a package with no file must not be skipped by the GOROOT test")
	}
}

const h8Mod = "github.com/rossoctl/context-guru"

// h8Stats is what a scan of a source tree saw.
type h8Stats struct {
	libFiles, libImports             int
	hostFiles, hostToHost, hostToLib int
	raw                              map[string]int // library file -> imports of a host package
}

// h8ScanTree reads the import declarations of every non-test file under root with the classifiers
// of the check. It does not apply markers or skip generated files: raw is an upper bound of what
// the analyzer reports, never a lower one.
func h8ScanTree(root string) (h8Stats, error) {
	s := h8Stats{raw: map[string]int{}}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "testdata", "node_modules", ".claude":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		dir := filepath.ToSlash(filepath.Dir(rel))
		if dir == "." {
			dir = ""
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		pass := &analysis.Pass{Pkg: types.NewPackage(h8Mod+"/"+dir, "p")}
		if dir == "" || !skipH8(pass) {
			s.libFiles++
			for _, spec := range f.Imports {
				s.libImports++
				p, _ := strconv.Unquote(spec.Path.Value)
				if archcheck.IsHostDir(archcheck.RelDir(p)) {
					s.raw[filepath.ToSlash(rel)]++
				}
			}
			return nil
		}
		if archcheck.IsHostDir(dir) {
			s.hostFiles++
			for _, spec := range f.Imports {
				p, _ := strconv.Unquote(spec.Path.Value)
				if !strings.HasPrefix(p, h8Mod+"/") {
					continue
				}
				if archcheck.IsHostDir(archcheck.RelDir(p)) {
					s.hostToHost++
				} else {
					s.hostToLib++
				}
			}
		}
		return nil
	})
	return s, err
}

// h8GuardProblems compares a scan with the baseline in one direction only: the scan must find at
// least as many as the baseline lists. A marker or a generated file lowers the real count below
// the raw count, so a marked exception never fails this guard. The vet run enforces the other
// direction.
func h8GuardProblems(s h8Stats, base archcheck.Baseline) []string {
	var out []string
	for file, want := range base {
		if got := s.raw[file]; got < want {
			out = append(out, fmt.Sprintf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want))
		}
	}
	return out
}

// TestH8SeesTheLibraryPackages is the guard that the check proves something. The baseline is
// empty, because main has no hit. So this test scans the real tree with the check's own
// classifiers and requires that
//   - it read many import declarations in library packages,
//   - it read host files, and found host imports of host packages and of library packages, so the
//     host test is known to work on real paths, and
//   - it finds at least the baseline count in every baseline file.
func TestH8SeesTheLibraryPackages(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	base, err := archcheck.LoadBaseline("h8")
	if err != nil {
		t.Fatal(err)
	}
	s, err := h8ScanTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if s.libFiles < 100 || s.libImports < 500 {
		t.Errorf("the scan read %d library files and %d imports: it does not see the tree", s.libFiles, s.libImports)
	}
	if s.hostFiles < 50 || s.hostToLib < 100 || s.hostToHost < 1 {
		t.Errorf("the scan read %d host files, %d host imports of library packages and %d of host packages: the host test does not work on real paths", s.hostFiles, s.hostToLib, s.hostToHost)
	}
	for _, p := range h8GuardProblems(s, base) {
		t.Error(p)
	}
}

// TestH8GuardAllowsAMarkedImport proves that a real exception does not break the guard. The
// tree has one library file with a marked host import and one generated file with a host import.
// Both count in the raw scan, and the empty baseline still passes. A baseline line for a file with
// no raw hit fails.
func TestH8GuardAllowsAMarkedImport(t *testing.T) {
	root := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("lib1/a.go", "package lib1\n\n//arch:ok h8 a deliberate exception\nimport _ \""+h8Mod+"/proxy\"\n")
	write("lib1/gen.go", "// Code generated by hand. DO NOT EDIT.\n\npackage lib1\n\nimport _ \""+h8Mod+"/dash\"\n")
	write("lib1/clean.go", "package lib1\n\nimport _ \"net/http\"\n")
	s, err := h8ScanTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if s.raw["lib1/a.go"] != 1 || s.raw["lib1/gen.go"] != 1 || s.raw["lib1/clean.go"] != 0 || s.libFiles != 3 {
		t.Fatalf("the scan is wrong: %+v", s)
	}
	if p := h8GuardProblems(s, archcheck.Baseline{}); len(p) != 0 {
		t.Errorf("a marked or generated import fails the guard: %v", p)
	}
	if p := h8GuardProblems(s, archcheck.Baseline{"lib1/clean.go": 1}); len(p) != 1 {
		t.Errorf("a baseline line with no raw hit must fail the guard, got %v", p)
	}
}
