package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/log"

	"github.com/rossoctl/accountant"
	acevents "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/metrics"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// The proxy books every call of a request's run as a spend on its accountant.request event (acct.ops[].call,
// with the call id): the inline calls, and the late calls the run took (detached spends). Each call also gets
// one accountant.call event with the same id, once per call id and once per request: rules 1 to 4 of
// events.md §6.15.2 (#1844).
func TestEveryRunCallIsOneSpendAndOneCallEvent(t *testing.T) {
	em, logger := newCallsEmitter(t)
	c := openedCapture(em)
	c.savings = newSavingsTracker()
	c.pricer = fixedPricer{}
	body := anthropicRequest("claude-3")
	c.accClient = body
	c.accReq = c.savings.begin(c.accMeta, body)
	c.accEndNow(thread.Result{ID: thread.Primary}, body, nil)
	late := components.ModelCall{ID: "late-1", Component: "cache_aware_summarizer", Model: "claude-3",
		PromptTokens: 200, CompletionTokens: 5, Reason: components.ReasonDeferred}
	billed := components.ModelCall{ID: "sub-1", Component: "cache_aware_summarizer", Model: "claude-3",
		PromptTokens: 50, Reason: components.ReasonSubstitute, BilledElsewhere: true}
	c.noteTrace(apply.Trace{Session: "s1", Run: &components.RunReport{Components: []components.Report{
		{Component: "extract_llm", Calls: []components.ModelCall{{ID: "inline-1", Component: "extract_llm", Model: "claude-3",
			PromptTokens: 100, CompletionTokens: 10, Reason: components.ReasonInline}}},
		{Component: "cache_aware_summarizer", Calls: []components.ModelCall{late, late, billed}}, // the same id twice
	}}})
	usage := Usage{FreshInput: 500, Output: 20}
	c.accCompute(usage, true)
	c.emitEvent(usage, true)
	c.noteTrace(c.trace) // a second note of the trace sends nothing

	var requests int
	opIDs := map[string]bool{}  // acct.ops[].call.id of every spend
	callIDs := map[string]int{} // call.id of every call event
	for _, r := range logger.all() {
		switch r.EventName() {
		case "accountant.request":
			requests++
			v, _ := attr(r, "acct.ops")
			var ops []map[string]any
			if err := json.Unmarshal([]byte(v.AsString()), &ops); err != nil {
				t.Fatalf("acct.ops = %q: %v", v.AsString(), err)
			}
			for _, op := range ops {
				if call, ok := op["call"].(map[string]any); ok {
					id, _ := call["id"].(string)
					if id == "" {
						t.Errorf("a spend has no call.id: %v", op)
					}
					opIDs[id] = true
				}
			}
		case "accountant.call":
			v, ok := attr(r, "call.id")
			if !ok {
				t.Error("call.id is absent")
			}
			callIDs[v.AsString()]++
			// With the engine's names, the reason and the component keep their values, never "other".
			for _, key := range []string{"call.reason", "call.component"} {
				if v, ok := attr(r, key); !ok || v.AsString() == "other" {
					t.Errorf("%s = %v (present %v), want the engine's value", key, v, ok)
				}
			}
			if _, ok := attr(r, "project_hash"); !ok {
				t.Error("project_hash is absent")
			}
		}
	}
	if requests != 1 || len(opIDs) != 2 {
		t.Fatalf("requests %d, spends %v: want 1 request with the inline and the late spend", requests, opIDs)
	}
	// The billed-elsewhere substitute gets no event at all (#1844, "No replay event"): the ping it replaced
	// already has the one event for it.
	if len(callIDs) != 2 {
		t.Errorf("call events %v, want 2: inline and late, not the billed-elsewhere substitute", callIDs)
	}
	if _, ok := callIDs["sub-1"]; ok {
		t.Errorf("the billed-elsewhere substitute got a call event: %v", callIDs)
	}
	for id, n := range callIDs {
		if n != 1 {
			t.Errorf("call %s has %d events, want 1", id, n)
		}
	}
	for id := range opIDs {
		if callIDs[id] != 1 {
			t.Errorf("spend %s has no call event with its id (rule 2)", id)
		}
	}
}

