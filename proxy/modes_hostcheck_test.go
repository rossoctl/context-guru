package proxy

import (
	"context"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dash"
)

// TestProxyWiresEveryRequiredHostInputHook is the proof that the proxy as shipped gets no
// hostcheck WARN for the inputs it builds for lifecycle.ApplyMode and keepalive.CanSweepAtPing
// (#1850). It runs Check on the real inputs, not on the process-wide WARN: that WARN fires once, so a
// run that came after another test would pass without looking at anything.
func TestProxyWiresEveryRequiredHostInputHook(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	h, _ := dashHandler(t, up.URL, dash.Options{})
	defer h.Close()

	// One request on each provider, and one with no thread resolver, no rate card and no incoming
	// client: the shapes where an Optional hook (PrefixAsk, ThreadOf, RatesFor) is nil.
	reqs := map[string]*reqInfo{
		"anthropic": {ctx: context.Background(), provider: bschemas.Anthropic, body: threadBody("hi"), tn: h.static.Load()},
		"openai": {ctx: context.Background(), provider: bschemas.OpenAI, api: "responses", body: threadBody("hi"),
			tn: h.static.Load()},
	}
	for name, r := range reqs {
		for _, mode := range []components.Mode{components.ModeSync, ""} {
			if got := h.modeInputOf(r, mode).Check(); len(got) != 0 {
				t.Errorf("%s, mode %q: the proxy's ModeInput reports %v; want none", name, mode, got)
			}
		}
		if got := h.keeper.sweepAtPingInput(r.tn, "s", "t", r.provider).Check(); len(got) != 0 {
			t.Errorf("%s: the proxy's SweepAtPingInput reports %v; want none", name, got)
		}
	}

	// A negative control: the same check does flag a hook the proxy forgets.
	in := h.modeInputOf(reqs["anthropic"], components.ModeSync)
	in.OneHourFirst = nil
	if got := in.Check(); len(got) != 1 {
		t.Errorf("a ModeInput with no OneHourFirst reports %v; want one line", got)
	}
}
