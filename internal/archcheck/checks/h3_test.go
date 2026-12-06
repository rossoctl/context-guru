package checks

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

func h3Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "h3" {
			return c
		}
	}
	t.Fatal("h3 is not registered")
	return archcheck.Check{}
}

func useH3Index(t *testing.T, ix map[string]h3Field) {
	t.Helper()
	h3TestIndex = ix
	t.Cleanup(func() { h3TestIndex = nil })
}

var h3FakeIndex = map[string]h3Field{
	"stop_reason":   {"stop_reason", "respfacts/a.go"},
	"tool_use":      {"tool_use", "respfacts/a.go"},
	"tool_calls":    {"tool_calls", "respfacts/a.go"},
	"usage":         {"usage", "respfacts/a.go"},
	"usageMetadata": {"usageMetadata", "respfacts/a.go"},
	"cache_control": {"cache_control", "respfacts/a.go"},
	"input_tokens":  {"input_tokens", "respfacts/a.go"},
	"max_tokens":    {"max_tokens", "respfacts/a.go"},
}

// TestH3IsReportMode pins the mode. A later change to Block is a decision, so this test changes with it.
func TestH3IsReportMode(t *testing.T) {
	if m := h3Check(t).Mode; m != archcheck.Report {
		t.Fatalf("h3 mode is %v, want report", m)
	}
}

// TestH3Testdata runs the check in block mode, so that analysistest sees the findings, with its own
// small index and an empty baseline. "proxy/h3lib" is a host package, "h3other" is outside the
// host packages, and "schema" is a source package of the index.
func TestH3Testdata(t *testing.T) {
	useH3Index(t, h3FakeIndex)
	c := h3Check(t)
	c.Mode = archcheck.Block
	a := archcheck.NewAnalyzer(c, archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "proxy/h3lib", "h3other", "schema")
}

func TestH3Names(t *testing.T) {
	cases := []struct{ in, want string }{
		{"stop_reason", "stop_reason"},
		{`"stop_reason"`, "stop_reason"},
		{`"stop_reason":`, "stop_reason"},
		{" tool_use ", "tool_use"},
		{"usage.input_tokens", ""}, // a path holds no single name
		{"r.stop_reason", ""},
		{"the usage object", ""},
		{"SELECT stop_reason", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := h3NameOf(c.in); got != c.want {
			t.Errorf("h3NameOf(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for _, seg := range []string{"stop_reason", "cache_creation_input_tokens", "ephemeral_1h_input_tokens", "usageMetadata", "usage"} {
		if !h3Qualifies(seg) {
			t.Errorf("%q must qualify", seg)
		}
	}
	for _, seg := range []string{"content", "type", "input", "messages", "usage_at", "usage_unaccounted", "run_in_background", "Usage", "a_"} {
		if h3Qualifies(seg) {
			t.Errorf("%q must not qualify", seg)
		}
	}
	for s, why := range h3Skip {
		if why == "" {
			t.Errorf("skip entry %q has no reason", s)
		}
	}
}

// TestH3IndexIsFresh compares the embedded index with the tree. A stale line in either direction
// fails.
func TestH3IndexIsFresh(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	want, err := h3BuildIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if want != h3IndexRaw {
		t.Fatal("internal/archcheck/checks/h3_fields.txt is stale: run \"make archcheck-update\"")
	}
}

// TestH3SeesTheHostPackages is the guard that the check proves something. An empty index finds
// nothing, and an empty baseline would then look clean. The test requires an index with the known
// fields from the known library files, a scan of many host files, and, in every baseline file, at
// least the baseline count under the literal rule (an upper bound of what the analyzer finds).
func TestH3SeesTheHostPackages(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	ix := h3Current()
	for name, file := range map[string]string{
		"stop_reason":             "respfacts/calls.go",
		"cache_control":           "accwire/body.go",
		"cache_read_input_tokens": "providerusage/providerusage.go",
		"previous_response_id":    "schema/wire.go",
		"cachePoint":              "schema/breakpoints.go",
		"usage":                   "respfacts/usage.go",
		"tool_use":                "schema/outputcalls.go",
	} {
		if got := ix[name].File; got != file {
			t.Errorf("the h3 index has %q from %q, want %q", name, got, file)
		}
	}
	if len(ix) < 40 {
		t.Errorf("the h3 index holds %d fields: too few", len(ix))
	}
	base, err := archcheck.LoadBaseline("h3")
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("the h3 baseline is empty: the check has nothing to prove")
	}
	for _, known := range []string{"dash/transcript.go", "dash/toolinventory.go"} {
		if _, ok := base[known]; !ok {
			t.Errorf("the h3 baseline lacks %s, a known live case", known)
		}
	}
	scanned := 0
	raw := map[string]int{}
	for _, dir := range archcheck.HostDirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			scanned++
			rel, _ := filepath.Rel(root, path)
			raw[filepath.ToSlash(rel)] = h3RawCount(f, ix)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if scanned < 100 {
		t.Errorf("the scan read %d host files: too few", scanned)
	}
	for file, want := range base {
		if _, err := os.Stat(filepath.Join(root, file)); err != nil {
			t.Errorf("the baseline lists %s, which does not exist", file)
			continue
		}
		if got := raw[file]; got < want {
			t.Errorf("%s: the scan finds %d, the baseline lists %d: the check does not see this file", file, got, want)
		}
	}
}

// TestH3SkipEntriesAreLive fails when an h3Skip entry is no longer a candidate of the source
// packages. A dead entry would stay in the list forever and hide nothing.
func TestH3SkipEntriesAreLive(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	cand := map[string]bool{}
	for _, dir := range h3SourceDirs {
		ents, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			n := e.Name()
			if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, dir, n), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range h3Strings(f) {
				s, err := strconv.Unquote(l.Value)
				if err != nil {
					continue
				}
				for _, seg := range h3Segments(strings.Trim(s, "\" :")) {
					if h3Shaped(seg) {
						cand[seg] = true
					}
				}
			}
		}
	}
	for name := range h3Skip {
		if !cand[name] {
			t.Errorf("h3Skip lists %q, which no source package holds any more: remove the entry", name)
		}
		if !h3Shaped(name) {
			t.Errorf("h3Skip lists %q, which the index would not take anyway: remove the entry", name)
		}
	}
}
