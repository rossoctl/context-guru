package cachecause

import (
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/internal/testutil"
)

// cachecause is a library package (issue #1398): the proxy, Cortex and the bifrost adapter could
// all call it, so it must never link a host. If it ever links proxy or dash, a host that only
// wants the cache-miss verdict links the whole proxy, or a host package, again.
func TestCacheCauseLinksNoHost(t *testing.T) {
	out := testutil.GoListDeps(t, ".")
	if !strings.Contains(out, "github.com/rossoctl/context-guru/models") {
		t.Fatalf("go list did not list models; the guard would prove nothing:\n%s", out)
	}
	for _, pkg := range strings.Fields(out) {
		for _, p := range []string{"proxy", "proxyapp", "tenant", "dash", "components/all"} {
			banned := "github.com/rossoctl/context-guru/" + p
			if pkg == banned || strings.HasPrefix(pkg, banned+"/") {
				t.Errorf("cachecause links %s; a host that only wants the verdict would link a host package", pkg)
			}
		}
	}
}
