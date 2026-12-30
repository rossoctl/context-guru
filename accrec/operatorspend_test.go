package accrec

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/tooldefer"
)

// spendOp is a shorthand accountant.PricedOp of kind spend, for CallOperatorSpends' tests.
func spendOp(id, operator, model string, usage accountant.CallUsage, dryRun bool) accountant.PricedOp {
	call := accountant.ModelCall{Model: model, Usage: usage}
	return accountant.PricedOp{OpID: id, Kind: accountant.KindSpend, Operator: operator, DryRun: dryRun, Call: &call}
}

// TestCallOperatorSpendsSumsByOperatorAndModel checks that two calls from the same operator on the
// same model sum into one OperatorSpend, and that the cost matches CallCostOf priced the same way
// (#1894, cortex#2635).
func TestCallOperatorSpendsSumsByOperatorAndModel(t *testing.T) {
	pricer := claudeTable(t)
	at := time.Now()
	res := accountant.Result{Ops: []accountant.PricedOp{
		spendOp("c1", "context-guru.summarize", "aws/claude-sonnet-5",
			accountant.CallUsage{Usage: accountant.Usage{Input: 1000, CacheRead: 500}, Output: 100}, false),
		spendOp("c2", "context-guru.summarize", "aws/claude-sonnet-5",
			accountant.CallUsage{Usage: accountant.Usage{Input: 2000}, Output: 200}, false),
	}}
	spends := CallOperatorSpends(res, pricer, at, accountant.BillingAPI)
	if len(spends) != 1 {
		t.Fatalf("got %d spends, want 1: %+v", len(spends), spends)
	}
	s := spends[0]
	if s.Operator != "context-guru.summarize" || s.Model != "aws/claude-sonnet-5" {
		t.Fatalf("got operator=%q model=%q", s.Operator, s.Model)
	}
	if s.Usage.Input != 3000 || s.Usage.CacheRead != 500 || s.Usage.Output != 300 {
		t.Fatalf("got usage %+v, want Input 3000 CacheRead 500 Output 300", s.Usage)
	}
	c1, _ := CallCostOf(pricer, accountant.ModelCall{Model: "aws/claude-sonnet-5",
		Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 1000, CacheRead: 500}, Output: 100}}, at)
	c2, _ := CallCostOf(pricer, accountant.ModelCall{Model: "aws/claude-sonnet-5",
		Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 2000}, Output: 200}}, at)
	if c1 == nil || c2 == nil {
		t.Fatal("want both calls priced")
	}
	want := *c1 + *c2
	if diff := s.CostUSD - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("got CostUSD %v, want %v (sum of CallCostOf)", s.CostUSD, want)
	}
}

// TestCallOperatorSpendsSeparatesDifferentOperatorsAndModels checks two different operators, and one
// operator on two different models, each keep their own row.
func TestCallOperatorSpendsSeparatesDifferentOperatorsAndModels(t *testing.T) {
	pricer := claudeTable(t)
	res := accountant.Result{Ops: []accountant.PricedOp{
		spendOp("a", "context-guru.summarize", "aws/claude-sonnet-5", accountant.CallUsage{Usage: accountant.Usage{Input: 100}}, false),
		spendOp("b", "context-guru.extract", "aws/claude-sonnet-5", accountant.CallUsage{Usage: accountant.Usage{Input: 100}}, false),
	}}
	spends := CallOperatorSpends(res, pricer, time.Now(), accountant.BillingAPI)
	if len(spends) != 2 {
		t.Fatalf("got %d spends, want 2: %+v", len(spends), spends)
	}
}

// TestCallOperatorSpendsSkipsADryRunOp mirrors the accountant's own savings sink (metrics.Sink.Observe),
// which never books a dry-run op either.
func TestCallOperatorSpendsSkipsADryRunOp(t *testing.T) {
	pricer := claudeTable(t)
	res := accountant.Result{Ops: []accountant.PricedOp{
		spendOp("a", "context-guru.summarize", "aws/claude-sonnet-5", accountant.CallUsage{Usage: accountant.Usage{Input: 100}}, true),
	}}
	if spends := CallOperatorSpends(res, pricer, time.Now(), accountant.BillingAPI); len(spends) != 0 {
		t.Fatalf("got %+v, want none: a dry run books nothing", spends)
	}
}

// TestCallOperatorSpendsSkipsARefusedOp mirrors the accountant's own savings sink, which drops a
// spend's usage when the library refuses to price its call (res.Unpriced carries the op's id).
func TestCallOperatorSpendsSkipsARefusedOp(t *testing.T) {
	pricer := claudeTable(t)
	res := accountant.Result{
		Ops:      []accountant.PricedOp{spendOp("a", "context-guru.summarize", "aws/claude-sonnet-5", accountant.CallUsage{Usage: accountant.Usage{Input: 100}}, false)},
		Unpriced: []accountant.Unpriced{{OpID: "a", Reason: accountant.ReasonBadUsage}},
	}
	if spends := CallOperatorSpends(res, pricer, time.Now(), accountant.BillingAPI); len(spends) != 0 {
		t.Fatalf("got %+v, want none: a refused op books nothing", spends)
	}
}

