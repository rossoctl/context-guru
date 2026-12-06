package checks

import (
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/packages"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

func m1Reg(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "m1" {
			return c
		}
	}
	t.Fatal("m1 is not registered")
	return archcheck.Check{}
}

// TestM1IsReportMode pins the mode. A later change to Block is a decision, so this test changes with it.
func TestM1IsReportMode(t *testing.T) {
	if m := m1Reg(t).Mode; m != archcheck.Report {
		t.Fatalf("m1 mode is %v, want report", m)
	}
}

// TestM1Testdata runs the check in block mode, so that analysistest sees the findings, with its
// own rows and an empty baseline. The package "components/m1kind" holds the true hits, the near
// misses (clean.go), the ownership of files (keepsmeta_extra.go, keepsmeta2.go, alpha_*.go), the
// reverse case (emptycontent.go), a component with no row (norow.go) and the marker (keepsraw.go).
func TestM1Testdata(t *testing.T) {
	m1TestIndex = map[string]m1Row{
		"keepsraw":     {"none"},
		"keepsmeta":    {"metadata"},
		"alpha":        {"none"},
		"alpha_beta":   {"content"},
		"emptycontent": {"content"},
		"clean":        {"none"},
		"keepscontent": {"content"},
	}
	t.Cleanup(func() { m1TestIndex = nil })
	c := m1Reg(t)
	c.Mode = archcheck.Block
	a := archcheck.NewAnalyzer(c, archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "components/m1kind")
}

func TestM1ParseIndex(t *testing.T) {
	got, err := parseM1Index("# c\nfoo\tnone\nbar_baz\tcontent\n")
	if err != nil || len(got) != 2 || got["foo"].Kind != "none" || got["bar_baz"].Kind != "content" {
		t.Fatalf("good index: %v %v", got, err)
	}
	for _, bad := range []string{"foo\n", "foo\tbig\n", "\tnone\n", "foo none\n"} {
		if _, err := parseM1Index(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

// TestM1IndexIsFresh compares the embedded index with the row files, in both directions. The
// vet run catches a stale index only when it re-analyzes a package (Go's vet cache keys on Go
// files), so this test is the guard that always runs.
func TestM1IndexIsFresh(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	want, err := m1BuildIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if want != m1IndexRaw {
		t.Fatal("internal/archcheck/checks/m1_rows.txt is stale against docs/data-dependence/components: run \"make archcheck-update\"")
	}
}

func m1Load(t *testing.T, patterns ...string) []*packages.Package {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
		packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		t.Fatal(err)
	}
	return pkgs
}

// TestM1SeesTheComponents is the guard that the check proves something. The baseline is empty
// today, so an empty baseline cannot show that the check works. The test loads the two component
// packages with type information and runs the check's own analysis. It requires that
//   - the check finds every registered component, and each one has a row in the index,
//   - files belong to the right component (a file of a longer stem goes to the longer stem, a
//     shared file goes to none),
//   - every component whose row says "content" has at least one keep that the check sees (so the
//     sources, the sinks and the flow all work on the real code), and at least 20 keeps in total,
//   - no component whose row says "none" or "metadata" keeps content (the state of main).
//
// A drop in the keeps means the check stopped seeing a flow, for example after a rename in bifrost.
func TestM1SeesTheComponents(t *testing.T) {
	ix := m1Current()
	pkgs := m1Load(t, "github.com/rossoctl/context-guru/components/offload", "github.com/rossoctl/context-guru/components/reformat")
	registered := map[string]bool{}
	total := 0
	owners := map[string]string{} // base file name -> component name
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Logf("package %s: %v", p.PkgPath, e)
		}
		if p.Types == nil || p.TypesInfo == nil {
			t.Fatalf("package %s has no type information", p.PkgPath)
		}
		pass := &analysis.Pass{Fset: p.Fset, Files: p.Syntax, Pkg: p.Types, TypesInfo: p.TypesInfo}
		st := m1StateOf(pass)
		st.analyze()
		for _, c := range st.comps {
			registered[c.Name] = true
			row, ok := ix[c.Name]
			if !ok {
				t.Errorf("component %q has no row in the index", c.Name)
				continue
			}
			n := len(st.hits[c.Name])
			total += n
			switch {
			case row.Kind == "content" && n == 0:
				t.Errorf("component %q: the row says content, and the check sees no keep: the check lost a flow", c.Name)
			case row.Kind != "content" && n > 0:
				t.Errorf("component %q: the row says %s, and the check sees %d keeps", c.Name, row.Kind, n)
			}
		}
		for f, c := range st.owner {
			if c != nil {
				owners[f] = c.Name
			}
		}
	}
	if len(registered) < 20 {
		names := make([]string, 0, len(registered))
		for n := range registered {
			names = append(names, n)
		}
		sort.Strings(names)
		t.Errorf("the check found %d registered components, want at least 20: %v", len(registered), names)
	}
	for _, n := range []string{"dedup", "summarize", "cacheinject", "textclean", "toolschema", "extract_llm_sweep", "cmdfilter"} {
		if !registered[n] {
			t.Errorf("the check did not find the component %q", n)
		}
	}
	// skeleton registers only under a build tag; every other row must be found.
	for n := range ix {
		if !registered[n] && n != "skeleton" {
			t.Errorf("the index has a row for %q, which neither package registers", n)
		}
	}
	if total < 20 {
		t.Errorf("the check sees %d keeps in all components, want at least 20", total)
	}
	for file, want := range map[string]string{
		"extract_sweep_apply.go": "extract_llm_sweep",
		"summarize_async.go":     "summarize",
		"extract_llm.go":         "extract_llm",
		"extract.go":             "extract",
		"textclean.go":           "textclean",
	} {
		if owners[file] != want {
			t.Errorf("file %s belongs to %q, want %q", file, owners[file], want)
		}
	}
	for _, shared := range []string{"common.go", "state.go", "marker.go"} {
		if c, ok := owners[shared]; ok {
			t.Errorf("shared file %s belongs to component %q, want none", shared, c)
		}
	}
	if base, err := archcheck.LoadBaseline("m1"); err != nil {
		t.Fatal(err)
	} else if len(base) != 0 {
		t.Errorf("the m1 baseline lists %d files, but main has no hit: the test above must change with it", len(base))
	}
}

