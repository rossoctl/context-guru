package checks

import (
	"os"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/internal/testutil"
)

// The heavy-CI coverage step sets GOFLAGS=-json. The go tool, which these
// tests run, then prints JSON where they read plain text.
func TestMain(m *testing.M) {
	testutil.DropJSONFromGOFLAGS()
	os.Exit(m.Run())
}

func TestGOFLAGSHasNoJSON(t *testing.T) {
	if f := os.Getenv("GOFLAGS"); strings.Contains(f, "-json") {
		t.Fatalf("GOFLAGS = %q, want no -json", f)
	}
}
