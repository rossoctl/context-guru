package lifecycle

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/modes"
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

// pinModel is a components.Model for the identity checks below.
type pinModel struct{ name string }

func (*pinModel) Complete(context.Context, string) (string, error) { return "", nil }

// TestModeInputOptsPinsEveryField pins the whole option build, for each mode and each bypass value,
// against an apply.Opts written out by hand. The function fields are checked by behavior and then
// set to nil on both sides, so the struct compare covers every other field. A field added to
// apply.Opts that opts() sets differently fails here until someone pins it.
func TestModeInputOptsPinsEveryField(t *testing.T) {
	rates := components.TokenRates{Input: 1, Output: 2}
	ratesFor := func(string) components.TokenRates { return components.TokenRates{Input: 9} }
	threadOf := func(string) thread.Result { return thread.Result{ID: "t1"} }
	canSweep := func(session, thread string) bool { return session == "s" && thread == "th" }
	oneHourFirst := func(session, threadID, model string, toolsDeclared bool) bool { return toolsDeclared }
	incoming, static := &pinModel{"incoming"}, &pinModel{"static"}
	client := agent.Client{Label: "claude-code", SDK: "anthropic", Name: "claude-code", Entrypoint: "cli",
		SessionID: "cs", AgentID: "a1", AgentIDHeader: "x-agent", Compaction: true, ParentID: "p", Version: "2.1"}
	models := components.ModelSpec{Incoming: incoming, Static: static}
	tracker := modes.NewTracker(8)
	body := []byte(`{"model":"m"}`)
	for _, mode := range []components.Mode{"", components.ModeSync, components.ModeObserve} {
		for _, bypass := range []bool{false, true} {
			in := ModeInput{
				Request: Request{Provider: "anthropic", API: "messages", Body: body, Session: "s", Tenant: "acct",
					Client: client, Models: models, Window: 200000, WindowExact: true,
					CompactionPoint: 150000, CompactionPointSource: "measured",
					CompactionPointKind: compactionpoint.KindFractional, CacheMode: "auto", Tracker: tracker},
				Bypass: bypass, SelfRates: rates, RatesFor: ratesFor, ThreadOf: threadOf, Mode: mode,
				Cache:          keepalive.Policy{HeadTTL1h: true, HeadTTLMinBytes: 1000},
				PrefixAsk:      fakePrefixAsker{},
				CanSweepAtPing: canSweep, OneHourFirst: oneHourFirst,
			}
			want := apply.Opts{
				Provider: "anthropic", Body: body, API: "messages", Session: "s", Tenant: "acct", Bypass: bypass,
				Client: client, Models: models, Window: 200000, WindowExact: true,
				CompactionPoint: 150000, CompactionPointSource: "measured",
				CompactionPointKind: compactionpoint.KindFractional, CacheMode: "auto",
				SelfRates: rates, Mode: mode, HeadTTL1h: true, HeadTTLMinBytes: 1000,
				PrefixAsk: fakePrefixAsker{}, Tracker: tracker,
			}
			got := in.opts()
			name := fmt.Sprintf("mode %q bypass %v", mode, bypass)
			if got.RatesFor == nil || got.RatesFor("x").Input != 9 {
				t.Errorf("%s: RatesFor not carried", name)
			}
			if got.ThreadOf == nil || got.ThreadOf("").ID != "t1" {
				t.Errorf("%s: ThreadOf not carried", name)
			}
			if got.CanSweepAtPing == nil || !got.CanSweepAtPing("s", "th") || got.CanSweepAtPing("s", "x") {
				t.Errorf("%s: CanSweepAtPing not carried", name)
			}
			if got.OneHourFirst == nil || !got.OneHourFirst("", "", "", true) || got.OneHourFirst("", "", "", false) {
				t.Errorf("%s: OneHourFirst not carried", name)
			}
			got.RatesFor, got.ThreadOf, got.CanSweepAtPing, got.OneHourFirst = nil, nil, nil, nil
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: opts differ from the pinned value\n got: %+v\nwant: %+v", name, got, want)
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
