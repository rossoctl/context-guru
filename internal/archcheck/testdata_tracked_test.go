package archcheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// TestAnalysistestPackagesAreTracked fails when a testdata package that a check test loads is not
// tracked by git. A .gitignore rule such as "lib/" can hide such a folder: the test then passes
// on the author's machine and fails on a clean checkout.
func TestAnalysistestPackagesAreTracked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not available: cannot check which testdata files git tracks")
	}
	files, err := filepath.Glob("checks/*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no check test files found (err %v)", err)
	}
	var pkgs []string
	for _, f := range files {
		file, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Run" {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "analysistest" {
				return true
			}
			// analysistest.Run(t, dir, analyzer, patterns...)
			for _, a := range call.Args[min(3, len(call.Args)):] {
				if lit, ok := a.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if s, err := strconv.Unquote(lit.Value); err == nil {
						pkgs = append(pkgs, s)
					}
				}
			}
			return true
		})
	}
	if len(pkgs) == 0 {
		t.Fatal("found no analysistest.Run package: the scan does not work")
	}
	if out, err := exec.Command("git", "rev-parse", "--is-inside-work-tree").Output(); err != nil || string(out) != "true\n" {
		t.Skip("not inside a git work tree: cannot check which testdata files git tracks")
	}
	for _, p := range pkgs {
		dir := filepath.Join("checks", "testdata", "src", filepath.FromSlash(p))
		out, err := exec.Command("git", "ls-files", "--", dir).Output()
		if err != nil {
			t.Fatalf("git ls-files %s: %v", dir, err)
		}
		if len(out) == 0 {
			t.Errorf("testdata package %q (%s) has no file that git tracks: a .gitignore rule may hide it", p, dir)
		}
	}
}
