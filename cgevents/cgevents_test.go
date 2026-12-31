package cgevents_test

import (
	"context"
	"regexp"
	"strings"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cachecause"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/tooldefer"
)

// enumValuePattern is events/extra.go's own shape for a Names.Enums value
// (docs/events/events.md §6.12.4): every normalized value this package produces must match it, or
// events.Names.validate refuses the whole allowlist at startup.
var enumValuePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func TestKASkipReasonValuesIsCompleteAndShaped(t *testing.T) {
	want := []string{
		keepalive.ReasonNotOptedIn, keepalive.ReasonTooLarge, keepalive.ReasonExpired,
		keepalive.ReasonOverBudget, keepalive.ReasonNotWorth, keepalive.ReasonUnsupported,
		keepalive.ReasonPingsUsed, keepalive.ReasonStopped, keepalive.ReasonBelowLimits,
		keepalive.ReasonDone, keepalive.ReasonNoEntry, keepalive.ReasonUnavailable,
	}
	if len(cgevents.KASkipReasonValues) != len(want) {
		t.Fatalf("KASkipReasonValues has %d values, want %d (one per keepalive.Reason* const)",
			len(cgevents.KASkipReasonValues), len(want))
	}
	seen := map[string]bool{}
	for _, v := range cgevents.KASkipReasonValues {
		if !enumValuePattern.MatchString(v) {
			t.Errorf("KASkipReasonValues has %q, which does not match the enum-value shape %s", v, enumValuePattern)
		}
		if seen[v] {
			t.Errorf("KASkipReasonValues has %q more than once", v)
		}
		seen[v] = true
	}
}

// TestKAStrategyValuesIsCompleteAndShaped is TestKASkipReasonValuesIsCompleteAndShaped's own
// pattern, for the other enum FillKeeperFacts fills (context-guru#1909): every
// config.StrategyNames() entry must have a reformatted value in KAStrategyValues, and every
// value in the list -- the reformatted strategy names and "manual" -- must match the enum-value
// shape (a config strategy name is written with digits and hyphens, which that shape rejects
// outright). The reverse transform below (strip "strategy_", "_" back to "-") is independent of
// cgevents' own kaStrategyEnumValue, a second check that the two sides agree, not a call into it
// (this is a black-box _test package; the function is unexported).
func TestKAStrategyValuesIsCompleteAndShaped(t *testing.T) {
	names := config.StrategyNames()
	if len(cgevents.KAStrategyValues) != len(names)+1 {
		t.Fatalf("KAStrategyValues has %d values, want %d (one per config.StrategyNames() entry, plus \"manual\")",
			len(cgevents.KAStrategyValues), len(names)+1)
	}
	wantName := map[string]bool{}
	for _, n := range names {
		wantName[n] = true
	}
	seen := map[string]bool{}
	sawManual := false
	for _, v := range cgevents.KAStrategyValues {
		if !enumValuePattern.MatchString(v) {
			t.Errorf("KAStrategyValues has %q, which does not match the enum-value shape %s", v, enumValuePattern)
		}
		if seen[v] {
			t.Errorf("KAStrategyValues has %q more than once", v)
		}
		seen[v] = true
		if v == "manual" {
			sawManual = true
			continue
		}
		raw := strings.ReplaceAll(strings.TrimPrefix(v, "strategy_"), "_", "-")
		if !wantName[raw] {
			t.Errorf("KAStrategyValues has %q, which does not reverse to a config.StrategyNames() entry (got %q)", v, raw)
		}
	}
	if !sawManual {
		t.Error(`KAStrategyValues is missing "manual", the one literal value this engine itself produces for a user-pressed ping`)
	}
}

