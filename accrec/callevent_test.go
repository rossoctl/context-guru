package accrec

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/context-guru/components"
)

func TestLateCallBuildsTheCallEventOfADeferredCall(t *testing.T) {
	parentAt := time.UnixMilli(1_700_000_000_000)
	c := components.ModelCall{ID: "call:r7:cache_aware_summarizer:x-1", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5",
		PromptTokens: 1000, CompletionTokens: 200, CacheRead: 5000, CacheWrite: 300, CacheWrite1h: 100, LatencyMs: 812.4,
		ParentRequestID: "r7", ParentThread: "", Reason: components.ReasonRetryAfterError}
	ev, ok := LateCall(c, LateCallIn{Session: "s1", Tenant: "acme", ParentAt: parentAt, Pricer: costTable(t)})
	if !ok {
		t.Fatal("a deferred call is late, want ok")
	}
	if ev.ID != c.ID || ev.ParentRequestID != "r7" || ev.Session != "s1" || ev.Thread.ID != "main" {
		t.Errorf("ids = %q/%q/%q/%q", ev.ID, ev.ParentRequestID, ev.Session, ev.Thread.ID)
	}
	if !ev.At.Equal(parentAt) {
		t.Errorf("At = %v, want the parent's At when no start time is given", ev.At)
	}
	if !ev.Call.Detached || !ev.UsagePresent || ev.Call.Usage.CacheWrite1h != 100 || ev.Call.Usage.Output != 200 {
		t.Errorf("call = %+v (usage present %v)", ev.Call, ev.UsagePresent)
	}
	f := ev.Host.Fields
	if f.Reason != "retry_after_error" || f.Component != "cache_aware_summarizer" || f.Purpose != "summary" || f.Outcome != "sent" {
		t.Errorf("fields = %+v", f)
	}
	if f.LatencyMs == nil || *f.LatencyMs != 812 {
		t.Errorf("latency = %v, want 812", f.LatencyMs)
	}
	if ev.Host.Identity.TenantHash != "acme" {
		t.Errorf("tenant = %q, want acme (raw)", ev.Host.Identity.TenantHash)
	}
	// The same cost and currency as the inline form of the same call (CallOps, §6.15.2).
	_, facts, _ := CallOps([]components.ModelCall{c}, costTable(t), parentAt)
	want := facts.Calls[c.ID].Cost
	if f.Cost == nil || want == nil || *f.Cost != *want || *f.Cost <= 0 || f.Currency != "usd" {
		t.Errorf("cost = %v %q, want %v usd", f.Cost, f.Currency, want)
	}
	start := parentAt.Add(3 * time.Second)
	if ev2, _ := LateCall(c, LateCallIn{At: start, ParentAt: parentAt}); !ev2.At.Equal(start) || ev2.Host.Fields.Cost != nil || ev2.Host.Fields.Currency != "" {
		t.Errorf("with a start time and no pricer: At %v, cost %v %q", ev2.At, ev2.Host.Fields.Cost, ev2.Host.Fields.Currency)
	}
}

func TestLateCallSkipsInlineAndBilledElsewhereCalls(t *testing.T) {
	for _, c := range []components.ModelCall{
		{ID: "a", Reason: components.ReasonInline, PromptTokens: 5},
		{ID: "b", PromptTokens: 5}, // no reason: not known to be late
		{ID: "c", Reason: components.ReasonSubstitute, BilledElsewhere: true, PromptTokens: 5},
	} {
		if _, ok := LateCall(c, LateCallIn{}); ok || IsLateCall(c) {
			t.Errorf("%s: want not late", c.ID)
		}
	}
	if !IsLateCall(components.ModelCall{Reason: components.ReasonSubstitute}) {
		t.Error("a substitute that was not committed is late")
	}
}

func TestErrorClassOf(t *testing.T) {
	if ErrorClassOf(providerfacts.ProviderError{}) != nil {
		t.Error("the zero ProviderError must be nil (absent)")
	}
	f := ErrorClassOf(providerfacts.ClassifyProviderError(400,
		[]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 203,705 > 200,000"}}`)))
	if f == nil || f.ProviderType != "invalid_request_error" || f.Class != "prompt_too_long" {
		t.Fatalf("facts = %+v", f)
	}
	if f.PromptTokens == nil || *f.PromptTokens != 203705 || f.LimitTokens == nil || *f.LimitTokens != 200000 || f.MaxTokens != nil {
		t.Errorf("numbers = %v %v %v", f.PromptTokens, f.LimitTokens, f.MaxTokens)
	}
	if f := ErrorClassOf(providerfacts.ProviderError{Type: "rate_limit_error"}); f == nil || f.Class != "" || f.PromptTokens != nil {
		t.Errorf("type only = %+v", f)
	}
}
