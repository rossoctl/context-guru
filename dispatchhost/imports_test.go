package dispatchhost

import (
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/internal/testutil"
)

const module = "github.com/rossoctl/context-guru"

// dispatchhost is a library package: a host (the proxy, the Cortex plugin) imports it, never the
// reverse. This test enforces that rule. It reads the full dependency list, so an indirect import
// is covered too.
func TestDispatchhostDoesNotImportAHost(t *testing.T) {
	out := testutil.GoListDeps(t, ".")
	deps := strings.Fields(out)
	if !contains(deps, module+"/dispatchhost") {
		t.Fatalf("go list did not list %s/dispatchhost; the guard would prove nothing:\n%s", module, out)
	}
	for _, pkg := range deps {
		if isHost(pkg) {
			t.Errorf("dispatchhost depends on host package %s; it must stay host-free", pkg)
		}
	}
}

func isHost(pkg string) bool {
	for _, host := range []string{"/proxy", "/proxyapp", "/cmd", "/adapters"} {
		root := module + host
		if pkg == root || strings.HasPrefix(pkg, root+"/") {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
