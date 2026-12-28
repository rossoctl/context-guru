package checks

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/rossoctl/context-guru/internal/archcheck"
	"github.com/rossoctl/context-guru/internal/archcheck/h6index"
)

func h6Check(t *testing.T, id string) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == id {
			c.Mode = archcheck.Block // keeps the test independent of the shipped mode
			return c
		}
	}
	t.Fatalf("%s is not registered", id)
	return archcheck.Check{}
}

// TestH6IsBlockMode pins the shipped mode of H6. It reads the registration, not h6Check, which
// sets Block itself.
func TestH6IsBlockMode(t *testing.T) {
	for _, c := range archcheck.Checks() {
		if c.ID == "h6" {
			if c.Mode != archcheck.Block {
				t.Errorf("h6 mode = %v, want block", c.Mode)
			}
			return
		}
	}
	t.Fatal("h6 is not registered")
}

// useH6Index swaps the index for one test and restores the embedded one.
func useH6Index(t *testing.T, text string) {
	t.Helper()
	old := h6IndexText
	h6IndexText = text
	h6Once = sync.Once{}
	t.Cleanup(func() {
		h6IndexText = old
		h6Once = sync.Once{}
	})
}

const h6FakeIndex = `# fake
internal/h6pub	public
internal/h6deep	public
internal/h6hostonly	host-only
internal/h6exempt	host-only
internal/h6chain	host-only
`

// TestH6Testdata runs h6 with a fake index and an empty baseline. "proxy/h6host" holds a hit, a
// public internal package, an exempt one, a library import, a marked import and a test file.
// "proxy/h6clean" imports no internal package. The library package is out of scope.
func TestH6Testdata(t *testing.T) {
	useH6Index(t, h6FakeIndex)
	old := h6Exempt
	h6Exempt = map[string]string{"internal/h6exempt": "a test of the exempt list"}
	t.Cleanup(func() { h6Exempt = old })
	a := archcheck.NewAnalyzer(h6Check(t, "h6"), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "proxy/h6host", "proxy/h6clean", "h6libok")
}

// TestH6IndexTestdata runs h6index with the same fake index. It reports an internal package that
// the index lacks, and an import of a package that the index lists as host-only from a package
// that a public package reaches. A host package and an unreached internal package are not judged.
func TestH6IndexTestdata(t *testing.T) {
	useH6Index(t, h6FakeIndex)
	a := archcheck.NewAnalyzer(h6Check(t, "h6index"), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "h6pubuser", "internal/h6pub", "internal/h6deep", "internal/h6new", "internal/h6hostonly", "proxy/h6clean", "h6libok")
}

func TestH6Classifiers(t *testing.T) {
	for dir, want := range map[string]bool{
		"internal/record": true, "internal/modelinfo/litellm": true, "internal/archcheck": true,
		"internal": false, "internalx/a": false, "proxy/internal/a": false, "github.com/x/internal/a": false, "components": false,
	} {
		if got := h6index.IsInternal(dir); got != want {
			t.Errorf("IsInternal(%q) = %v, want %v", dir, got, want)
		}
	}
	for dir, want := range map[string]bool{
		"": true, "components": true, "adapters/bifrost": true,
		"proxy": false, "proxy/x": false, "proxyish": true, "dash": false, "cmd/context-guru-proxy": false,
		"cmd/gen-datadep": false, "examples/a": false, "internal/x": false,
	} {
		if got := h6index.IsPublic(dir); got != want {
			t.Errorf("IsPublic(%q) = %v, want %v", dir, got, want)
		}
	}
}

// TestH6IndexIsFresh fails when h6_index.txt does not match the imports of the tree.
func TestH6IndexIsFresh(t *testing.T) {
	if testing.Short() {
		t.Skip("loads the whole module")
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	want, err := h6index.Generate(root)
	if err != nil {
		t.Fatal(err)
	}
	if want != h6IndexText {
		t.Fatal("checks/h6_index.txt is stale: run \"make archcheck-update\"")
	}
}

// TestH6ExemptionsExist fails when an exempt entry names no internal package of the tree.
func TestH6ExemptionsExist(t *testing.T) {
	loadH6Index()
	for e, why := range h6Exempt {
		if why == "" {
			t.Errorf("%s: an exemption needs a reason", e)
		}
		if _, ok := h6Dirs[e]; !ok {
			t.Errorf("%s is exempt but is not in the h6 index", e)
		}
	}
}

// TestH6SeesTheHostPackages is the guard that the check proves something. The baseline is empty,
// because every host-only import on main is exempt. A scan that read no host file, or that could
// not classify an import, would find nothing, and the empty baseline would look clean. So the test
// scans the real host packages with the check's own function and requires that
//   - it read many files in every host directory,
//   - the index lists many internal packages, and both states,
//   - without the exemptions it finds the known host-only imports (internal/record in proxy,
//     internal/buildinfo in proxyapp), and with them it finds the baseline count only, and
//   - it finds at least the baseline count in every baseline file.
func TestH6SeesTheHostPackages(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	loadH6Index()
	public, hostOnly := 0, 0
	for _, s := range h6Dirs {
		if s == h6index.Public {
			public++
		} else {
			hostOnly++
		}
	}
	if public < 5 || hostOnly < 5 {
		t.Errorf("the h6 index has %d public and %d host-only lines: it does not see the tree", public, hostOnly)
	}
	base, err := archcheck.LoadBaseline("h6")
	if err != nil {
		t.Fatal(err)
	}
	c := h6Check(t, "h6")
	files := map[string]int{}
	raw, exempted := map[string]int{}, map[string]int{} // raw: no exemptions; exempted: exemptions applied
	for _, scope := range c.Scope {
		err := filepath.WalkDir(filepath.Join(root, scope), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			files[scope]++
			rel, _ := filepath.Rel(root, path)
			exempted[filepath.ToSlash(rel)] = len(h6Hits(f, true))
			raw[filepath.ToSlash(rel)] = len(h6Hits(f, false))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if files[scope] == 0 {
			t.Errorf("scope %s: the check read no Go file", scope)
		}
	}
	for file, want := range base {
		if got := exempted[file]; got < want {
			t.Errorf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want)
		}
	}
	for _, known := range []string{"proxy/recexport.go", "proxyapp/metricspush.go"} {
		if raw[known] == 0 {
			t.Errorf("%s: the scan without the exemptions finds no host-only import: the classifier does not work on real paths", known)
		}
	}
}

// TestH6GuardAllowsAMarkedImport proves that the scan counts an import that a marker covers: the
// marker acts in the analyzer, not in the scan, so a marked exception never fails the guard.
func TestH6GuardAllowsAMarkedImport(t *testing.T) {
	loadH6Index()
	dir := t.TempDir()
	p := filepath.Join(dir, "a.go")
	src := "package a\n\n//arch:ok h6 a deliberate exception\nimport _ \"github.com/rossoctl/context-guru/internal/datadep\"\n"
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(h6Hits(f, false)); n != 1 {
		t.Errorf("the raw scan finds %d, want 1 (internal/datadep is host-only)", n)
	}
	if n := len(h6Hits(f, true)); n != 0 {
		t.Errorf("internal/datadep is exempt: the scan finds %d, want 0", n)
	}
}