// TestM1ListsAreLive fails when a field, a function or a store call that the check names is gone
// from its package. A renamed field would stop the check from seeing it, with no error.
func TestM1ListsAreLive(t *testing.T) {
	pkgs := m1Load(t, m1SchemasPkg, m1SchemaPkg, m1StorePkg, m1CompPkg, m1GjsonPkg)
	byPath := map[string]*types.Package{}
	fileOf := func(pkg string, o types.Object) string { // the base name of the declaring file
		for _, p := range pkgs {
			if p.PkgPath == pkg {
				return filepath.Base(p.Fset.Position(o.Pos()).Filename)
			}
		}
		return ""
	}
	for _, p := range pkgs {
		if p.Types == nil {
			t.Fatalf("package %s did not load: %v", p.PkgPath, p.Errors)
		}
		byPath[p.PkgPath] = p.Types
	}
	for _, f := range m1Fields {
		pk := byPath[f.Pkg]
		if pk == nil {
			t.Errorf("package %s not loaded", f.Pkg)
			continue
		}
		obj := pk.Scope().Lookup(f.Owner)
		if obj == nil {
			t.Errorf("%s has no type %s", f.Pkg, f.Owner)
			continue
		}
		st, ok := obj.Type().Underlying().(*types.Struct)
		if !ok {
			t.Errorf("%s.%s is not a struct", f.Pkg, f.Owner)
			continue
		}
		found := false
		for i := 0; i < st.NumFields(); i++ {
			if st.Field(i).Name() == f.Field {
				found = true
				if got := fileOf(f.Pkg, st.Field(i)); got != f.From {
					t.Errorf("%s.%s.%s is declared in %s, the list says %s", f.Pkg, f.Owner, f.Field, got, f.From)
				}
			}
		}
		if !found {
			t.Errorf("%s.%s has no field %s", f.Pkg, f.Owner, f.Field)
		}
	}
	for _, f := range m1Funcs {
		pk := byPath[f.Pkg]
		if pk == nil {
			t.Errorf("package %s not loaded", f.Pkg)
			continue
		}
		obj := pk.Scope().Lookup(f.Name)
		if obj == nil {
			// A method: look it up on ToolCall.
			tc := pk.Scope().Lookup("ToolCall")
			if tc == nil {
				t.Errorf("%s has no %s", f.Pkg, f.Name)
				continue
			}
			if sel := types.NewMethodSet(tc.Type()).Lookup(pk, f.Name); sel != nil {
				obj = sel.Obj()
			}
		}
		if obj == nil {
			t.Errorf("%s has no function or method %s", f.Pkg, f.Name)
			continue
		}
		if got := fileOf(f.Pkg, obj); got != f.From {
			t.Errorf("%s.%s is declared in %s, the list says %s", f.Pkg, f.Name, got, f.From)
		}
	}
	for _, name := range []string{"Put", "PutStash", "MarkSticky"} {
		if byPath[m1StorePkg].Scope().Lookup(name) == nil && !m1HasMethod(byPath[m1StorePkg], "Store", name) {
			t.Errorf("the store package has no %s", name)
		}
	}
	if byPath[m1CompPkg].Scope().Lookup("Register") == nil {
		t.Error("the components package has no Register")
	}
	for _, name := range []string{"Get", "GetBytes"} {
		if byPath[m1GjsonPkg].Scope().Lookup(name) == nil {
			t.Errorf("gjson has no %s", name)
		}
	}
}

