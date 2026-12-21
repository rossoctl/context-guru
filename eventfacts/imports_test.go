package eventfacts

import (
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/internal/testutil"
)

const module = "github.com/rossoctl/context-guru"

// eventfacts is a dependency-light leaf, on purpose (this package's own doc comment): Cortex's
// lite/envoy/cpex build profiles link its plugin WITHOUT the Context Guru engine, and must not
// gain a modernc.org/sqlite dependency, or an engine-coupled dependency (accrec, tooldefer,
// apply, components, ...), through this package. Nothing else enforced that mechanically before
// this test: a new import here could silently widen every build profile that embeds eventfacts.
// It reads the full dependency list, so an indirect import is covered too.
func TestEventfactsStaysDependencyLight(t *testing.T) {
	out := testutil.GoListDeps(t, ".")
	deps := strings.Fields(out)
	if !contains(deps, module+"/eventfacts") {
		t.Fatalf("go list did not list %s/eventfacts; the guard would prove nothing:\n%s", module, out)
	}
	if contains(deps, "modernc.org/sqlite") {
		t.Errorf("eventfacts depends on modernc.org/sqlite; this package must stay buildable without the engine")
	}
	for _, pkg := range deps {
		if isEngineCoupled(pkg) {
			t.Errorf("eventfacts depends on engine-coupled package %s; it must stay a dependency-light leaf", pkg)
		}
	}
}

// isEngineCoupled matches the packages eventfacts' own doc comment names as off limits (accrec,
// tooldefer, apply, components), plus the hosts that already link the whole engine (the proxy,
// proxyapp, cmd, adapters) -- the same packages a widened eventfacts would drag into every build
// profile that embeds it.
func isEngineCoupled(pkg string) bool {
	for _, root := range []string{"/accrec", "/tooldefer", "/apply", "/components",
		"/proxy", "/proxyapp", "/cmd", "/adapters"} {
		full := module + root
		if pkg == full || strings.HasPrefix(pkg, full+"/") {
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
