package archcheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
)

// toy flags each comment that holds the word FLAG. It has the id "toy". Registering it here
// affects only this test binary.
var toy = Check{
	ID:    "toy",
	Doc:   "test check",
	Mode:  Block,
	Scope: []string{"proxy"},
	Run: func(_ *analysis.Pass, f *ast.File) []Finding {
		var out []Finding
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if strings.Contains(c.Text, "FLAG") {
					out = append(out, Finding{Pos: c.Pos(), Msg: "flagged"})
				}
			}
		}
		return out
	},
}

func init() { Register(toy) }

// run parses the files and runs the analyzer on them as the package pkgPath. It returns the
// diagnostics as "file:line: message".
func run(t *testing.T, a *analysis.Analyzer, pkgPath string, files map[string]string) []string {
	t.Helper()
	fset := token.NewFileSet()
	var parsed []*ast.File
	for name, src := range files {
		f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, f)
	}
	var got []string
	pass := &analysis.Pass{
		Analyzer: a,
		Fset:     fset,
		Files:    parsed,
		Pkg:      types.NewPackage(pkgPath, "p"),
		Report: func(d analysis.Diagnostic) {
			p := fset.Position(d.Pos)
			got = append(got, filepath.Base(p.Filename)+":"+strconv.Itoa(p.Line)+": "+d.Message)
		},
	}
	if _, err := a.Run(pass); err != nil {
		t.Fatal(err)
	}
	return got
}

func wantCount(t *testing.T, got []string, n int, substr string) {
	t.Helper()
	if len(got) != n {
		t.Fatalf("got %d diagnostics, want %d: %q", len(got), n, got)
	}
	for _, g := range got {
		if !strings.Contains(g, substr) {
			t.Errorf("diagnostic %q lacks %q", g, substr)
		}
	}
}

const twoHits = `package p

// FLAG one
var a = 1

// FLAG two
var b = 2
`

func TestBaselineEqualPasses(t *testing.T) {
	a := NewAnalyzer(toy, Baseline{"proxy/a.go": 2})
	wantCount(t, run(t, a, "proxy", map[string]string{"a.go": twoHits}), 0, "")
}

func TestCountAboveBaselineFails(t *testing.T) {
	a := NewAnalyzer(toy, Baseline{"proxy/a.go": 1})
	wantCount(t, run(t, a, "proxy", map[string]string{"a.go": twoHits}), 2, "baseline allows 1")
	a = NewAnalyzer(toy, Baseline{})
	wantCount(t, run(t, a, "proxy", map[string]string{"a.go": twoHits}), 2, "baseline allows 0")
}

func TestCountBelowBaselineFailsUntilLowered(t *testing.T) {
	a := NewAnalyzer(toy, Baseline{"proxy/a.go": 3})
	wantCount(t, run(t, a, "proxy", map[string]string{"a.go": twoHits}), 1, "make archcheck-update")
}

func TestStaleBaselineLineFails(t *testing.T) {
	a := NewAnalyzer(toy, Baseline{"proxy/a.go": 2, "proxy/gone.go": 1})
	wantCount(t, run(t, a, "proxy", map[string]string{"a.go": twoHits}), 1, "proxy/gone.go")
}

func TestOutOfScopeAndTestFilesAreSkipped(t *testing.T) {
	a := NewAnalyzer(toy, Baseline{})
	wantCount(t, run(t, a, "lib", map[string]string{"a.go": twoHits}), 0, "")
	wantCount(t, run(t, a, "github.com/rossoctl/context-guru/proxy", map[string]string{"a_test.go": twoHits}), 0, "")
	wantCount(t, run(t, a, "github.com/rossoctl/context-guru/proxy", map[string]string{"a.go": twoHits}), 2, "flagged")
}

func TestExternalTestPackageDoesNotJudgeStaleLines(t *testing.T) {
	a := NewAnalyzer(toy, Baseline{"proxy/a.go": 2})
	wantCount(t, run(t, a, "github.com/rossoctl/context-guru/proxy_test", map[string]string{"b_test.go": "package p\n"}), 0, "")
}

