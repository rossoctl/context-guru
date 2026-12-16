package credmask

import (
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/internal/testutil"
)

const module = "github.com/rossoctl/context-guru"

// credmask is a library package: a host (the proxy, the Cortex plugin) imports it, never the
// reverse. This test enforces that rule. It reads the full dependency list, so an indirect import
// is covered too.
func TestCredmaskDoesNotImportAHost(t *testing.T) {
	out := testutil.GoListDeps(t, ".")
	deps := strings.Fields(out)
	if !contains(deps, module+"/credmask") {
		t.Fatalf("go list did not list %s/credmask; the guard would prove nothing:\n%s", module, out)
	}
	for _, pkg := range deps {
		if isHost(pkg) {
			t.Errorf("credmask depends on host package %s; it must stay host-free", pkg)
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