func m1HasMethod(pk *types.Package, typ, name string) bool {
	obj := pk.Scope().Lookup(typ)
	if obj == nil {
		return false
	}
	ms := types.NewMethodSet(obj.Type())
	return ms.Lookup(pk, name) != nil
}

// TestM1HashAndMetadataTypes pins the rules that turn content into metadata.
func TestM1HashAndMetadataTypes(t *testing.T) {
	if m1IsMetadata(types.Typ[types.String]) {
		t.Error("a string is not metadata")
	}
	for _, k := range []types.BasicKind{types.Int, types.Float64, types.Bool, types.Uint8} {
		if !m1IsMetadata(types.Typ[k]) {
			t.Errorf("kind %v is metadata", k)
		}
	}
	if m1IsMetadata(types.NewSlice(types.Typ[types.Byte])) {
		t.Error("a []byte is not metadata")
	}
	for _, n := range []string{"hashKey", "sha", "Digest", "contentKey", "Fingerprint"} {
		if n != "sha" && !m1Hashy.MatchString(n) {
			t.Errorf("%q must look like a hash", n)
		}
	}
	for _, n := range []string{"Put", "MessageText", "keep"} {
		if m1Hashy.MatchString(n) {
			t.Errorf("%q must not look like a hash", n)
		}
	}
}

// TestM1BuildIndexRejectsABadKind: a row whose kind is no allowed value stops "make
// archcheck-update" with the file name, before an index is written that every vet run would reject.
func TestM1BuildIndexRejectsABadKind(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "docs", "data-dependence", "components")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	row := "---\nname: x\nkind: content (tools only)\nwhere: w\noff: o\nmetadata_only: m\neverything: e\ndecided_by: d\n---\nReason.\n"
	if err := os.WriteFile(filepath.Join(dir, "x.md"), []byte(row), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := m1BuildIndex(root)
	if err == nil || !strings.Contains(err.Error(), "x.md") || !strings.Contains(err.Error(), "content (tools only)") {
		t.Fatalf("want an error that names the file and the kind, got %v", err)
	}
	row = strings.Replace(row, "content (tools only)", "**metadata**", 1)
	if err := os.WriteFile(filepath.Join(dir, "x.md"), []byte(row), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m1BuildIndex(root); err != nil {
		t.Fatalf("a bold kind is fine: %v", err)
	}
}
