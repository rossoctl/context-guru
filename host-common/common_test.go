// The shared host-plugin code's own tests, run from `go test ./...` so CI runs them with the rest of the repo.
// The Python tests use a temporary HOME and a fake subprocess, and never start a service.
package hostcommon

import (
	"os/exec"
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