func TestComponentFactsForDedupsWithinOneRun(t *testing.T) {
	comps := []components.Report{
		{Component: "a", TokensBefore: 100, TokensAfter: 40, CacheKeys: []string{"k1", "k2"}, DurationMs: 5},
		// b saves from the SAME key "k1" a also stashed: half its own 2 keys are new, so its own
		// saved tokens are credited at 1/2 (dedupSaved's own formula), not double-counted in full.
		{Component: "b", TokensBefore: 60, TokensAfter: 40, CacheKeys: []string{"k1", "k3"}},
		// c is Discarded: a writeback follow-up, not a fresh run, so it contributes nothing and
		// produces no second ComponentFact for the same act.
		{Component: "a", TokensBefore: 10, TokensAfter: 0, Discarded: 10},
	}
	gross, unique, facts := cgevents.ComponentFactsFor(comps)
	if len(facts) != 2 {
		t.Fatalf("got %d facts, want 2 (the Discarded report must be skipped)", len(facts))
	}
	if gross != 80 {
		t.Errorf("gross = %d, want 80 (60 from a, 20 from b)", gross)
	}
	// a: no prior keys seen, saved=60, 2/2 new -> 60. b: saved=20, 1/2 new (k3 only) -> 10.
	if unique != 70 {
		t.Errorf("unique = %d, want 70 (60 + 10)", unique)
	}
	if facts[0].Name != "a" || facts[0].Action != "acted" {
		t.Errorf("facts[0] = %+v, want Name=a Action=acted", facts[0])
	}
	if facts[0].First == nil || !*facts[0].First {
		t.Errorf("facts[0].First = %v, want true (Replays == 0)", facts[0].First)
	}
}

const sweepComponentNameForTest = "extract_llm_sweep"

func TestSweepFactsForFiltersBySweepComponent(t *testing.T) {
	comps := []components.Report{
		// extract_llm (a different component) emits the SAME event names; must not be counted.
		{Component: "extract_llm", Events: map[string]int{"reapplied_same_session": 9}},
		{Component: sweepComponentNameForTest, Events: map[string]int{
			"sweep_applied_cold": 2, "sweep_applied_warm": 1, "sweep_false_ref": 1, "sweep_false_ref_warm": 1,
			"sweep_apply_dropped_referenced_later": 5,
			"reapplied_same_session":               3, "sweep_warm_gate_accept": 1, "sweep_warm_rewrite_tokens": 40,
		}},
	}
	sf := cgevents.SweepFactsFor(comps)
	if sf == nil {
		t.Fatal("SweepFactsFor returned nil, want a real SweepFacts")
	}
	// ReferencedLater reads sweep_false_ref (a SWEPT item later referenced, the post-apply
	// signal). FalseRef/FalseRefWarm stay 0: sweep_apply_dropped_referenced_later (5, present in
	// the fixture above) counts recheck REFUSALS -- candidates never swept at all -- not swept
	// items whose later reference was false, so it must not feed FalseRef; see SweepFactsFor's own
	// doc comment for why no counter here means "swept items whose later reference was false".
	if sf.AppliedCold != 2 || sf.AppliedWarm != 1 || sf.ReferencedLater != 1 || sf.FalseRef != 0 || sf.FalseRefWarm != 0 {
		t.Errorf("counts = %+v, want AppliedCold=2 AppliedWarm=1 ReferencedLater=1 FalseRef=0 FalseRefWarm=0", sf)
	}
	if sf.Reapplied != 3 {
		t.Errorf("Reapplied = %d, want 3 (extract_llm's 9 must not be folded in)", sf.Reapplied)
	}
	if sf.WarmGate != "accept" {
		t.Errorf("WarmGate = %q, want accept", sf.WarmGate)
	}
	if sf.WarmRewriteTokens == nil || *sf.WarmRewriteTokens != 40 {
		t.Errorf("WarmRewriteTokens = %v, want 40", sf.WarmRewriteTokens)
	}
}

