// The shared host-plugin code's own tests, run from `go test ./...` so CI runs them with the rest of the repo.
// The Python tests use a temporary HOME and a fake subprocess, and never start a service.
package hostcommon

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHostCommonPythonTests(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	cmd := exec.Command("python3", "-I", "-W", "ignore", "-m", "unittest", "discover", "-s", ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("python tests: %v\n%s", err, out)
	}
}

func TestHostCommonNodeTests(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	// The bypass module is plain JavaScript, so any Node that has node:test is enough. The Pi tests need 22.18.
	files, _ := filepath.Glob(filepath.Join("test", "*.test.mjs"))
	if len(files) == 0 {
		t.Fatal("no node tests found")
	}
	if out, err := exec.Command("node", append([]string{"--test"}, files...)...).CombinedOutput(); err != nil {
		t.Fatalf("node tests: %v\n%s", err, out)
	}
}

// Each plugin ships from its own folder, so each holds a checked-in copy of the shared bypass module.
func TestBypassCopiesMatchTheSource(t *testing.T) {
	for _, copy := range [][2]string{
		{"bypass.mjs", "../pi-package/extensions/bypass.mjs"},
		{"bypass.d.mts", "../pi-package/extensions/bypass.d.mts"},
		{"bypass.mjs", "../opencode-plugin/bypass.mjs"},
	} {
		want, err := os.ReadFile(copy[0])
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(copy[1])
		if err != nil {
			t.Fatalf("%v\nrun: cp host-common/%s %s", err, copy[0], filepath.Clean(filepath.Join("host-common", copy[1])))
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from host-common/%s. Run: cp host-common/%s %s",
				filepath.Clean(filepath.Join("host-common", copy[1])), copy[0], copy[0], filepath.Clean(filepath.Join("host-common", copy[1])))
		}
	}
}