// With events off, no call event and no panic.
func TestCallEventsWithEventsOffSendNothing(t *testing.T) {
	c := openedCapture(nil)
	c.noteTrace(apply.Trace{Run: &components.RunReport{Components: []components.Report{{Calls: []components.ModelCall{
		{ID: "x", Reason: components.ReasonDeferred, PromptTokens: 1}}}}}})
	if c.callsSent {
		t.Error("events off must not mark the calls sent")
	}
}

// End to end: a detached summary on one request, then the next request takes its deferred record. The proxy
// sends one accountant.call event for each summary call, once per call id: its parent request, its tokens.
func TestDetachedSummaryGetsOneCallEventEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"<summary>explored the handler, 3 tests fail.</summary>"}}],` +
			`"usage":{"prompt_tokens":100,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":90}}}`))
	}))
	defer up.Close()
	cfg, err := config.LoadBytes([]byte("pipeline: [cache_aware_summarizer]\n" +
		"components:\n  cache_aware_summarizer:\n    model:\n      source: config\n" +
		"    keep_last_turns: 1\n    min_tokens: 1\n" +
		"    trigger:\n      min_messages: 1\n      min_request_tokens: 1\n      min_request_frac: 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	agg := metrics.NewAggregator()
	pipe, err := cfg.Build(agg)
	if err != nil {
		t.Fatal(err)
	}
	h := New(pipe, store.NewMemory(store.Options{}), agg, Options{OpenAIUpstream: up.URL, Prices: fixedPricer{}, Events: em})
	t.Cleanup(h.Close)
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()

	session := fmt.Sprintf("it-call-event-detached-%d", time.Now().UnixNano())
	post := func(msgs []any) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"model": "gpt-x", "messages": msgs})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/openai/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-context-guru-session", session)
		req.Header.Set("Authorization", "Bearer sk-test")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	text := strings.Repeat("ran pytest, 3 failures in src/mod/file.py\n", 40)
	msgs := []any{
		map[string]any{"role": "user", "content": "TASK: fix the failing handler"},
		map[string]any{"role": "assistant", "content": "working on it"},
		map[string]any{"role": "user", "content": text},
		map[string]any{"role": "assistant", "content": "checking"},
		map[string]any{"role": "user", "content": "keep going"},
	}
	post(msgs)
	msgs = append(msgs, map[string]any{"role": "assistant", "content": "more"}, map[string]any{"role": "user", "content": "go on"})
	post(msgs)
	if !offload.WaitForSummaryForTest(session, 30*time.Second) {
		t.Fatal("no summary was commissioned")
	}
	// The detached call wrote its deferred record before it landed; the next request takes it.
	post(append(msgs, map[string]any{"role": "assistant", "content": "again"}, map[string]any{"role": "user", "content": "next"}))

	callEvents := func() (out []log.Record) {
		for _, r := range logger.all() {
			if r.EventName() == "accountant.call" {
				out = append(out, r)
			}
		}
		return out
	}
	testutil.WaitFor(t, "an accountant.call event", func() bool { return len(callEvents()) >= 1 })
	// One more request: a call already sent must not go out again.
	post(append(msgs, map[string]any{"role": "assistant", "content": "later"}, map[string]any{"role": "user", "content": "done?"}))
	testutil.WaitForState(t, "the last request's event", func() bool {
		n := 0
		for _, r := range logger.all() {
			if r.EventName() == "accountant.request" {
				n++
			}
		}
		return n >= 4
	}, func() string { return "waiting for 4 request events" })
	evs := callEvents()
	seen := map[string]bool{}
	for _, e := range evs {
		v, _ := attr(e, "call.id")
		if seen[v.AsString()] {
			t.Errorf("call %s went out twice", v.AsString())
		}
		seen[v.AsString()] = true
	}
	// A later request spliced the summary: its rewrite names the call (acct.ops[].applied_call), and the
	// name is the call.id of a call event.
	applied := false
	for _, r := range logger.all() {
		if r.EventName() != "accountant.request" {
			continue
		}
		v, _ := attr(r, "acct.ops")
		var ops []map[string]any
		_ = json.Unmarshal([]byte(v.AsString()), &ops)
		for _, op := range ops {
			if id, ok := op["applied_call"].(string); ok {
				applied = true
				if !seen[id] {
					t.Errorf("applied_call %s names no call event (ids %v)", id, seen)
				}
			}
		}
	}
	if !applied {
		t.Error("no request event names the applied call")
	}
	r := evs[0]
	for key, want := range map[string]string{"call.outcome": "sent", "call.purpose": "summary"} {
		if v, ok := attr(r, key); !ok || v.AsString() != want {
			t.Errorf("%s = %v (present %v), want %s", key, v, ok, want)
		}
	}
	for _, key := range []string{"call.id", "call.parent_request_hash", "call.tokens"} {
		if _, ok := attr(r, key); !ok {
			t.Errorf("%s is absent", key)
		}
	}
	if v, ok := attr(r, "call.detached"); !ok || !v.AsBool() {
		t.Errorf("call.detached = %v (present %v), want true", v, ok)
	}
}