func TestSweepFactsForNilWhenSweepDidNotRun(t *testing.T) {
	comps := []components.Report{{Component: "extract_llm", Events: map[string]int{"reapplied_same_session": 1}}}
	if sf := cgevents.SweepFactsFor(comps); sf != nil {
		t.Errorf("SweepFactsFor = %+v, want nil: the sweep did not run this request", sf)
	}
}

func TestExpandFactsForNilWhenNoExpandCalls(t *testing.T) {
	if x := cgevents.ExpandFactsFor(0, 0, 0, 0, false); x != nil {
		t.Errorf("ExpandFactsFor = %+v, want nil: no expand was possible", x)
	}
}

func TestExpandFactsForTotalsAndSweepOrigin(t *testing.T) {
	x := cgevents.ExpandFactsFor(5, 500, 3, 300, true)
	if x == nil {
		t.Fatal("ExpandFactsFor returned nil, want a real ExpandFacts")
	}
	if x.Calls != 5 || x.Tokens != 500 {
		t.Errorf("Calls/Tokens = %d/%d, want 5/500 (the whole request's totals)", x.Calls, x.Tokens)
	}
	if x.Mismatches != nil {
		t.Errorf("Mismatches = %v, want nil: this engine never checks the restored hash", x.Mismatches)
	}
	if len(x.ByOrigin) != 1 {
		t.Fatalf("ByOrigin = %+v, want exactly one entry (sweep)", x.ByOrigin)
	}
	o := x.ByOrigin[0]
	wantOrigin := accwire.Operator(sweepComponentNameForTest)
	if o.Origin != wantOrigin || o.Calls != 3 || o.Tokens != 300 || !o.First {
		t.Errorf("ByOrigin[0] = %+v, want {%s 3 300 true}", o, wantOrigin)
	}
}

