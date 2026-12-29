package accrec

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

func TestCallOpsBooksASpendWithCostLatencyAndPurpose(t *testing.T) {
	calls := []components.ModelCall{
		{ID: "call:r7:cache_aware_summarizer:x-1", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5",
			PromptTokens: 1_000_000, CompletionTokens: 2000, CacheRead: 500, CacheWrite: 300, CacheWrite1h: 100, LatencyMs: 4321.9,
			ParentRequestID: "r7", ParentThread: "th", Reason: components.ReasonInline},
		{ID: "call:r7:extract_llm:x-2", Component: "extract_llm", Model: "aws/claude-sonnet-5", PromptTokens: 10, CompletionTokens: 5,
			ParentRequestID: "r7", Reason: components.ReasonInline},
		{ID: "call:r7:summarize:x-3", Component: "summarize", Model: "aws/claude-sonnet-5"}, // billed nothing
	}
	ops, facts, _ := CallOps(calls, costTable(t), time.Now())
	if len(ops) != 2 {
		t.Fatalf("got %d ops, want 2 (the call that billed nothing makes none): %+v", len(ops), ops)
	}
	op := ops[0]
	if op.ID != calls[0].ID || op.Kind != accountant.KindSpend || op.Operator != accwire.Operator("cache_aware_summarizer") || op.ChangeID != "" {
		t.Errorf("op = %+v", op)
	}
	want := accountant.CallUsage{Usage: accountant.Usage{Input: 1_000_000, CacheRead: 500, CacheWrite: 300, CacheWrite1h: 100}, Output: 2000}
	if op.Call == nil || op.Call.Model != "aws/claude-sonnet-5" || op.Call.Usage != want {
		t.Errorf("call = %+v, want usage %+v", op.Call, want)
	}
	if op.Call.Detached || ops[1].Call.Detached {
		t.Error("an inline call must not be Detached")
	}
	cf, ok := facts.Calls[op.ID]
	if !ok {
		t.Fatalf("no call facts for %s: %+v", op.ID, facts.Calls)
	}
	if cf.Purpose != "summary" || cf.Component != "cache_aware_summarizer" {
		t.Errorf("facts = %+v", cf)
	}
	if cf.LatencyMs == nil || *cf.LatencyMs != 4321 {
		t.Errorf("latency = %v, want 4321", cf.LatencyMs)
	}
	// The cost is the accountant's shared call price (W6.10): accountant.CallCost of the same call.
	wantCost := accountant.CallCost(accountant.CallPriceInput{Call: *op.Call, At: time.Now()}, modelinfo.ChainRates(costTable(t))).Cost()
	if cf.Cost == nil || wantCost == nil || *cf.Cost != *wantCost || *cf.Cost <= 0 {
		t.Errorf("cost = %v, want %v (> 0)", cf.Cost, wantCost)
	}
	// The call facts name the call and its reason, so acct.ops[].call.id joins the call event (§6.15.2).
	if cf.ID != calls[0].ID || cf.Reason != components.ReasonInline {
		t.Errorf("facts id/reason = %q/%q, want %q/inline", cf.ID, cf.Reason, calls[0].ID)
	}
	if got := facts.Calls[ops[1].ID]; got.ID != calls[1].ID || got.Reason != components.ReasonInline {
		t.Errorf("inline facts id/reason = %q/%q", got.ID, got.Reason)
	}
	if facts.Calls[ops[1].ID].Purpose != "extract" {
		t.Errorf("extract purpose = %q", facts.Calls[ops[1].ID].Purpose)
	}
}

func TestCallOpsUnpricedModelHasNoCostAndMintsAMissingID(t *testing.T) {
	calls := []components.ModelCall{{Component: "mystery", Model: "no-such-model", PromptTokens: 5, ParentRequestID: "r9"}}
	ops, facts, parents := CallOps(calls, costTable(t), time.Time{})
	if len(ops) != 1 || ops[0].ID == "" {
		t.Fatalf("ops = %+v, want one op with an id", ops)
	}
	cf := facts.Calls[ops[0].ID]
	if cf.Cost != nil {
		t.Errorf("cost = %v, want absent for an unpriced model", *cf.Cost)
	}
	if cf.Purpose != "other" {
		t.Errorf("purpose = %q, want other", cf.Purpose)
	}
	// CallOps and its parents map agree on the id set, also for a minted id.
	if p, ok := parents[ops[0].ID]; !ok || p.RequestID != "r9" {
		t.Errorf("parents = %+v, want an entry for the minted id %s", parents, ops[0].ID)
	}
	if ops2, _, _ := CallOps(nil, nil, time.Time{}); len(ops2) != 0 {
		t.Errorf("no calls gave %d ops", len(ops2))
	}
}

