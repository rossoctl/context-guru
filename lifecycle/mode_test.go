package lifecycle

import (
	"context"
	"testing"

	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/thread"
)

// TestModeInputOptsPinsTheHeadTTLChoice pins what the proxy's applyMode built before the order
// moved here: the account's own pair when the host gives no resolver, the resolver's pair when it
// gives one, and the resolver always reads the account's gate in bytes (HeadTTLMinBytes, or the old
// token field x 4).
func TestModeInputOptsPinsTheHeadTTLChoice(t *testing.T) {
	strategyPair := func(bool, int) (bool, int) { return true, 800 }
	tests := []struct {
		name         string
		cache        keepalive.Policy
		resolve      func(bool, int) (bool, int)
		wantOn       bool
		wantMinBytes int
		wantSeenOn   bool
		wantSeenGate int
	}{
		{name: "gate on, no resolver", cache: keepalive.Policy{HeadTTL1h: true, HeadTTLMinBytes: 4096},
			wantOn: true, wantMinBytes: 4096},
		{name: "gate off, no resolver", cache: keepalive.Policy{},
			wantOn: false, wantMinBytes: 0},
		{name: "deprecated token gate reads as bytes", cache: keepalive.Policy{HeadTTL1h: true, HeadTTLMinTokens: 100},
			wantOn: true, wantMinBytes: 100 * config.HeadTTLBytesPerToken},
		{name: "min bytes wins over tokens", cache: keepalive.Policy{HeadTTL1h: true, HeadTTLMinBytes: 7, HeadTTLMinTokens: 100},
			wantOn: true, wantMinBytes: 7},
		{name: "resolver turns the head on", cache: keepalive.Policy{HeadTTLMinBytes: 4096}, resolve: strategyPair,
			wantOn: true, wantMinBytes: 800, wantSeenOn: false, wantSeenGate: 4096},
		{name: "resolver sees the account's pair", cache: keepalive.Policy{HeadTTL1h: true, HeadTTLMinTokens: 3},
			resolve: func(bool, int) (bool, int) { return false, 0 }, wantOn: false, wantMinBytes: 0,
			wantSeenOn: true, wantSeenGate: 3 * config.HeadTTLBytesPerToken},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var seenOn bool
			var seenGate int
			in := ModeInput{Cache: tc.cache, Mode: components.ModeSync}
			if tc.resolve != nil {
				in.ResolveHeadTTL = func(on bool, gate int) (bool, int) {
					calls++
					seenOn, seenGate = on, gate
					return tc.resolve(on, gate)
				}
			}
			got := in.opts()
			if got.HeadTTL1h != tc.wantOn || got.HeadTTLMinBytes != tc.wantMinBytes {
				t.Errorf("head TTL = (%v, %d), want (%v, %d)", got.HeadTTL1h, got.HeadTTLMinBytes, tc.wantOn, tc.wantMinBytes)
			}
			if tc.resolve != nil {
				if calls != 1 {
					t.Fatalf("resolver called %d times, want 1", calls)
				}
				if seenOn != tc.wantSeenOn || seenGate != tc.wantSeenGate {
					t.Errorf("resolver saw (%v, %d), want (%v, %d)", seenOn, seenGate, tc.wantSeenOn, tc.wantSeenGate)
				}
			}
		})
	}
}

// TestModeInputOptsPinsEveryField pins the whole option build for each mode: the request's fields
// come from Request.Opts, and the mode fields come from the input, unchanged.
func TestModeInputOptsPinsEveryField(t *testing.T) {
	rates := components.TokenRates{Input: 1, Output: 2}
	ratesFor := func(string) components.TokenRates { return components.TokenRates{Input: 9} }
	threadOf := func(string) thread.Result { return thread.Result{ID: "t1"} }
	canSweep := func(session, thread string) bool { return session == "s" && thread == "th" }
	oneHourFirst := func(session, threadID, model string, toolsDeclared bool) bool { return toolsDeclared }
	for _, mode := range []components.Mode{"", components.ModeSync, components.ModeObserve} {
		for _, bypass := range []bool{false, true} {
			in := ModeInput{
				Request: Request{Provider: "anthropic", API: "messages", Body: []byte(`{}`), Session: "s", Tenant: "acct",
					Window: 200000, WindowExact: true, CompactionPoint: 150000, CompactionPointSource: "measured",
					CacheMode: "auto"},
				Bypass: bypass, SelfRates: rates, RatesFor: ratesFor, ThreadOf: threadOf, Mode: mode,
				Cache:          keepalive.Policy{HeadTTL1h: true, HeadTTLMinBytes: 1000},
				PrefixAsk:      fakePrefixAsker{},
				CanSweepAtPing: canSweep, OneHourFirst: oneHourFirst,
			}
			got := in.opts()
			want := ModeOpts(in.Request.Opts(), bypass, rates, ratesFor, threadOf, true, 1000, mode,
				fakePrefixAsker{}, canSweep, oneHourFirst)
			if got.Provider != want.Provider || got.API != want.API || string(got.Body) != string(want.Body) ||
				got.Session != want.Session || got.Tenant != want.Tenant || got.Window != want.Window ||
				got.WindowExact != want.WindowExact || got.CompactionPoint != want.CompactionPoint ||
				got.CompactionPointSource != want.CompactionPointSource || got.CacheMode != want.CacheMode ||
				got.Bypass != bypass || got.Mode != mode || got.SelfRates != rates ||
				!got.HeadTTL1h || got.HeadTTLMinBytes != 1000 {
				t.Errorf("mode %q bypass %v: opts differ from ModeOpts over Request.Opts: %+v", mode, bypass, got)
			}
			if got.RatesFor == nil || got.RatesFor("x").Input != 9 || got.ThreadOf == nil || got.ThreadOf("").ID != "t1" ||
				got.PrefixAsk == nil || got.CanSweepAtPing == nil || !got.CanSweepAtPing("s", "th") ||
				got.OneHourFirst == nil || !got.OneHourFirst("", "", "", true) {
				t.Errorf("mode %q bypass %v: a hook was not carried", mode, bypass)
			}
		}
	}
}

// TestApplyModeEmptyPipelineForwardsTheBody runs ApplyMode through apply.BodyOpts with no component:
// the body goes through unchanged, and the bypass flag shows in the trace.
func TestApplyModeEmptyPipelineForwardsTheBody(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	for _, bypass := range []bool{false, true} {
		in := ModeInput{
			Request: Request{Provider: "anthropic", Body: body, Session: "s", Tenant: "acct"},
			Bypass:  bypass, Mode: components.ModeSync,
		}
		res := ApplyMode(context.Background(), components.NewPipeline(nil, nil), newStore(), in)
		if res.Body == nil {
			t.Fatalf("bypass %v: nil body", bypass)
		}
		if string(res.Body) != string(body) {
			t.Errorf("bypass %v: body changed: %s", bypass, res.Body)
		}
		if res.Trace.Bypassed != bypass {
			t.Errorf("bypass %v: Trace.Bypassed = %v", bypass, res.Trace.Bypassed)
		}
	}
}