// TestCallOperatorSpendsSkipsANonSpendOp checks that only kind=spend ops are summed: a rewrite or a
// setting change carries no call to price.
func TestCallOperatorSpendsSkipsANonSpendOp(t *testing.T) {
	pricer := claudeTable(t)
	res := accountant.Result{Ops: []accountant.PricedOp{
		{OpID: "a", Kind: accountant.KindRewrite, Operator: "context-guru.mask"},
	}}
	if spends := CallOperatorSpends(res, pricer, time.Now(), accountant.BillingAPI); len(spends) != 0 {
		t.Fatalf("got %+v, want none: a non-spend op carries no call", spends)
	}
}

// TestCallOperatorSpendsNoMoneyKeepsTokensDropsDollars mirrors the billing-mode rule
// (design §7.1, the accountant's own savings sink): tokens count either way, dollars only when the
// request was billed as api.
func TestCallOperatorSpendsNoMoneyKeepsTokensDropsDollars(t *testing.T) {
	pricer := claudeTable(t)
	res := accountant.Result{Ops: []accountant.PricedOp{
		spendOp("a", "context-guru.summarize", "aws/claude-sonnet-5", accountant.CallUsage{Usage: accountant.Usage{Input: 100}, Output: 50}, false),
	}}
	spends := CallOperatorSpends(res, pricer, time.Now(), accountant.BillingSubscription)
	if len(spends) != 1 {
		t.Fatalf("got %d spends, want 1", len(spends))
	}
	s := spends[0]
	if s.Usage.Input != 100 || s.Usage.Output != 50 {
		t.Fatalf("got usage %+v, want the full usage even with money=false", s.Usage)
	}
	if s.CostUSD != 0 || s.EstimatedCostUSD != 0 {
		t.Fatalf("got CostUSD %v EstimatedCostUSD %v, want both 0 with money=false", s.CostUSD, s.EstimatedCostUSD)
	}
}

// TestCallOperatorSpendsNoRateBooksTokensOnly checks a model the pricer does not know: CallCostOf
// returns a nil cost, so the operator's row still carries its tokens but no dollars (the same "a miss
// books the count and no money" rule NewInferenceMetrics documents for llm.cache.misses).
func TestCallOperatorSpendsNoRateBooksTokensOnly(t *testing.T) {
	pricer := claudeTable(t)
	res := accountant.Result{Ops: []accountant.PricedOp{
		spendOp("a", "context-guru.summarize", "no-such-model", accountant.CallUsage{Usage: accountant.Usage{Input: 100}}, false),
	}}
	spends := CallOperatorSpends(res, pricer, time.Now(), accountant.BillingAPI)
	if len(spends) != 1 {
		t.Fatalf("got %d spends, want 1", len(spends))
	}
	if spends[0].CostUSD != 0 {
		t.Fatalf("got CostUSD %v, want 0: the pricer knows no rate for this model", spends[0].CostUSD)
	}
	if spends[0].Usage.Input != 100 {
		t.Fatalf("got Input %v, want 100: tokens count even with no rate", spends[0].Usage.Input)
	}
}

// TestCallOperatorSpendsEstimatedNeverExceedsCost mirrors KeepAlivePluginSpend's own clamp
// (#1888 round-1 review): the fallback part of a cost is never more than the cost itself.
func TestCallOperatorSpendsEstimatedNeverExceedsCost(t *testing.T) {
	pricer := nonClaudeTable(t)
	res := accountant.Result{Ops: []accountant.PricedOp{
		spendOp("a", "context-guru.summarize", "openai/gpt-4", accountant.CallUsage{Usage: accountant.Usage{CacheRead: 100_000, Input: 600}, Output: 300}, false),
	}}
	spends := CallOperatorSpends(res, pricer, time.Now(), accountant.BillingAPI)
	if len(spends) != 1 {
		t.Fatalf("got %d spends, want 1", len(spends))
	}
	if spends[0].EstimatedCostUSD <= 0 || spends[0].EstimatedCostUSD > spends[0].CostUSD {
		t.Fatalf("got EstimatedCostUSD %v, CostUSD %v: want 0 < estimated <= cost", spends[0].EstimatedCostUSD, spends[0].CostUSD)
	}
}

// TestCallOperatorSpendsSkipsADeferSpendOp checks the round-1 review finding: DeferSpendOps' search-turn
// spends carry no Call.Model (the library prices them on the request's own model instead, DeferSpendUSD's
// own doc comment), so they are not a context operator's own model call and must not reach llm.plugin.*
// through CallOperatorSpends. They stay in llm.savings.* only, as before this PR.
func TestCallOperatorSpendsSkipsADeferSpendOp(t *testing.T) {
	pricer := claudeTable(t)
	ops := DeferSpendOps(tooldefer.SearchSpend{Output: 50, Loaded: 200, LoadedBytes: 800}, nil)
	if len(ops) == 0 {
		t.Fatal("DeferSpendOps gave no ops to test with")
	}
	for _, op := range ops {
		if op.Call != nil && op.Call.Model != "" {
			t.Fatalf("a DeferSpendOps op named a model (%q): this test no longer exercises the empty-model case", op.Call.Model)
		}
	}
	priced := make([]accountant.PricedOp, len(ops))
	for i, op := range ops {
		priced[i] = accountant.PricedOp{OpID: op.ID, Kind: op.Kind, Operator: op.Operator, Call: op.Call}
	}
	res := accountant.Result{Ops: priced}
	if spends := CallOperatorSpends(res, pricer, time.Now(), accountant.BillingAPI); len(spends) != 0 {
		t.Fatalf("got %+v, want none: a tooldefer search-turn spend is not a model call", spends)
	}
}