func TestMarkerExemptsOneFinding(t *testing.T) {
	src := `package p

//arch:ok toy the twin is pinned by a test
// FLAG one
var a = 1

// FLAG two
var b = 2
`
	a := NewAnalyzer(toy, Baseline{})
	wantCount(t, run(t, a, "proxy", map[string]string{"a.go": src}), 1, "baseline allows 0")
	// With the marker, the count is 1, so a baseline of 1 passes.
	a = NewAnalyzer(toy, Baseline{"proxy/a.go": 1})
	wantCount(t, run(t, a, "proxy", map[string]string{"a.go": src}), 0, "")
}

func TestBadMarkerExemptsNothing(t *testing.T) {
	for name, marker := range map[string]string{
		"empty reason": "//arch:ok toy",
		"blank reason": "//arch:ok toy   ",
		"wrong id":     "//arch:ok other because",
		"no id":        "//arch:ok",
	} {
		src := "package p\n\n" + marker + "\n// FLAG one\nvar a = 1\n"
		a := NewAnalyzer(toy, Baseline{})
		if got := run(t, a, "proxy", map[string]string{"a.go": src}); len(got) != 1 {
			t.Errorf("%s: the bad marker must exempt nothing, got %q", name, got)
		}
	}
}

func TestMarkerAnalyzerReportsBadMarkers(t *testing.T) {
	src := `package p

//arch:ok toy a good reason
//arch:ok toy
//arch:ok nosuch some reason
//arch:ok
//arch:okay not a marker
var a = 1
`
	got := run(t, MarkerAnalyzer(), "anything", map[string]string{"a.go": src})
	want := []string{`needs a reason`, `unknown check "nosuch"`, `needs a check id`}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %d diagnostics", got, len(want))
	}
	for i, w := range want {
		if !strings.Contains(got[i], w) {
			t.Errorf("diagnostic %d = %q, want it to contain %q", i, got[i], w)
		}
	}
}

func TestReportModeNeverFails(t *testing.T) {
	c := toy
	c.ID, c.Mode = "toyreport", Report
	// Silence the stderr line of report mode.
	old := os.Stderr
	null, _ := os.Open(os.DevNull)
	os.Stderr = null
	defer func() { os.Stderr = old }()
	a := NewAnalyzer(c, Baseline{})
	wantCount(t, run(t, a, "proxy", map[string]string{"a.go": twoHits}), 0, "")
}

// TestAllFlagPrintsEveryFinding: with -all, a report-mode check prints each finding, also one that
// the baseline allows. This is what the report command relies on.
func TestAllFlagPrintsEveryFinding(t *testing.T) {
	c := toy
	c.ID, c.Mode = "toyall", Report
	// A baseline that allows both hits: without -all the check prints nothing.
	a := NewAnalyzer(c, Baseline{"proxy/a.go": 2})
	capture := func() string {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stderr
		os.Stderr = w
		wantCount(t, run(t, a, "proxy", map[string]string{"a.go": twoHits}), 0, "")
		os.Stderr = old
		w.Close()
		buf := make([]byte, 1<<16)
		n, _ := r.Read(buf)
		return string(buf[:n])
	}
	if got := capture(); got != "" {
		t.Fatalf("without -all the check printed %q", got)
	}
	if err := a.Flags.Set("all", "true"); err != nil {
		t.Fatal(err)
	}
	got := capture()
	if n := strings.Count(got, "[arch:toyall] flagged"); n != 2 {
		t.Fatalf("with -all the check printed %d findings, want 2: %q", n, got)
	}
	if err := a.Flags.Set("stamp", "x"); err != nil {
		t.Fatalf("the stamp flag must exist: %v", err)
	}
}