// TestExpandFactsForSweepOriginIsAllowlisted encodes a real ExpandFacts through the accountant
// events emitter with this host's own Names() (the same allowlist proxyapp/eventsexport.go wires
// in), so the "sweep" origin's wire value is pinned against the encoder, not just the struct
// ExpandFactsFor returns. A bare "sweep" is not in Names.Operators and would silently read
// "other" on the wire -- exactly the bug a struct-only assertion cannot catch.
func TestExpandFactsForSweepOriginIsAllowlisted(t *testing.T) {
	x := cgevents.ExpandFactsFor(1, 10, 1, 10, true)
	wantOrigin := accwire.Operator(sweepComponentNameForTest)
	if x.ByOrigin[0].Origin != wantOrigin {
		t.Fatalf("ByOrigin[0].Origin = %q, want %q", x.ByOrigin[0].Origin, wantOrigin)
	}
	names := cgevents.Names()
	found := false
	for _, op := range names.Operators {
		if op == wantOrigin {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("%q is not in Names().Operators, so the encoder would coerce it to \"other\"", wantOrigin)
	}
}

func TestExpandFactsForNoByOriginWhenNoSweepExpand(t *testing.T) {
	x := cgevents.ExpandFactsFor(2, 200, 0, 0, false)
	if x == nil {
		t.Fatal("ExpandFactsFor returned nil, want a real ExpandFacts")
	}
	if len(x.ByOrigin) != 0 {
		t.Errorf("ByOrigin = %+v, want empty: every expand this request restored a non-sweep marker", x.ByOrigin)
	}
}

func TestExpandAccumulatorNilSafe(t *testing.T) {
	var a *cgevents.ExpandAccumulator
	a.NoteExpand(10)                                            // must not panic
	a.NoteSweepExpand(10, offload.SweepExpandNote{Sweep: true}) // must not panic
	if a.Calls() != 0 || a.Tokens() != 0 || a.SweepCalls() != 0 || a.SweepTokens() != 0 || a.SweepFalseExpands() != 0 {
		t.Errorf("a nil *ExpandAccumulator's accessors must all read 0")
	}
	if f := a.Facts(); f != nil {
		t.Errorf("Facts() = %+v, want nil on a nil *ExpandAccumulator", f)
	}
}

func TestExpandAccumulatorAccumulatesAndBuildsFacts(t *testing.T) {
	a := &cgevents.ExpandAccumulator{}
	// A sweep-origin expand calls both NoteExpand and NoteSweepExpand together for the same
	// marker (inband/loop.go's own pairing); a non-sweep expand calls only NoteExpand. A
	// non-sweep NoteSweepExpand call (Sweep: false) must not count toward the sweep totals.
	a.NoteExpand(100)
	a.NoteSweepExpand(100, offload.SweepExpandNote{Sweep: true, First: true})
	a.NoteExpand(100)
	a.NoteSweepExpand(100, offload.SweepExpandNote{Sweep: true, First: false})
	a.NoteExpand(50)
	a.NoteSweepExpand(50, offload.SweepExpandNote{Sweep: false})

	if a.Calls() != 3 || a.Tokens() != 250 {
		t.Errorf("Calls/Tokens = %d/%d, want 3/250", a.Calls(), a.Tokens())
	}
	if a.SweepCalls() != 2 || a.SweepTokens() != 200 {
		t.Errorf("SweepCalls/SweepTokens = %d/%d, want 2/200", a.SweepCalls(), a.SweepTokens())
	}
	if a.SweepFalseExpands() != 1 {
		t.Errorf("SweepFalseExpands = %d, want 1 (one of the two sweep calls was a first expand)", a.SweepFalseExpands())
	}

	x := a.Facts()
	if x == nil {
		t.Fatal("Facts() returned nil, want a real ExpandFacts")
	}
	if x.Calls != 3 || x.Tokens != 250 {
		t.Errorf("Facts().Calls/Tokens = %d/%d, want 3/250", x.Calls, x.Tokens)
	}
	wantOrigin := accwire.Operator(sweepComponentNameForTest)
	if len(x.ByOrigin) != 1 || x.ByOrigin[0].Origin != wantOrigin || x.ByOrigin[0].Calls != 2 ||
		x.ByOrigin[0].Tokens != 200 || !x.ByOrigin[0].First {
		t.Errorf("ByOrigin = %+v, want one entry {%s 2 200 true}", x.ByOrigin, wantOrigin)
	}
}

func TestExpandAccumulatorFactsNilWhenNoCalls(t *testing.T) {
	a := &cgevents.ExpandAccumulator{}
	if f := a.Facts(); f != nil {
		t.Errorf("Facts() = %+v, want nil: no expand call was ever noted", f)
	}
}

func TestDeferFactsForRealOutcome(t *testing.T) {
	di := &tooldefer.Info{Outcome: tooldefer.Outcome{
		ListTokens:     120,
		Loads:          []string{"grep", "read"},
		Direct:         []string{"bash"},
		ClientDisabled: tooldefer.ReasonBreak,
		Why:            "probe_fail",
	}}
	df := cgevents.DeferFactsFor(di)
	if df == nil {
		t.Fatal("DeferFactsFor returned nil, want a real DeferFacts")
	}
	if df.ListTokens != 120 || df.Loads != 2 || df.DirectCalls != 1 {
		t.Errorf("counts = %+v, want ListTokens=120 Loads=2 DirectCalls=1", df)
	}
	if df.ClientSearchDisabled != tooldefer.ReasonBreak {
		t.Errorf("ClientSearchDisabled = %q, want %q", df.ClientSearchDisabled, tooldefer.ReasonBreak)
	}
	if df.Probe != "fail" {
		t.Errorf("Probe = %q, want fail", df.Probe)
	}
}

func TestDeferFactsForNilWhenDeferralDidNotRun(t *testing.T) {
	if df := cgevents.DeferFactsFor(nil); df != nil {
		t.Errorf("DeferFactsFor = %+v, want nil: deferral made no decision on this request", df)
	}
}

func TestAddResponseFacts(t *testing.T) {
	di := &tooldefer.Info{Outcome: tooldefer.Outcome{ListTokens: 10}}
	df := cgevents.DeferFactsFor(di)
	cgevents.AddResponseFacts(df, tooldefer.Request{WrongGuesses: 2, Searches: 3, DroppedSearches: 1})
	if df.WrongGuesses != 2 || df.Searches != 3 || df.DroppedSearches != 1 {
		t.Errorf("df = %+v, want WrongGuesses=2 Searches=3 DroppedSearches=1", df)
	}
	// Nil-safe: a request whose deferral never ran (df nil) must not panic.
	cgevents.AddResponseFacts(nil, tooldefer.Request{WrongGuesses: 1})
}

// TestApplied pins Applied's contract for the three cases that matter on this engine: a plain
// enforce run, observe mode (never applied), and a bypass or a Declined rebuild (never applied
// even though neither is the "shadow write" case Cortex's own version of this function had to
// guard against -- see Applied's own doc comment on why this engine has no such second case).
func TestApplied(t *testing.T) {
	cases := []struct {
		name    string
		observe bool
		trace   apply.Trace
		want    bool
	}{
		{"enforced, nothing unusual", false, apply.Trace{}, true},
		{"observe mode", true, apply.Trace{}, false},
		{"bypassed", false, apply.Trace{Bypassed: true}, false},
		{"declined rebuild", false, apply.Trace{Declined: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := cgevents.Applied(c.observe, c.trace); got != c.want {
				t.Errorf("Applied(%v, %+v) = %v, want %v", c.observe, c.trace, got, c.want)
			}
		})
	}
}

// TestSetContextWindow covers the three cases model.context_window/.context_window_exact
// (accountant/events §6.3) must tell apart: a known exact window (the catalogue), a known
// estimated window (a guess), and an unknown window (0), which must leave both fields absent
// (nil), matching Cortex's own gate in routeHostFields (window > 0).
func TestSetContextWindow(t *testing.T) {
	cases := []struct {
		name       string
		window     int
		exact      bool
		wantWindow *int
		wantExact  *bool
	}{
		{"known exact window", 200000, true, intPtr(200000), boolPtr(true)},
		{"known estimated window", 128000, false, intPtr(128000), boolPtr(false)},
		{"unknown window", 0, false, nil, nil},
		{"negative window treated as unknown", -1, true, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			route := events.RouteFacts{}
			cgevents.SetContextWindow(&route, c.window, c.exact)
			if (route.ContextWindow == nil) != (c.wantWindow == nil) ||
				(route.ContextWindow != nil && *route.ContextWindow != *c.wantWindow) {
				t.Errorf("ContextWindow = %v, want %v", derefInt(route.ContextWindow), derefInt(c.wantWindow))
			}
			if (route.ContextWindowExact == nil) != (c.wantExact == nil) ||
				(route.ContextWindowExact != nil && *route.ContextWindowExact != *c.wantExact) {
				t.Errorf("ContextWindowExact = %v, want %v", derefBool(route.ContextWindowExact), derefBool(c.wantExact))
			}
		})
	}
}

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

func derefInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func derefBool(p *bool) any {
	if p == nil {
		return nil
	}
	return *p
}

// TestFallbackReason pins that this engine's OWN Declined cause reads as "count_changed", not
// Cortex's "other": see FallbackReason's own doc comment on why there is exactly one real cause
// of Trace.Declined in this engine's apply.go, unlike Cortex's call site.
func TestFallbackReason(t *testing.T) {
	cases := []struct {
		name  string
		trace apply.Trace
		want  string
	}{
		{"bypassed", apply.Trace{Bypassed: true}, "bypassed"},
		{"declined", apply.Trace{Declined: true}, "count_changed"},
		{"neither (unknown fallback)", apply.Trace{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := cgevents.FallbackReason(c.trace); got != c.want {
				t.Errorf("FallbackReason(%+v) = %q, want %q", c.trace, got, c.want)
			}
		})
	}
}

// TestBuildEngineFactsDeclinedAlwaysReportsFallback pins buildCGEngineFacts's / BuildEngineFacts's
// side of the review finding Cortex's own PR #2549 fixed: Trace.Changed can be true on a Declined
// rebuild (envelope-only fixes land independently of whether the rebuild itself succeeded), so
// Applied must still read false and FallbackReason must still read a real value.
func TestBuildEngineFactsDeclinedAlwaysReportsFallback(t *testing.T) {
	trace := apply.Trace{Declined: true}
	cg := cgevents.BuildEngineFacts(false, trace, "ultrahigh", 0, "")
	if cg.Applied {
		t.Error("cg.Applied = true on a Declined rebuild, want false")
	}
	if cg.FallbackReason != "count_changed" {
		t.Errorf("cg.FallbackReason = %q, want %q", cg.FallbackReason, "count_changed")
	}
	if cg.Mode != "enforce" {
		t.Errorf("cg.Mode = %q, want enforce", cg.Mode)
	}
}