// A late call goes out when its record is written (the proxy's CallRecordHook), with no next request: a
// session that ends after one request loses no call. A later request does not send it again (#2600 option B).
func TestALateCallGoesOutWhenItEndsWithNoNextRequest(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"<summary>explored the handler, 3 tests fail.</summary>"}}],` +
			`"usage":{"prompt_tokens":100,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":90}}}`))
	}))
	defer up.Close()
	cfg, err := config.LoadBytes([]byte("pipeline: [cache_aware_summarizer]\n" +
		"components:\n  cache_aware_summarizer:\n    model:\n      source: config\n" +
		"    keep_last_turns: 1\n    min_tokens: 1\n" +
		"    trigger:\n      min_messages: 1\n      min_request_tokens: 1\n      min_request_frac: 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	agg := metrics.NewAggregator()
	pipe, err := cfg.Build(agg)
	if err != nil {
		t.Fatal(err)
	}
	h := New(pipe, store.NewMemory(store.Options{}), agg, Options{OpenAIUpstream: up.URL, Prices: fixedPricer{}, Events: em})
	t.Cleanup(h.Close)
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()
	session := fmt.Sprintf("it-call-event-hook-%d", time.Now().UnixNano())
	post := func(msgs []any) {
		t.Helper()
		// metadata.user_id, with an empty account_uuid and a set device_id, as real Claude Code
		// traffic sends it (context-guru#1908). agent.Client.UserID reads this field by its own
		// name, regardless of provider or dialect, so it is read the same way on this OpenAI route.
		body, _ := json.Marshal(map[string]any{"model": "gpt-x", "messages": msgs,
			"metadata": map[string]any{"user_id": `{"account_uuid":"","device_id":"dev-hook-1"}`}})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/openai/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-context-guru-session", session)
		req.Header.Set("Authorization", "Bearer sk-test")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	calls := func() map[string]int {
		ids := map[string]int{}
		for _, r := range logger.all() {
			if r.EventName() == "accountant.call" {
				v, _ := attr(r, "call.id")
				ids[v.AsString()]++
			}
		}
		return ids
	}
	text := strings.Repeat("ran pytest, 3 failures in src/mod/file.py\n", 40)
	msgs := []any{
		map[string]any{"role": "user", "content": "TASK: fix the failing handler"},
		map[string]any{"role": "assistant", "content": "working on it"},
		map[string]any{"role": "user", "content": text},
		map[string]any{"role": "assistant", "content": "checking"},
		map[string]any{"role": "user", "content": "keep going"},
	}
	post(msgs) // one request, and no next one yet
	testutil.WaitFor(t, "the late call's event, sent when the call ended", func() bool { return len(calls()) >= 1 })
	post(append(msgs, map[string]any{"role": "assistant", "content": "more"}, map[string]any{"role": "user", "content": "go on"}))
	post(append(msgs, map[string]any{"role": "assistant", "content": "again"}, map[string]any{"role": "user", "content": "next"}))
	testutil.WaitForState(t, "the last request's event", func() bool {
		n := 0
		for _, r := range logger.all() {
			if r.EventName() == "accountant.request" {
				n++
			}
		}
		return n >= 3
	}, func() string { return "waiting for 3 request events" })
	for id, n := range calls() {
		if n != 1 {
			t.Errorf("call %s went out %d times, want once", id, n)
		}
	}
	// context-guru#1920 review round 1: the FIRST accountant.call event -- the one withCallRecordHook
	// sent when the deferred call ended, before any next request's accEndNow set c.accClient -- must
	// carry user_hash too, not only a call a later request replays through sendRunCalls.
	hookSent := false
	for _, r := range logger.all() {
		if r.EventName() != "accountant.call" {
			continue
		}
		if _, ok := attr(r, "user_hash"); ok {
			hookSent = true
			break
		}
	}
	if !hookSent {
		t.Error(`no accountant.call record carries "user_hash": the record hook's own event must carry it too`)
	}
}

// One send path, one event per call id (#1844, after #1859): an inline call, a late call the run took, a late
// call the record hook already sent when it ended (EventSent at the next request), an overflow row and a failed
// call that billed nothing each have exactly one accountant.call event, and every spend's call.id has one.
func TestEachCallHasExactlyOneEventAcrossTheHookAndTheRun(t *testing.T) {
	em, logger := newCallsEmitter(t)
	c := openedCapture(em)
	c.savings = newSavingsTracker()
	c.pricer = fixedPricer{}
	body := anthropicRequest("claude-3")
	c.accClient = body
	c.accReq = c.savings.begin(c.accMeta, body)
	c.accEndNow(thread.Result{ID: thread.Primary}, body, nil)

	hooked := components.ModelCall{ID: "hooked", Component: "cache_aware_summarizer", Model: "claude-3", PromptTokens: 80,
		Reason: components.ReasonDeferred, ParentRequestID: "r0"}
	// The call ends during an earlier request: the hook sends it at once.
	hook, books := components.CallRecordHookFrom(c.withCallRecordHook(context.Background(), body))
	if books != (components.CallBooking{Event: true}) {
		t.Fatalf("the proxy's hook books %+v, want the event only", books)
	}
	hook("s1", hooked)
	hooked.EventSent = true // what the record says when this request takes it

	c.noteTrace(apply.Trace{Session: "s1", Run: &components.RunReport{Components: []components.Report{
		{Component: "extract_llm", Calls: []components.ModelCall{{ID: "inline", Component: "extract_llm", Model: "claude-3",
			PromptTokens: 100, Reason: components.ReasonInline}}},
		{Component: "cache_aware_summarizer", Calls: []components.ModelCall{
			{ID: "late", Component: "cache_aware_summarizer", Model: "claude-3", PromptTokens: 200, Reason: components.ReasonDeferred},
			{ID: "late", Component: "cache_aware_summarizer", Model: "claude-3", PromptTokens: 200, Reason: components.ReasonDeferred},
			hooked,
			{ID: "overflow", Component: "cache_aware_summarizer", Model: "claude-3", PromptTokens: 900, Reason: components.ReasonDeferred},
			{ID: "failed", Component: "cache_aware_summarizer", Model: "claude-3", Reason: components.ReasonDeferred, Status: 500},
		}},
	}}})
	usage := Usage{FreshInput: 500, Output: 20}
	c.accCompute(usage, true)
	c.emitEvent(usage, true)

	events, spends := map[string]int{}, map[string]bool{}
	for _, r := range logger.all() {
		switch r.EventName() {
		case "accountant.call":
			v, _ := attr(r, "call.id")
			events[v.AsString()]++
		case "accountant.request":
			v, _ := attr(r, "acct.ops")
			var ops []map[string]any
			_ = json.Unmarshal([]byte(v.AsString()), &ops)
			for _, op := range ops {
				if call, ok := op["call"].(map[string]any); ok {
					id, _ := call["id"].(string)
					spends[id] = true
				}
			}
		}
	}
	if len(events) != 5 {
		t.Fatalf("events per call id = %v, want 5 calls", events)
	}
	for id, n := range events {
		if n != 1 {
			t.Errorf("call %s has %d events, want exactly 1", id, n)
		}
	}
	if len(spends) != 4 { // inline (CallOps); late, hooked and overflow (LateSpendOps); not failed
		t.Errorf("spends = %v, want 4", spends)
	}
	for id := range spends {
		if events[id] != 1 {
			t.Errorf("spend %s has no event", id)
		}
	}
}

// The proxy's accountant figure does not depend on events.enabled (#1870 review): with events on, the record
// hook sends a late call's event and marks it EventSent only, so the request that takes the record still books
// its spend; with events off there is no hook and the same spend is booked. The figure and the ops are the same.
func TestTheFigureIsTheSameWithEventsOnAndOff(t *testing.T) {
	figure := func(em *acevents.Emitter) (accountant.Result, int) {
		c := openedCapture(em)
		c.savings = newSavingsTracker()
		c.pricer = fixedPricer{}
		body := anthropicRequest("claude-3")
		c.accClient = body
		c.accReq = c.savings.begin(c.accMeta, body)
		c.accEndNow(thread.Result{ID: thread.Primary}, body, nil)
		late := components.ModelCall{ID: "late", Component: "cache_aware_summarizer", Model: "claude-3",
			PromptTokens: 2000, CacheRead: 5000, CompletionTokens: 50, Reason: components.ReasonDeferred}
		// What deferUsageAs writes on the record, from the proxy's own hook registration.
		_, books := components.CallRecordHookFrom(c.withCallRecordHook(context.Background(), body))
		late.EventSent, late.SpendBooked = books.Event, books.Spend
		c.noteTrace(apply.Trace{Session: "s1", Run: &components.RunReport{Components: []components.Report{
			{Component: "cache_aware_summarizer", Calls: []components.ModelCall{late}}}}})
		res, ok := c.accCompute(Usage{FreshInput: 500, Output: 20}, true)
		if !ok {
			t.Fatal("no figure")
		}
		spends := 0
		for _, op := range res.Ops {
			if op.Kind == accountant.KindSpend {
				spends++
			}
		}
		return res, spends
	}
	em, _ := newCallsEmitter(t)
	on, onSpends := figure(em)
	off, offSpends := figure(nil)
	if onSpends != 1 || offSpends != 1 {
		t.Fatalf("spends: on %d, off %d, want 1 each", onSpends, offSpends)
	}
	if !reflect.DeepEqual(on.Ops, off.Ops) || on.Phase != off.Phase {
		t.Errorf("the figure differs with events on and off:\non  %+v\noff %+v", on.Ops, off.Ops)
	}
}

// TestWithCallRecordHookSetsThreadKindExtra checks the proxy's own late-call record hook
// (withCallRecordHook, context-guru#1916) sets x.context-guru.thread_kind on the hooked call's
// event, from that call's own ParentThread.
func TestWithCallRecordHookSetsThreadKindExtra(t *testing.T) {
	em, logger := newCallsEmitterWithThreadKind(t)
	c := &capture{events: em, tenant: "acme", project: "proj1", start: time.Now()}
	hook, _ := components.CallRecordHookFrom(c.withCallRecordHook(context.Background(), nil))

	hook("s1", components.ModelCall{ID: "hooked", Component: "cache_aware_summarizer", Model: "claude-3",
		PromptTokens: 80, Reason: components.ReasonDeferred, ParentRequestID: "r0", ParentThread: "p:aabbccddeeff"})

	rec := onlyRecord(t, logger)
	got, ok := attr(rec, "x.context-guru.thread_kind")
	if !ok || got.AsString() != cgevents.ThreadKindPrefix {
		t.Errorf("x.context-guru.thread_kind = %v (present %v), want %q", got, ok, cgevents.ThreadKindPrefix)
	}
}
