package bodystash

import (
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/internal/testutil"
)

const module = "github.com/rossoctl/context-guru"

// bodystash is a library package: a host (the proxy, the Cortex plugin) imports it, never the
// reverse. This test enforces that rule. It reads the full dependency list, so an indirect import
// is covered too.
func TestBodystashDoesNotImportAHost(t *testing.T) {
	out := testutil.GoListDeps(t, ".")
	deps := strings.Fields(out)
	for _, pkg := range deps {
		if isHost(pkg) {
			t.Errorf("bodystash depends on host package %s; move the logic into a library package", pkg)
		}
	}
}

func isHost(pkg string) bool {
	for _, host := range []string{"/proxy", "/proxyapp", "/cmd", "/adapters", "/dash"} {
		root := module + host
		if pkg == root || strings.HasPrefix(pkg, root+"/") {
			return true
		}
	}
	return false
}