func TestNames(t *testing.T) {
	names := cgevents.Names()
	if len(names.Components) == 0 {
		t.Error("Names().Components is empty, want the engine's registered components")
	}
	if len(names.Presets) == 0 {
		t.Error("Names().Presets is empty, want the engine's preset registry")
	}
	for _, key := range []string{"cg.sweep.warm_gate", "cg.defer.client_search_disabled", "cg.defer.probe", "cg.ka.strategy", "cg.ka.skip_reason", "cache.host_miss_reason"} {
		if len(names.Enums[key]) == 0 {
			t.Errorf("Names().Enums[%q] is empty", key)
		}
	}
	found := false
	for _, op := range names.Operators {
		if op == "keeper" {
			found = true
		}
	}
	if !found {
		t.Error(`Names().Operators does not contain the bare "keeper" operator`)
	}
}

// Every reason a model call can carry is declared, so call.reason and acct.ops[].call.reason never read
// "other" for one of this engine's own values. The built-in keepalive is the module's own, not declared here.
func TestNamesDeclaresTheCallReasons(t *testing.T) {
	got := cgevents.Names().Enums["call.reason"]
	want := []string{components.ReasonInline, components.ReasonDeferred, components.ReasonRetryAfterError, components.ReasonSubstitute}
	if len(got) != len(want) {
		t.Fatalf("call.reason = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("call.reason[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	for _, v := range got {
		if v == events.ReasonKeepAlive {
			t.Errorf("call.reason declares the built-in %q", v)
		}
	}
}

// Issue #1912: cache.host_miss_reason must list exactly the 4 miss labels the proxy may send.
// "hit" is not a miss, so it is never in this list -- proxy/dashcapture.go sends no attribute at
// all on a hit.
func TestNamesDeclaresCacheHostMissReason(t *testing.T) {
	got := cgevents.Names().Enums["cache.host_miss_reason"]
	want := []string{cachecause.CacheColdStart, cachecause.CacheTTLExpiry, cachecause.CachePrefixChange, cachecause.CacheUnknown}
	if len(got) != len(want) {
		t.Fatalf("cache.host_miss_reason = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("cache.host_miss_reason[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	for _, v := range got {
		if v == cachecause.CacheHit {
			t.Errorf("cache.host_miss_reason declares %q, a hit is not a miss", v)
		}
		if !enumValuePattern.MatchString(v) {
			t.Errorf("cache.host_miss_reason value %q does not match the enum shape", v)
		}
	}
}

func intp(n int) *int { return &n }

// TestSummaryFactsForNilWhenSummarizerDidNotRun: the component is absent from cg.components
// entirely, so cg.summary.* must not apply (context-guru#1910).
func TestSummaryFactsForNilWhenSummarizerDidNotRun(t *testing.T) {
	comps := []components.Report{{Component: "extract_llm"}}
	if sf := cgevents.SummaryFactsFor(comps); sf != nil {
		t.Errorf("SummaryFactsFor = %+v, want nil: the summarizer did not run this request", sf)
	}
}

// TestSummaryFactsForNilWhenGateNeverEvaluated: the component ran (it is in cg.components) but
// never reached its own size gate this turn (a reuse, or a decline before the gate) -- GateBasis
// stays "", and GateBasis/GateTokens are required whenever cg.summary.* is present at all, so the
// whole group must be absent rather than filled with zeros.
func TestSummaryFactsForNilWhenGateNeverEvaluated(t *testing.T) {
	comps := []components.Report{{Component: "cache_aware_summarizer", Skipped: true}}
	if sf := cgevents.SummaryFactsFor(comps); sf != nil {
		t.Errorf("SummaryFactsFor = %+v, want nil: the gate was never evaluated this turn", sf)
	}
}

// TestSummaryFactsForFillsGateBasisAndTokens covers cg.summary.gate_basis/.gate_tokens.
func TestSummaryFactsForFillsGateBasisAndTokens(t *testing.T) {
	comps := []components.Report{{
		Component: "cache_aware_summarizer", SummaryGateBasis: "thread", SummaryGateTokens: 123456,
	}}
	sf := cgevents.SummaryFactsFor(comps)
	if sf == nil {
		t.Fatal("SummaryFactsFor returned nil, want a real SummaryFacts")
	}
	if sf.GateBasis != "thread" || sf.GateTokens != 123456 {
		t.Errorf("GateBasis=%q GateTokens=%d, want thread/123456", sf.GateBasis, sf.GateTokens)
	}
	if sf.ReserveWritten != nil || sf.ReserveUsed != nil || sf.ReserveAgeS != nil {
		t.Errorf("reserve fields = %+v, want all nil: no reserve applies", sf)
	}
}

// TestSummaryFactsForFillsReserveWritten covers cg.summary.reserve_written.
func TestSummaryFactsForFillsReserveWritten(t *testing.T) {
	comps := []components.Report{{
		Component: "cache_aware_summarizer", SummaryGateBasis: "thread", SummaryGateTokens: 1000,
		SummaryReserveWritten: intp(250),
	}}
	sf := cgevents.SummaryFactsFor(comps)
	if sf == nil || sf.ReserveWritten == nil || *sf.ReserveWritten != 250 {
		t.Errorf("SummaryFactsFor = %+v, want ReserveWritten=250", sf)
	}
}

// TestSummaryFactsForFillsReserveUsed covers cg.summary.reserve_used.
func TestSummaryFactsForFillsReserveUsed(t *testing.T) {
	comps := []components.Report{{
		Component: "cache_aware_summarizer", SummaryGateBasis: "thread", SummaryGateTokens: 1000,
		SummaryReserveWritten: intp(250), SummaryReserveUsed: intp(250),
	}}
	sf := cgevents.SummaryFactsFor(comps)
	if sf == nil || sf.ReserveUsed == nil || *sf.ReserveUsed != 250 {
		t.Errorf("SummaryFactsFor = %+v, want ReserveUsed=250", sf)
	}
}

// TestSummaryFactsForFillsReserveAgeS covers cg.summary.reserve_age_s.
func TestSummaryFactsForFillsReserveAgeS(t *testing.T) {
	comps := []components.Report{{
		Component: "cache_aware_summarizer", SummaryGateBasis: "thread", SummaryGateTokens: 1000,
		SummaryReserveWritten: intp(250), SummaryReserveAgeS: intp(42),
	}}
	sf := cgevents.SummaryFactsFor(comps)
	if sf == nil || sf.ReserveAgeS == nil || *sf.ReserveAgeS != 42 {
		t.Errorf("SummaryFactsFor = %+v, want ReserveAgeS=42", sf)
	}
}

func cgeMsg(role bschemas.ChatMessageRole, text string) bschemas.ChatMessage {
	m := bschemas.ChatMessage{Role: role}
	schema.SetMessageText(&m, text)
	return m
}

// TestSummaryFactsForEndToEndOnAColdGraduateTurn is the round-1 review's missing seam: a real
// cold turn through cache_aware_summarizer.Offload that graduates a pre_expiry reserve, then
// cgevents.SummaryFactsFor on the SAME Report it produced. Round 1 found that SummaryReserveUsed
// (booked only on this exact turn) was always paired with SummaryGateBasis == "" -- because the
// gate booking sat AFTER the tryReuse call that returns early on this turn -- so
// SummaryFactsFor dropped the whole group on the one turn reserve_used could ever appear on. The
// fix moved the gate booking above tryReuse; this test exercises the real path end to end rather
// than a synthetic Report, so a future regression on this seam fails here.
func TestSummaryFactsForEndToEndOnAColdGraduateTurn(t *testing.T) {
	comp, err := components.New("cache_aware_summarizer",
		[]byte("keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
			"trigger:\n  min_request_frac: 0\n  cache_state: pre_expiry\n"))
	if err != nil {
		t.Fatalf("components.New: %v", err)
	}
	s, ok := comp.(*offload.CacheAwareSummarizer)
	if !ok {
		t.Fatalf("got %T, want *offload.CacheAwareSummarizer", comp)
	}

	st := store.NewMemory(store.Options{MaxEntries: 400})
	session := "cge-e2e-cold"
	msgs := []bschemas.ChatMessage{
		cgeMsg(bschemas.ChatMessageRoleUser, "start the task"),     // head (keepFirst: 1)
		cgeMsg(bschemas.ChatMessageRoleAssistant, "working on it"), // covered
		cgeMsg(bschemas.ChatMessageRoleUser, "continue"),           // covered
		cgeMsg(bschemas.ChatMessageRoleAssistant, "done for now"),  // kept (keepLast: 1)
	}
	covered := msgs[1:3]
	summaryText := "<summary>explored the handler, 3 tests fail.</summary>"
	// Seed a reserve directly (SeedReservedCheckpointForTest's own purpose: a session with "a
	// pre_expiry reserve with a tail of known size" without driving a real model call through
	// Offload) rather than commissioning one, so this test needs no fake model.
	offload.SeedReservedCheckpointForTest(session, st, covered, summaryText)

	ctx := &components.Ctx{
		Ctx: context.Background(), Session: session, Store: st, MaxCachedIdx: -1,
		ColdCache: true, // phase: Cold, which graduates a pre_expiry reserve
	}
	req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), msgs...)}
	// Component is normally stamped by the pipeline that calls Offload, not by the component
	// itself (comp.Name() names it); this test calls Offload directly, so it stamps the Report
	// the same way, or SummaryFactsFor's own filter by name would never match it.
	rep := components.Report{Component: comp.Name()}
	if _, err := s.Offload(req, &rep, ctx); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if len(req.Input) == len(msgs) {
		t.Fatalf("precondition: the cold turn did not splice the reserve (gates: %v, events: %v)", rep.Gates, rep.Events)
	}

	sf := cgevents.SummaryFactsFor([]components.Report{rep})
	if sf == nil {
		t.Fatalf("SummaryFactsFor = nil, want a real SummaryFacts (Report: %+v)", rep)
	}
	if sf.GateBasis != "thread" {
		t.Errorf("GateBasis = %q, want thread", sf.GateBasis)
	}
	if sf.ReserveWritten == nil {
		t.Error("ReserveWritten is nil, want the reserve's size")
	}
	if sf.ReserveUsed == nil {
		t.Error("ReserveUsed is nil, want the reserve's size: this turn graduated it")
	}
}
