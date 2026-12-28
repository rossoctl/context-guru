package proxy

import (
	"context"
	"strings"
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

	// One Anthropic request and one OpenAI Responses request. The second is the shape where an
	// Optional hook (PrefixAsk) is nil. The test sets no thread resolver and no rate card on either,
	// so ThreadOf and RatesFor are nil on both.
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

	// The same for the host wiring inside Request (#1864): the proxy sets Tracker on every request, and the
	// check reports it when it is gone. The check above runs on a Request with a Body and a Provider
	// set, so a Request with only some fields set is the case it covers.
	in = h.modeInputOf(reqs["anthropic"], components.ModeSync)
	if in.Request.Tracker == nil {
		t.Fatal("the proxy's ModeInput has no Request.Tracker; want the handler's tracker")
	}
	in.Request.Tracker = nil
	if got := in.Check(); len(got) != 1 || !strings.HasPrefix(got[0], "Request.Tracker unset:") {
		t.Errorf("a ModeInput with no Request.Tracker reports %v; want one line starting %q", got, "Request.Tracker unset:")
	}
}
