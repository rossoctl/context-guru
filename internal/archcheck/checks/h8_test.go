package checks

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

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

func TestH8Skip(t *testing.T) {
	const mod = "github.com/rossoctl/context-guru/"
	cases := []struct {
		path string
		skip bool
	}{
		{mod + "agent", false},
		{mod + "internal/store", false},
		{mod + "proxyish", false},
		{mod + "dashboard", false},
		{mod + "proxy", true},
		{mod + "proxy/sub", true},
		{mod + "proxyapp", true},
		{mod + "dash/ui", true},
		{mod + "cmd/context-guru-proxy", true},
		{mod + "cmd/gen-datadep", true},
		{mod + "examples/demo", true},
		{mod + "internal/archcheck/checks", true},
		{"golang.org/x/tools/go/analysis", true},
		{"github.com/foo/proxy", true},
	}
	for _, c := range cases {
		if got := skipH8(c.path); got != c.skip {
			t.Errorf("skipH8(%q) = %v, want %v", c.path, got, c.skip)
		}
	}
}

// TestH8SeesTheLibraryPackages is the guard that the check proves something. The baseline is
// empty, because main has no hit. So this test scans the real tree with the check's own
// classifiers and requires that
//   - it read many import declarations in library packages,
//   - it read host files, and found host imports of host packages and of library packages, so the
//     host test is known to work on real paths, and
//   - it found no host import in a library package (the same fact the empty baseline states).
func TestH8SeesTheLibraryPackages(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	base, err := archcheck.LoadBaseline("h8")
	if err != nil {
		t.Fatal(err)
	}
	const mod = "github.com/rossoctl/context-guru"
	var libFiles, libImports, hostFiles, hostToHost, hostToLib int
	hits := map[string]int{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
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
		lib := !skipH8(mod + "/" + dir)
		if dir == "" {
			lib = true
		}
		if !lib {
			if isHostDir(dir) {
				hostFiles++
				for _, s := range f.Imports {
					p, _ := strconv.Unquote(s.Path.Value)
					if !strings.HasPrefix(p, mod+"/") {
						continue
					}
					if isHostDir(archcheck.RelDir(p)) {
						hostToHost++
					} else {
						hostToLib++
					}
				}
			}
			return nil
		}
		libFiles++
		for _, s := range f.Imports {
			libImports++
			p, _ := strconv.Unquote(s.Path.Value)
			if isHostDir(archcheck.RelDir(p)) {
				hits[filepath.ToSlash(rel)]++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if libFiles < 100 || libImports < 500 {
		t.Errorf("the scan read %d library files and %d imports: it does not see the tree", libFiles, libImports)
	}
	if hostFiles < 50 || hostToLib < 100 || hostToHost < 1 {
		t.Errorf("the scan read %d host files, %d host imports of library packages and %d of host packages: the host test does not work on real paths", hostFiles, hostToLib, hostToHost)
	}
	for file, n := range hits {
		if n > base[file] {
			t.Errorf("%s imports a host package %d times, the baseline allows %d", file, n, base[file])
		}
	}
	for file, want := range base {
		if hits[file] < want {
			t.Errorf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, hits[file], want)
		}
	}
}
