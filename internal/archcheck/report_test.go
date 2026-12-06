package archcheck_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/internal/archcheck"
	_ "github.com/rossoctl/context-guru/internal/archcheck/checks"
)

// reportModule builds the vettool and a tiny module that has the module path of this repo, so the
// host scope "proxy" applies. It returns the vettool and the module directory.
func reportModule(t *testing.T, files map[string]string) (self, root string) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the vettool and runs go vet")
	}
	dir := t.TempDir()
	self = filepath.Join(dir, "archcheck")
	build := exec.Command("go", "build", "-o", self, "github.com/rossoctl/context-guru/internal/archcheck/cmd/archcheck")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the vettool: %v\n%s", err, out)
	}
	root = filepath.Join(dir, "mod")
	files["go.mod"] = "module github.com/rossoctl/context-guru\n\ngo 1.22\n"
	for name, src := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return self, root
}

// TestPrintReportBypassesTheVetCache runs the report twice on the same tree. Both runs must print
// the findings. The second run is the one that a vet cache would silence. If a future Go release
// stops hashing the vet flags, the stamp no longer busts the cache, and this test fails.
func TestPrintReportBypassesTheVetCache(t *testing.T) {
	self, root := reportModule(t, map[string]string{"proxy/a.go": "package proxy\n\nconst floor = 80000\n"})
	for run := 1; run <= 2; run++ {
		var out strings.Builder
		if err := archcheck.PrintReport(root, self, &out); err != nil {
			t.Fatalf("run %d: %v\n%s", run, err, out.String())
		}
		if !strings.Contains(out.String(), "[arch:h2]") {
			t.Fatalf("run %d printed no h2 finding:\n%s", run, out.String())
		}
	}
}

// TestPrintReportSwallowsTheVetExitStatus: a package that does not build makes go vet exit with a
// status. The report prints a note and returns no error.
func TestPrintReportSwallowsTheVetExitStatus(t *testing.T) {
	self, root := reportModule(t, map[string]string{"proxy/a.go": "package proxy\n\nvar x int = \"text\"\n"})
	var out strings.Builder
	if err := archcheck.PrintReport(root, self, &out); err != nil {
		t.Fatalf("the report must not fail: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "go vet exited with status 1: a block-mode finding, a stale index or a build error (see above)") {
		t.Fatalf("no note about the exit status:\n%s", out.String())
	}
}
