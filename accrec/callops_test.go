package accrec

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
)

func TestCallOpsBooksASpendWithCostLatencyAndPurpose(t *testing.T) {
	calls := []components.ModelCall{
		{ID: "call:r7:cache_aware_summarizer:x-1", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5",
			PromptTokens: 1_000_000, CompletionTokens: 2000, CacheRead: 500, CacheWrite: 300, CacheWrite1h: 100, LatencyMs: 4321.9,
			ParentRequestID: "r7", ParentThread: "th", Reason: components.ReasonDeferred},
		{ID: "call:r7:extract_llm:x-2", Component: "extract_llm", Model: "aws/claude-sonnet-5", PromptTokens: 10, CompletionTokens: 5,
			ParentRequestID: "r7", Reason: components.ReasonInline},
		{ID: "call:r7:summarize:x-3", Component: "summarize", Model: "aws/claude-sonnet-5"}, // billed nothing
	}
	ops, facts := CallOps(calls, costTable(t), time.Now())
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
	if !op.Call.Detached {
		t.Error("a deferred call must be Detached")
	}
	if ops[1].Call.Detached {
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
	// The cost is the accountant's: the same figure as BuildCostFacts for these tokens.
	wantCost := BuildCostFacts(costTable(t), "aws/claude-sonnet-5", time.Now(), want.Usage, 2000)
	if cf.Cost == nil || wantCost.Amount == nil || *cf.Cost != *wantCost.Amount || *cf.Cost <= 0 {
		t.Errorf("cost = %v, want %v (> 0)", cf.Cost, wantCost.Amount)
	}
	if facts.Calls[ops[1].ID].Purpose != "extract" {
		t.Errorf("extract purpose = %q", facts.Calls[ops[1].ID].Purpose)
	}
}

func TestCallOpsUnpricedModelHasNoCostAndMintsAMissingID(t *testing.T) {
	calls := []components.ModelCall{{Component: "mystery", Model: "no-such-model", PromptTokens: 5, ParentRequestID: "r9"}}
	ops, facts := CallOps(calls, costTable(t), time.Time{})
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
	if ops2, _ := CallOps(nil, nil, time.Time{}); len(ops2) != 0 {
		t.Errorf("no calls gave %d ops", len(ops2))
	}
}

func TestParentOfCarriesRequestThreadAndReason(t *testing.T) {
	m := ParentOf([]components.ModelCall{
		{ID: "a", ParentRequestID: "r1", ParentThread: "t", Reason: components.ReasonRetryAfterError},
		{ParentRequestID: "r2"}, // no id: no entry
	})
	if len(m) != 1 || m["a"] != (CallParent{RequestID: "r1", Thread: "t", Reason: "retry_after_error"}) {
		t.Errorf("got %+v", m)
	}
}
