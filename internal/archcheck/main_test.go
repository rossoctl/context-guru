package archcheck

import (
	"os"
	"testing"

	"github.com/rossoctl/context-guru/internal/testutil"
)

// The heavy-CI coverage step sets GOFLAGS=-json. The go tool, which these
// tests run, then prints JSON where they read plain text.
func TestMain(m *testing.M) {
	testutil.DropJSONFromGOFLAGS()
	os.Exit(m.Run())
}
