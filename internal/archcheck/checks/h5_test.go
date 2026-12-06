package checks

import (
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

func h5Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "h5" {
			return c
		}
	}
	t.Fatal("h5 is not registered")
	return archcheck.Check{}
}

// TestH5Testdata runs the analyzer on testdata with an empty baseline: each unmarked hit is a
// finding. The package "h5lib" is out of scope and the test file is skipped, so neither has a want.
func TestH5Testdata(t *testing.T) {
	a := archcheck.NewAnalyzer(h5Check(t), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "proxy", "h5lib")
}

func TestH5Phrase(t *testing.T) {
	cases := []struct {
		text, want string
	}{
		{"// Mirrors proxy.captureContentFor", "mirrors"},
		{"// MIRRORS the thing", "mirrors"},
		{"// keep in sync with X", "keep in sync"},
		{"// kept in step with X", "kept in step"},
		{"// same as dash.Foo", "same as"},
		{"// same as in fillStrategyMeta", "same as"},
		{"// same as before", ""},
		{"// same as any other arm", ""},
		{"// same as /api/sessions", ""},
		{"// this is not the same as SavedUnique", ""},
		{"// the same as before, but the same as captureState", "same as"},
		{"// a mirror image", ""},
		{"// A and B mirror KVCacheSuggestion.InsufficientData", "mirror"},
		{"// a mirror of the proxy", ""},
		{"// to mirror the library", "to mirror"},
		{"// Mirrored from proxy", "mirrored"},
		{"// mirroring dash.Foo", "mirroring"},
		{"// kept in sync by hand", "kept in sync"},
		{"// keeps in sync with X", "keeps in sync"},
		{"// stays in sync with the library", "in sync with"},
		{"// keep in step is not a phrase of the check", ""},
		{"// to avoid a copy that must keep in step", ""},
		{"// works the same as and/or input/output 24/7", ""},
		{"// same as input/output", ""},
		{"// same as 24/7", ""},
		{"// same as create-strategy/create-campaign", ""},
		// U+0130 grows by one byte when lower-cased. The scan must not panic or shift.
		{"// \u0130\u0130\u0130 mirrors X", "mirrors"},
		{"// \u0130\u0130\u0130 same as dash.Foo", "same as"},
	}
	for _, c := range cases {
		if got := h5Phrase(c.text); got != c.want {
			t.Errorf("h5Phrase(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

// TestH5SeesTheHostPackages is the guard that the check proves something. A scan that read no
// host file would find nothing, and an empty baseline would then look clean. This test scans the
// real host packages with the check's own function and requires that
//   - it read many files in every host directory, and
//   - it finds at least the baseline count in every baseline file.
//
// A marker lowers a real count below the raw count, so the raw count is never smaller.
func TestH5SeesTheHostPackages(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	c := h5Check(t)
	base, err := archcheck.LoadBaseline("h5")
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("the h5 baseline is empty: the check has nothing to prove")
	}
	files := map[string]int{} // scope dir -> files read
	raw := map[string]int{}   // file -> raw findings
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