func TestReportWithNoReportModeCheck(t *testing.T) {
	var out strings.Builder
	// The only check is in block mode: nothing runs, and the command says so.
	if err := printReport(t.TempDir(), "no-such-vettool", &out, []Check{toy}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no check is in report mode") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestBaselineFormatParseRoundTrip(t *testing.T) {
	b := Baseline{"proxy/b.go": 2, "dash/a.go": 1}
	got, err := ParseBaseline(b.Format("toy"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["proxy/b.go"] != 2 || got["dash/a.go"] != 1 {
		t.Fatalf("round trip = %v", got)
	}
	for _, bad := range []string{"proxy/a.go", "proxy/a.go x", "proxy/a.go 0", "a 1\na 2"} {
		if _, err := ParseBaseline(bad); err == nil {
			t.Errorf("ParseBaseline(%q) must fail", bad)
		}
	}
}

func TestMergeCountsKeepsTheLargerAndDropsZero(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "1.txt"), []byte("proxy/a.go 1\nproxy/z.go 0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "2.txt"), []byte("proxy/a.go 3\n"), 0o644)
	b, err := MergeCounts(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != 1 || b["proxy/a.go"] != 3 {
		t.Fatalf("merged = %v", b)
	}
}

func TestRegisterRejectsDuplicates(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a duplicate id must panic")
		}
	}()
	Register(toy)
}

type toyFact struct{}

func (*toyFact) AFact() {}

func TestRegisterRejectsExportWithoutFactTypes(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Export without FactTypes must panic")
		}
	}()
	c := toy
	c.ID = "toyexport"
	c.Export = func(*analysis.Pass, []Finding) {}
	Register(c)
}

// TestSkipFactTypesAndExportHooks covers the 3 hooks of a check that works with facts: FactTypes
// reach the analyzer, Skip leaves a package out of Run and Export, and Export runs once for a
// package in scope and gets only the findings that no marker covers, with their Data.
func TestSkipFactTypesAndExportHooks(t *testing.T) {
	var exported [][]Finding
	c := toy
	c.ID = "toyhooks"
	c.Scope = nil
	c.FactTypes = []analysis.Fact{new(toyFact)}
	c.Skip = func(pass *analysis.Pass) bool { return pass.Pkg.Path() == "skipme" }
	c.Run = func(_ *analysis.Pass, f *ast.File) []Finding {
		var out []Finding
		for _, cg := range f.Comments {
			for _, cm := range cg.List {
				if strings.Contains(cm.Text, "FLAG") {
					out = append(out, Finding{Pos: cm.Pos(), Msg: "flagged", Data: cm.Text})
				}
			}
		}
		return out
	}
	c.Export = func(_ *analysis.Pass, kept []Finding) { exported = append(exported, kept) }
	a := NewAnalyzer(c, Baseline{"other/a.go": 1})
	if len(a.FactTypes) != 1 {
		t.Fatalf("the analyzer has %d fact types, want 1", len(a.FactTypes))
	}
	src := "package p\n\n//arch:ok toyhooks a reason\n// FLAG covered\nvar a = 1\n\n// FLAG kept\nvar b = 2\n"

	run(t, a, "skipme", map[string]string{"a.go": src})
	if len(exported) != 0 {
		t.Fatalf("Export ran for a skipped package: %v", exported)
	}
	if got := run(t, a, "other", map[string]string{"a.go": src}); len(got) != 0 {
		t.Fatalf("the baseline of 1 must pass, got %q", got)
	}
	if len(exported) != 1 || len(exported[0]) != 1 || exported[0][0].Data != "// FLAG kept" {
		t.Fatalf("Export must run once with the one unmarked finding, got %v", exported)
	}
	// Export runs for a package with no finding too, so a check can export a fact only when it wants.
	run(t, a, "other", map[string]string{"a.go": "package p\n"})
	if len(exported) != 2 || len(exported[1]) != 0 {
		t.Fatalf("Export must run for a package with no finding, got %v", exported)
	}
}

func TestIsHostDir(t *testing.T) {
	for dir, want := range map[string]bool{
		"proxy": true, "proxy/sub": true, "proxyapp": true, "dash/ui": true, "cmd/context-guru-proxy": true,
		"proxyish": false, "dashboard": false, "cmd": false, "cmd/gen-datadep": false, "agent": false, "": false,
	} {
		if got := IsHostDir(dir); got != want {
			t.Errorf("IsHostDir(%q) = %v, want %v", dir, got, want)
		}
	}
}
