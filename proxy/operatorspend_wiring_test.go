package proxy

import (
	"testing"
	"time"

	sdk "go.opentelemetry.io/otel/sdk/metric"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/thread"
)

// TestAccCallSpendReachesLlmPluginThroughTheRealWiring drives a request's own ledger path
// (accEndNow, accCallSpend, accCompute's BeforeCompute/AfterCompute, observeOperatorSpend) exactly as
// the proxy runs it on every request (context-guru#1894, cortex#2635), the same setup
// TestEveryRunCallIsOneSpendAndOneCallEvent uses for the call-event side of the same ops: c.runCalls
// carries one inline operator call and one late (detached) operator call, as components.ModelCall, the
// shape noteTrace builds from a real run. Neither call is the agent's own: both must reach
// llm.plugin.*, tagged by their own operator, and neither may reach llm.inference.* (that family is
// Observe's, never called here).
func TestAccCallSpendReachesLlmPluginThroughTheRealWiring(t *testing.T) {
	r := sdk.NewManualReader()
	im, err := NewInferenceMetrics(sdk.NewMeterProvider(sdk.WithReader(r)).Meter("test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &capture{
		savings: newSavingsTracker(), pricer: fixedPricer{}, inference: im,
		start: time.Now(), model: "claude-3",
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

	c.accCallSpend()
	res, ok := c.accCompute(Usage{FreshInput: 7000, Output: 34}, true)
	if !ok {
		t.Fatal("accCompute did not price the request")
	}
	c.observeOperatorSpend(res)

	all := collectAll(t, r)
	byOp := floatByLabel(all["llm.plugin.cost.usd"], "operator")
	if byOp["context-guru.summarize"] <= 0 {
		t.Errorf("inline operator spend did not reach llm.plugin.cost.usd: %+v", byOp)
	}
	if byOp["context-guru.extract"] <= 0 {
		t.Errorf("late operator spend did not reach llm.plugin.cost.usd: %+v", byOp)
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

	c.accCallSpend()
	res, ok := c.accCompute(Usage{FreshInput: 7000, Output: 34}, true)
	if !ok {
		t.Fatal("accCompute did not price the request")
	}
	c.observeOperatorSpend(res)

	all := collectAll(t, r)
	for _, name := range []string{"llm.plugin.tokens", "llm.plugin.cost.usd", "llm.plugin.estimated_cost.usd"} {
		if _, has := all[name]; has {
			t.Errorf("a BilledElsewhere call reached %s: its cost already lives on the row it replaced", name)
		}
	}
}
