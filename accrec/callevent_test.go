package accrec

import (
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
)

func TestLateCallBuildsTheCallEventOfADeferredCall(t *testing.T) {
	parentAt := time.UnixMilli(1_700_000_000_000)
	c := components.ModelCall{ID: "call:r7:cache_aware_summarizer:x-1", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5",
		PromptTokens: 1000, CompletionTokens: 200, CacheRead: 5000, CacheWrite: 300, CacheWrite1h: 100, LatencyMs: 812.4,
		ParentRequestID: "r7", ParentThread: "", Reason: components.ReasonRetryAfterError}
	ev, ok := LateCall(c, LateCallIn{Session: "s1", Tenant: "acme", UserKey: "d:dev-1", ParentAt: parentAt, Pricer: costTable(t)})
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
	// context-guru#1908: the call event's identity carries the parent request's raw user key too,
	// for the same reason tenant does -- the events module hashes it, never this package.
	if ev.Host.Identity.UserHash != "d:dev-1" {
		t.Errorf("user key = %q, want d:dev-1 (raw)", ev.Host.Identity.UserHash)
	}
	// The same cost and currency as the inline form of the same usage (CallOps, §6.15.2).
	inline := c
	inline.Reason = components.ReasonInline
	_, facts, _ := CallOps([]components.ModelCall{inline}, costTable(t), parentAt)
	want := facts.Calls[c.ID].Cost
	if f.Cost == nil || want == nil || *f.Cost != *want || *f.Cost <= 0 || f.Currency != "usd" {
		t.Errorf("cost = %v %q, want %v usd", f.Cost, f.Currency, want)
	}
	start := parentAt.Add(3 * time.Second)
	if ev2, _ := LateCall(c, LateCallIn{At: start, ParentAt: parentAt}); !ev2.At.Equal(start) || ev2.Host.Fields.Cost != nil || ev2.Host.Fields.Currency != "" {
		t.Errorf("with a start time and no pricer: At %v, cost %v %q", ev2.At, ev2.Host.Fields.Cost, ev2.Host.Fields.Currency)
	}
}

func TestLateCallSkipsInlineCalls(t *testing.T) {
	for _, c := range []components.ModelCall{
		{ID: "a", Reason: components.ReasonInline, PromptTokens: 5},
		{ID: "b", PromptTokens: 5}, // no reason: not known to be late
	} {
		if _, ok := LateCall(c, LateCallIn{}); ok || IsLateCall(c) {
			t.Errorf("%s: want not late", c.ID)
		}
	}
	if !IsLateCall(components.ModelCall{Reason: components.ReasonSubstitute}) {
		t.Error("a substitute that was not committed is late")
	}
}

// A committed keep-alive substitute is late (IsLateCall), but LateCall gives it no event at all: the ping it
// replaced already has the one event for it (owner decision, #1844 -- "No replay event"). Before this
// decision, LateCall gave it a costless event instead, and a live cloud test showed that event re-sent a
// second time at the next request that replays the record.
func TestLateCallOfABilledElsewhereSubstituteHasNoEvent(t *testing.T) {
	c := components.ModelCall{ID: "sub", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5",
		PromptTokens: 100, CacheRead: 5000, CompletionTokens: 20, Reason: components.ReasonSubstitute, BilledElsewhere: true, Status: 200}
	if !IsLateCall(c) {
		t.Fatal("a committed substitute is late")
	}
	if ev, ok := LateCall(c, LateCallIn{Pricer: costTable(t), ParentAt: time.Now()}); ok {
		t.Fatalf("a committed substitute gets no event, got %+v", ev)
	}
}