// A spend is booked once. A committed keep-alive substitute is booked on the ping row it replaced, so CallOps
// makes no operation for it, and no facts. Its id stays in parents.
func TestCallOpsSkipsACallAnotherRecordBills(t *testing.T) {
	calls := []components.ModelCall{
		{ID: "billed", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 1000, CacheRead: 5000,
			ParentRequestID: "r1", ParentThread: "t", Reason: components.ReasonSubstitute, BilledElsewhere: true},
		{ID: "own", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 1000, CacheRead: 5000,
			ParentRequestID: "r1", Reason: components.ReasonInline}, // booked nowhere else
	}
	ops, facts, parents := CallOps(calls, costTable(t), time.Now())
	if len(ops) != 1 || ops[0].ID != "own" {
		t.Fatalf("ops = %+v, want only the call nobody else bills", ops)
	}
	if _, ok := facts.Calls["billed"]; ok || len(facts.Calls) != 1 {
		t.Errorf("facts = %+v, want facts for the booked call only", facts.Calls)
	}
	if p := parents["billed"]; p != (CallParent{RequestID: "r1", Thread: "t", Reason: "substitute"}) {
		t.Errorf("parents[billed] = %+v", p)
	}
}

func TestCallOpsLeavesLatencyOutWhenZero(t *testing.T) {
	_, facts, _ := CallOps([]components.ModelCall{{ID: "a", Component: "summarize", Model: "aws/claude-sonnet-5", PromptTokens: 5}}, costTable(t), time.Now())
	if facts.Calls["a"].LatencyMs != nil {
		t.Errorf("latency = %d, want absent for 0 (unknown)", *facts.Calls["a"].LatencyMs)
	}
}

// The 1-hour write is priced at its own rate, at the call's own size (accountant.CallCost), not in the
// stored-bill form of accountant.RequestCost. A cost the call states is not read: ModelCall.CostUSD is
// context-guru's own price, so it never wins over the accountant's (events.CallCostOf).
func TestCallOpsPricesWithCallCostAndIgnoresOwnCostUSD(t *testing.T) {
	c := components.ModelCall{ID: "x", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5",
		PromptTokens: 100, CacheWrite: 40_000, CacheWrite1h: 40_000, CompletionTokens: 50, CostUSD: 99, Reason: components.ReasonInline}
	ops, facts, _ := CallOps([]components.ModelCall{c}, costTable(t), time.Time{})
	if len(ops) != 1 || ops[0].Call.Usage.CostUSD != 0 {
		t.Fatalf("ops = %+v, want one op with no stated cost", ops)
	}
	want := accountant.CallCost(accountant.CallPriceInput{Call: *ops[0].Call}, modelinfo.ChainRates(costTable(t))).Cost()
	got := facts.Calls["x"].Cost
	if got == nil || want == nil || *got != *want || *got == 99 {
		t.Errorf("cost = %v, want %v", got, want)
	}
}

// A late call is counted once: it makes no spend operation, because its accountant.call event (LateCall) is
// its record. An inline call is a spend operation and no call event. So no host can count one call twice. A
// BilledElsewhere call is the one exception: it gets neither here, because the ping it replaced already
// carries both its cost and its one event (#1844).
func TestCallOpsAndLateCallSplitTheCalls(t *testing.T) {
	calls := []components.ModelCall{
		{ID: "inline", Component: "extract_llm", Model: "aws/claude-sonnet-5", PromptTokens: 10, Reason: components.ReasonInline},
		{ID: "none", Component: "extract_llm", Model: "aws/claude-sonnet-5", PromptTokens: 10},
		{ID: "deferred", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 10, Reason: components.ReasonDeferred},
		{ID: "retry", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 10, Reason: components.ReasonRetryAfterError},
		{ID: "substitute", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 10, Reason: components.ReasonSubstitute},
		{ID: "billed", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 10, Reason: components.ReasonSubstitute, BilledElsewhere: true},
		{ID: "failed", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", Reason: components.ReasonDeferred, Status: 400},
	}
	ops, facts, parents := CallOps(calls, costTable(t), time.Now())
	booked := map[string]bool{}
	for _, op := range ops {
		booked[op.ID] = true
	}
	for _, c := range calls {
		_, isEvent := LateCall(c, LateCallIn{Pricer: costTable(t)})
		if booked[c.ID] && isEvent {
			t.Errorf("%s: both a spend operation and a call event", c.ID)
		}
		if !booked[c.ID] && !isEvent && !c.BilledElsewhere {
			t.Errorf("%s: neither a spend operation nor a call event", c.ID)
		}
		if c.BilledElsewhere && (booked[c.ID] || isEvent) {
			t.Errorf("%s: a billed-elsewhere call got a spend or an event here", c.ID)
		}
		if _, ok := parents[c.ID]; !ok {
			t.Errorf("%s: no parents entry", c.ID)
		}
	}
	if !booked["inline"] || !booked["none"] || len(ops) != 2 || len(facts.Calls) != 2 {
		t.Errorf("ops = %v, want inline and none only", booked)
	}
}
