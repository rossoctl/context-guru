package proxy

import (
	"testing"
	"time"

	sdk "go.opentelemetry.io/otel/sdk/metric"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/thread"
)

// TestAccCallSpendReachesLlmPluginThroughTheRealWiring drives a request's own ledger path exactly as
// the proxy runs it on every request (context-guru#1894, cortex#2635): accCompute alone, never a
// manual accCallSpend or observeOperatorSpend call, so the test fails if the AfterCompute hook
// (proxy/accountant_wire.go) is ever removed, and fails if a push is ever duplicated (round-1 review:
// the previous version called both by hand ON TOP of accCompute's own BeforeCompute/AfterCompute, so
// it booked every value twice and could not catch either regression). c.runCalls carries one inline
// operator call and one late (detached) operator call, as components.ModelCall, the shape noteTrace
// builds from a real run (the same capture setup TestEveryRunCallIsOneSpendAndOneCallEvent uses,
// proxy/callevents_test.go, but driven through accCompute instead of noteTrace). Neither call is the
// agent's own: both must reach llm.plugin.*, at exactly the cost CallCostOf prices them at, tagged by
// their own operator, and neither may reach llm.inference.* (that family is Observe's, never called
// here).
func TestAccCallSpendReachesLlmPluginThroughTheRealWiring(t *testing.T) {
	r := sdk.NewManualReader()
	im, err := NewInferenceMetrics(sdk.NewMeterProvider(sdk.WithReader(r)).Meter("test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	c := &capture{
		savings: newSavingsTracker(), pricer: fixedPricer{}, inference: im,
		start: start, model: "claude-3",
		accMeta: accountant.RequestMeta{RequestID: "req-1", Session: "sess-1", Model: "claude-3",
			Billing: accountant.Billing{Mode: accountant.BillingAPI}},
	}
	body := anthropicRequest("claude-3")
	c.accClient = body
	c.accReq = c.savings.begin(c.accMeta, body)
	c.accEndNow(thread.Result{ID: thread.Primary}, body, nil)
	c.runCalls = []components.ModelCall{
		{ID: "inline-1", Component: "summarize", Model: "claude-3",
			Reason: components.ReasonInline, PromptTokens: 200, CompletionTokens: 5},
		{ID: "late-1", Component: "extract", Model: "claude-3",
			Reason: components.ReasonDeferred, PromptTokens: 150, CompletionTokens: 5},
	}

	if _, ok := c.accCompute(Usage{FreshInput: 7000, Output: 34}, true); !ok {
		t.Fatal("accCompute did not price the request")
	}

	wantInline, _ := accrec.CallCostOf(fixedPricer{}, accountant.ModelCall{Model: "claude-3",
		Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 200}, Output: 5}}, start)
	wantLate, _ := accrec.CallCostOf(fixedPricer{}, accountant.ModelCall{Model: "claude-3",
		Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 150}, Output: 5}}, start)
	if wantInline == nil || wantLate == nil {
		t.Fatal("CallCostOf gave no cost to compare against")
	}

	all := collectAll(t, r)
	byOp := floatByLabel(all["llm.plugin.cost.usd"], "operator")
	const eps = 1e-12
	if got, want := byOp["context-guru.summarize"], *wantInline; got < want-eps || got > want+eps {
		t.Errorf("inline operator spend = %v, want exactly %v (CallCostOf)", got, want)
	}
	if got, want := byOp["context-guru.extract"], *wantLate; got < want-eps || got > want+eps {
		t.Errorf("late operator spend = %v, want exactly %v (CallCostOf)", got, want)
	}
	for _, name := range []string{"llm.inference.requests", "llm.inference.tokens", "llm.inference.cost.usd"} {
		if _, has := all[name]; has {
			t.Errorf("an operator's own call reached %s: it is not the agent's own call", name)
		}
	}
}

// TestAccCallSpendSkipsABilledElsewhereCall checks the no-double-count rule (context-guru#1894): a
// call marked BilledElsewhere (for example a keep-alive substitute, already booked on the ping row
// it replaced, #1888) never becomes a spend op (CallOps, LateSpendOps both skip it), so it never
// reaches llm.plugin.* through this path either.
func TestAccCallSpendSkipsABilledElsewhereCall(t *testing.T) {
	r := sdk.NewManualReader()
	im, err := NewInferenceMetrics(sdk.NewMeterProvider(sdk.WithReader(r)).Meter("test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &capture{
		savings: newSavingsTracker(), pricer: fixedPricer{}, inference: im,
		start: time.Now(), model: "claude-3",
		accMeta: accountant.RequestMeta{RequestID: "req-2", Session: "sess-2", Model: "claude-3",
			Billing: accountant.Billing{Mode: accountant.BillingAPI}},
	}
	body := anthropicRequest("claude-3")
	c.accClient = body
	c.accReq = c.savings.begin(c.accMeta, body)
	c.accEndNow(thread.Result{ID: thread.Primary}, body, nil)
	c.runCalls = []components.ModelCall{
		{ID: "sub-1", Component: "keepalive", Model: "claude-3",
			Reason: components.ReasonSubstitute, PromptTokens: 150, CompletionTokens: 5, BilledElsewhere: true},
	}

	if _, ok := c.accCompute(Usage{FreshInput: 7000, Output: 34}, true); !ok {
		t.Fatal("accCompute did not price the request")
	}

	all := collectAll(t, r)
	for _, name := range []string{"llm.plugin.tokens", "llm.plugin.cost.usd", "llm.plugin.estimated_cost.usd"} {
		if _, has := all[name]; has {
			t.Errorf("a BilledElsewhere call reached %s: its cost already lives on the row it replaced", name)
		}
	}
}