// The call's own record gives the event its time and outcome: a 4xx is failed, with its status, error kind
// and error class; a transport failure is failed with its kind and no status.
func TestLateCallCarriesTheCallOutcome(t *testing.T) {
	sent := time.UnixMilli(1_700_000_123_000)
	c := components.ModelCall{ID: "e", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 3,
		Reason: components.ReasonDeferred, StartedAt: sent, Status: 400,
		ProviderError: providerfacts.ProviderError{Type: "invalid_request_error", Class: "prompt_too_long", PromptTokens: 203705, Limit: 200000}}
	ev, _ := LateCall(c, LateCallIn{ParentAt: sent.Add(-time.Minute)})
	f := ev.Host.Fields
	if !ev.At.Equal(sent) {
		t.Errorf("At = %v, want the call's own start %v", ev.At, sent)
	}
	if f.Outcome != "failed" || f.Status == nil || *f.Status != 400 || f.ErrorKind != "upstream_error" {
		t.Errorf("outcome/status/kind = %q/%v/%q", f.Outcome, f.Status, f.ErrorKind)
	}
	if f.Error == nil || f.Error.Class != "prompt_too_long" || f.Error.PromptTokens == nil || *f.Error.PromptTokens != 203705 {
		t.Errorf("error = %+v", f.Error)
	}
	c = components.ModelCall{ID: "t", Reason: components.ReasonDeferred, PromptTokens: 3, Failure: "upstream_timeout"}
	ev, _ = LateCall(c, LateCallIn{})
	if f := ev.Host.Fields; f.Outcome != "failed" || f.Status != nil || f.ErrorKind != "upstream_timeout" || f.Error != nil {
		t.Errorf("timeout fields = %+v", f)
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

// A late call that failed and billed nothing: one call event, outcome failed, no tokens and no cost
// (owner decision on #1855). CallOps books no spend for it.
func TestLateCallOfAFailedUnbilledCall(t *testing.T) {
	for _, tc := range []struct {
		name      string
		c         components.ModelCall
		wantKind  string
		wantClass string
	}{
		{"timeout", components.ModelCall{Failure: "upstream_timeout"}, "upstream_timeout", ""},
		{"4xx", components.ModelCall{Status: 400, ProviderError: providerfacts.ProviderError{Type: "invalid_request_error", Class: "prompt_too_long", PromptTokens: 9, Limit: 8}}, "upstream_error", "prompt_too_long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.c
			c.ID, c.Component, c.Model, c.Reason = "f", "cache_aware_summarizer", "aws/claude-sonnet-5", components.ReasonDeferred
			ev, ok := LateCall(c, LateCallIn{Pricer: costTable(t), ParentAt: time.Now()})
			if !ok {
				t.Fatal("want a call event")
			}
			f := ev.Host.Fields
			if f.Outcome != "failed" || f.ErrorKind != tc.wantKind || ev.UsagePresent || f.Cost != nil || f.Currency != "" {
				t.Errorf("fields = %+v, usage present %v", f, ev.UsagePresent)
			}
			if tc.wantClass == "" && f.Error != nil || tc.wantClass != "" && (f.Error == nil || f.Error.Class != tc.wantClass) {
				t.Errorf("error = %+v, want class %q", f.Error, tc.wantClass)
			}
			if ops, _, _ := CallOps([]components.ModelCall{c}, costTable(t), time.Now()); len(ops) != 0 {
				t.Errorf("ops = %+v, want none", ops)
			}
		})
	}
}

// RunModelCalls collects every call of a run; LateCalls sends each late call once per id, and skips inline ones.
func TestRunModelCallsAndLateCallsOncePerID(t *testing.T) {
	rr := &components.RunReport{Components: []components.Report{
		{Calls: []components.ModelCall{{ID: "i", Reason: components.ReasonInline, PromptTokens: 1}}},
		{Calls: []components.ModelCall{{ID: "d", Reason: components.ReasonDeferred, PromptTokens: 1}, {ID: "d", Reason: components.ReasonDeferred, PromptTokens: 1}}},
	}}
	calls := RunModelCalls(rr)
	if len(calls) != 3 || RunModelCalls(nil) != nil {
		t.Fatalf("RunModelCalls = %+v", calls)
	}
	if evs := RunCalls(rr, LateCallIn{}); len(evs) != 2 {
		t.Errorf("RunCalls = %d events, want i and d once each", len(evs))
	}
	evs := LateCalls(calls, LateCallIn{})
	if len(evs) != 1 || evs[0].ID != "d" {
		t.Errorf("LateCalls = %+v, want d once", evs)
	}
}

// With no parent time, a late call is priced at its own start (W6.10 says the parent's At; a deferred record
// keeps none).
func TestLateCallPricesAtTheCallStartWithNoParentTime(t *testing.T) {
	start := time.UnixMilli(1_700_000_000_000)
	c := components.ModelCall{ID: "p", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 1000,
		Reason: components.ReasonDeferred, StartedAt: start}
	ev, _ := LateCall(c, LateCallIn{Pricer: costTable(t), At: start.Add(time.Hour)})
	inline := c
	inline.Reason = components.ReasonInline
	_, facts, _ := CallOps([]components.ModelCall{inline}, costTable(t), start)
	if ev.Host.Fields.Cost == nil || facts.Calls["p"].Cost == nil || *ev.Host.Fields.Cost != *facts.Calls["p"].Cost {
		t.Errorf("cost = %v, want the inline figure at the call's start %v", ev.Host.Fields.Cost, facts.Calls["p"].Cost)
	}
}

// A call with no id gets components.CallIDOf in RunModelCalls and in RunCalls, so the event of an inline call
// has the id of its CallOps spend, also when the host passes the raw report (#2600 point 3).
func TestRunCallsGivesEachCallTheIDOfItsSpend(t *testing.T) {
	rr := &components.RunReport{Components: []components.Report{{Calls: []components.ModelCall{
		{Component: "extract_llm", Model: "aws/claude-sonnet-5", PromptTokens: 10, Reason: components.ReasonInline}}}}}
	calls := RunModelCalls(rr)
	if calls[0].ID == "" {
		t.Fatal("no id")
	}
	ops, _, _ := CallOps(rr.Components[0].Calls, costTable(t), time.Now()) // the raw report, not RunModelCalls
	evs := RunCalls(rr, LateCallIn{})
	if len(ops) != 1 || len(evs) != 1 || ops[0].ID != evs[0].ID {
		t.Errorf("op %v and event %v ids differ", ops, evs)
	}
}

// An inline call's event has the id and the cost of its spend operation, and is not detached (§6.15.2 rules 1
// and 2).
func TestInlineCallMatchesItsSpend(t *testing.T) {
	at := time.UnixMilli(1_700_000_000_000)
	c := components.ModelCall{ID: "i1", Component: "extract_llm", Model: "aws/claude-sonnet-5", PromptTokens: 1000, CompletionTokens: 20,
		Reason: components.ReasonInline, LatencyMs: 40}
	_, facts, _ := CallOps([]components.ModelCall{c}, costTable(t), at)
	ev := CallEvent(c, LateCallIn{Pricer: costTable(t), ParentAt: at, At: at, Session: "s"})
	if ev.ID != "i1" || ev.Call.Detached || ev.Host.Fields.Reason != "inline" || ev.Host.Fields.Outcome != "sent" {
		t.Fatalf("event = %+v", ev)
	}
	if ev.Host.Fields.Cost == nil || *ev.Host.Fields.Cost != *facts.Calls["i1"].Cost {
		t.Errorf("cost = %v, want the spend's %v", ev.Host.Fields.Cost, facts.Calls["i1"].Cost)
	}
}

// LateSpendOps books each billed late call once, detached, with call facts that name the call event's id. A
// billed-elsewhere call, a call with no usage and an inline call make none.
func TestLateSpendOps(t *testing.T) {
	calls := []components.ModelCall{
		{ID: "d", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 100, CacheWrite: 50, CacheWrite1h: 50, CompletionTokens: 5, Reason: components.ReasonDeferred},
		{ID: "d", Component: "cache_aware_summarizer", Model: "aws/claude-sonnet-5", PromptTokens: 100, Reason: components.ReasonDeferred},
		{ID: "b", Component: "cache_aware_summarizer", PromptTokens: 100, Reason: components.ReasonSubstitute, BilledElsewhere: true},
		{ID: "z", Component: "cache_aware_summarizer", Reason: components.ReasonDeferred, Status: 400},
		{ID: "i", Component: "extract_llm", PromptTokens: 100, Reason: components.ReasonInline},
	}
	ops, facts := LateSpendOps(calls, costTable(t), time.Now())
	if len(ops) != 1 || ops[0].ID != "d" || ops[0].Kind != accountant.KindSpend || !ops[0].Call.Detached ||
		ops[0].Call.Usage.CacheWrite1h != 50 || ops[0].Call.Usage.Output != 5 || ops[0].Operator != accwire.Operator("cache_aware_summarizer") {
		t.Fatalf("ops = %+v", ops)
	}
	f := facts.Calls["d"]
	if f.ID != "d" || f.Reason != "deferred" || f.Cost == nil || len(facts.Calls) != 1 {
		t.Errorf("facts = %+v", facts.Calls)
	}
	// "b" (BilledElsewhere) gets no event (#1844): the ping it replaced already has the one event for it.
	evs := LateCalls(calls, LateCallIn{})
	if len(evs) != 2 || evs[0].ID != ops[0].ID {
		t.Errorf("events %d (first %q), want 2 late events (d, z) with the op's id first", len(evs), evs[0].ID)
	}
}

// A call with no id gets the same id from CallOps and from CallEvent, also without RunModelCalls (#2600 point 3).
func TestCallIDOfIsTheSameForTheOpAndTheEvent(t *testing.T) {
	c := components.ModelCall{Component: "extract_llm", Model: "aws/claude-sonnet-5", PromptTokens: 10, Reason: components.ReasonInline, ParentRequestID: "r1"}
	ops, _, _ := CallOps([]components.ModelCall{c}, nil, time.Now())
	ev := CallEvent(c, LateCallIn{})
	if len(ops) != 1 || ops[0].ID == "" || ops[0].ID != ev.ID || components.CallIDOf(c) != ev.ID {
		t.Errorf("op id %v, event id %q", ops, ev.ID)
	}
	d := c
	d.PromptTokens = 11
	if components.CallIDOf(d) == components.CallIDOf(c) {
		t.Error("two different calls share an id")
	}
}

// The two marks are separate: a call whose event the hook sent (EventSent) still gets its spend from the
// request that takes the record, and a call whose spend the hook booked (SpendBooked) still gets its event.
// ThreadOf maps the engine's thread id to the host's.
func TestBookingMarksAndThreadOf(t *testing.T) {
	c := components.ModelCall{ID: "b", Component: "cache_aware_summarizer", PromptTokens: 10, Reason: components.ReasonDeferred, EventSent: true}
	calls := []components.ModelCall{c}
	if evs := LateCalls(calls, LateCallIn{}); len(evs) != 0 || len(RunCalls(&components.RunReport{Components: []components.Report{{Calls: calls}}}, LateCallIn{})) != 0 {
		t.Errorf("a call whose event was sent has %d events", len(evs))
	}
	if ops, _ := LateSpendOps(calls, nil, time.Now()); len(ops) != 1 {
		t.Errorf("a call whose event was sent has %d spends, want 1", len(ops))
	}
	c.EventSent, c.SpendBooked = false, true
	calls = []components.ModelCall{c}
	if evs := LateCalls(calls, LateCallIn{}); len(evs) != 1 {
		t.Errorf("a call whose spend was booked has %d events, want 1", len(evs))
	}
	if ops, _ := LateSpendOps(calls, nil, time.Now()); len(ops) != 0 {
		t.Errorf("a call whose spend was booked has %d spends", len(ops))
	}
	c.SpendBooked, c.ParentThread = false, "a:sub-1"
	ev, _ := LateCall(c, LateCallIn{ThreadOf: func(th string) string { return strings.TrimPrefix(th, "a:") }})
	if ev.Thread.ID != "sub-1" {
		t.Errorf("thread = %q, want sub-1", ev.Thread.ID)
	}
	if ev, _ := LateCall(c, LateCallIn{}); ev.Thread.ID != "a:sub-1" {
		t.Errorf("default thread = %q", ev.Thread.ID)
	}
}

func TestCallEventOfAnInlineCallIsNotDetached(t *testing.T) {
	c := components.ModelCall{ID: "i1", Component: "extract_llm", Model: "aws/claude-sonnet-5", PromptTokens: 50, CompletionTokens: 7,
		ParentRequestID: "r3", Reason: components.ReasonInline, Status: 200}
	ev := CallEvent(c, LateCallIn{Session: "s1", Tenant: "acme", Project: "proj", ParentAt: time.UnixMilli(1_700_000_000_000), Pricer: costTable(t)})
	if ev.Call.Detached || ev.ID != "i1" || ev.ParentRequestID != "r3" || ev.Host.Fields.Reason != "inline" || ev.Host.Fields.Purpose != "extract" {
		t.Errorf("event = %+v", ev)
	}
	if ev.Host.Identity.TenantHash != "acme" || ev.Host.Identity.ProjectHash != "proj" {
		t.Errorf("identity = %+v", ev.Host.Identity)
	}
	if ev.Host.Fields.Cost == nil {
		t.Error("an inline call is priced like a late one")
	}
	late := c
	late.Reason = components.ReasonDeferred
	if lev, _ := LateCall(late, LateCallIn{Pricer: costTable(t), ParentAt: time.UnixMilli(1_700_000_000_000)}); !lev.Call.Detached {
		t.Error("a late call is detached")
	}
}

// RunCalls sends the inline and the late calls of a run once each, and nothing for a call that billed nothing.
func TestRunCallsListsEveryCallOnceAndSkipsAnEmptyOne(t *testing.T) {
	run := &components.RunReport{Components: []components.Report{
		{Component: "extract_llm", Calls: []components.ModelCall{
			{ID: "in1", Reason: components.ReasonInline, Model: "aws/claude-sonnet-5", PromptTokens: 10},
			{ID: "none", Reason: components.ReasonInline, Model: "aws/claude-sonnet-5"}, // billed nothing, did not fail
		}},
		{Component: "summarize", Reverted: true, Calls: []components.ModelCall{
			{ID: "late1", Reason: components.ReasonDeferred, Model: "aws/claude-sonnet-5", CompletionTokens: 3},
			{ID: "fail", Reason: components.ReasonRetryAfterError, Status: 529}, // failed, billed nothing: one failed event
		}},
	}}
	evs := RunCalls(run, LateCallIn{Session: "s"})
	var ids []string
	for _, e := range evs {
		ids = append(ids, e.ID)
	}
	if want := []string{"in1", "late1", "fail"}; len(ids) != 3 || ids[0] != want[0] || ids[1] != want[1] || ids[2] != want[2] {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if evs[2].Host.Fields.Outcome != "failed" {
		t.Errorf("outcome = %q, want failed", evs[2].Host.Fields.Outcome)
	}
	if RunCalls(nil, LateCallIn{}) != nil {
		t.Error("a nil run has no calls")
	}
}
