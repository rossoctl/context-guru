package checks

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

func h2Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "h2" {
			return c
		}
	}
	t.Fatal("h2 is not registered")
	return archcheck.Check{}
}

const h2FakeIndex = `# fake
keepalive	MaxSessions	3	int	50000
`

// TestH2Testdata runs the analyzer on testdata with an empty baseline. The check ships in Report
// mode, which prints to stderr, so the test runs it in Block mode to see each finding. The package
// "h2lib" is out of scope, and the test file of "proxy/h2case" is skipped.
func TestH2Testdata(t *testing.T) {
	useH1Index(t, h2FakeIndex)
	c := h2Check(t)
	c.Mode = archcheck.Block
	a := archcheck.NewAnalyzer(c, archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "proxy/h2case", "h2lib")
}

func TestH2ShipsInReportMode(t *testing.T) {
	if got := h2Check(t).Mode; got != archcheck.Report {
		t.Errorf("h2 mode = %v, want report", got)
	}
}

// TestH2SeesTheHostPackages is the guard that the check proves something. It scans the real host
// packages with the check's own function (without types, so it does not apply the H1 skip: the raw
// count is never smaller than the real one) and requires that
//   - it read many files in every host directory, and
//   - it finds at least the baseline count in every baseline file.
func TestH2SeesTheHostPackages(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	c := h2Check(t)
	base, err := archcheck.LoadBaseline("h2")
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("the h2 baseline is empty: the check has nothing to prove")
	}
	files := map[string]int{}
	raw := map[string]int{}
	for _, scope := range c.Scope {
		err := filepath.WalkDir(filepath.Join(root, scope), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ParseComments)
			if err != nil {
				return err
			}
			files[scope]++
			rel, _ := filepath.Rel(root, path)
			raw[filepath.ToSlash(rel)] = len(c.Run(nil, f))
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
		if got := raw[file]; got < want {
			t.Errorf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want)
		}
	}
}

func TestH2Floats(t *testing.T) {
	cases := []struct {
		text string
		want bool // a hit
	}{
		{"0", false}, {"0.0", false}, {"0.5", false}, {"1", false}, {"1.0", false}, {"2.0", false},
		{"100.0", false}, {"1e3", false}, {"1e5", false}, {"1E5", false}, {"1e-10", false}, {"1E-10", false},
		{"0.001", false}, {"1000.0", false}, {"0.95", true}, {"0.1", true}, {"0.01", true}, {"3.5", true},
		{"296.5", true}, {"10.0", true}, {"15.0", true}, {"1e4", false}, {"2e5", true}, {"2E5", true},
	}
	for _, c := range cases {
		lit := &ast.BasicLit{Kind: token.FLOAT, Value: c.text}
		if _, got := h2Calibrated(lit, nil); got != c.want {
			t.Errorf("float %s: hit = %v, want %v", c.text, got, c.want)
		}
	}
}

// binStack returns the stack of a literal that is an operand of the given operator.
func binStack(lit ast.Expr, op token.Token) []ast.Node {
	return []ast.Node{&ast.BinaryExpr{X: lit, Op: op, Y: &ast.Ident{Name: "x"}}}
}

// TestH2TimeUnits: a time unit is exempt in arithmetic and in every comparison, in seconds and in
// milliseconds, and only there.
func TestH2TimeUnits(t *testing.T) {
	ops := map[token.Token]bool{
		token.MUL: true, token.QUO: true, token.REM: true,
		token.GEQ: true, token.GTR: true, token.LSS: true, token.LEQ: true, token.EQL: true, token.NEQ: true,
		token.ADD: false, token.SUB: false, token.LAND: false,
	}
	for _, v := range []string{"3600", "86400", "604800", "3600000", "86400000", "604800000"} {
		for op, exempt := range ops {
			lit := &ast.BasicLit{Kind: token.INT, Value: v}
			if _, hit := h2Calibrated(lit, binStack(lit, op)); hit == exempt {
				t.Errorf("int %s with %s: hit = %v, want %v", v, op, hit, !exempt)
			}
		}
		// No operator around it: a hit.
		if _, hit := h2Calibrated(&ast.BasicLit{Kind: token.INT, Value: v}, nil); !hit {
			t.Errorf("int %s alone must be a hit", v)
		}
	}
	// The same values as floats.
	for _, v := range []string{"86400e3", "86400000.0", "6.048e8", "3600.0"} {
		lit := &ast.BasicLit{Kind: token.FLOAT, Value: v}
		if _, hit := h2Calibrated(lit, binStack(lit, token.MUL)); hit {
			t.Errorf("float %s in a product must be exempt", v)
		}
		if _, hit := h2Calibrated(lit, nil); !hit {
			t.Errorf("float %s alone must be a hit", v)
		}
	}
	// A minute in milliseconds is a unit in a product, and a limit in a comparison.
	lit := &ast.BasicLit{Kind: token.INT, Value: "60000"}
	if _, hit := h2Calibrated(lit, binStack(lit, token.MUL)); hit {
		t.Error("60000 in a product must be exempt")
	}
	if _, hit := h2Calibrated(lit, binStack(lit, token.GTR)); !hit {
		t.Error("60000 in a comparison must be a hit")
	}
}

func TestH2Ints(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"0", false}, {"42", false}, {"99", false}, {"100", false}, {"101", true}, {"250", true},
		{"1000", false}, {"1_000_000", false}, {"128", false}, {"4096", false}, {"4097", true},
		{"0x1F4", false}, {"0o644", false}, {"0644", false}, {"0b1111", false}, {"80_000", true},
		{"1000000000000000000000", true}, {"3600", true},
	}
	for _, c := range cases {
		lit := &ast.BasicLit{Kind: token.INT, Value: c.text}
		if _, got := h2Calibrated(lit, nil); got != c.want {
			t.Errorf("int %s: hit = %v, want %v", c.text, got, c.want)
		}
	}
}
