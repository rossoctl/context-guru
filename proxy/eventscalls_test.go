package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/accountant"
	acevents "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/store"
)

// newCallsEmitter is an emitter with the engine's own names, so call.reason keeps the engine's values.
func newCallsEmitter(t *testing.T) (*acevents.Emitter, *capturingLogger) {
	t.Helper()
	logger := &capturingLogger{}
	hasher, err := acevents.NewHasher(make([]byte, 32), "k1")
	if err != nil {
		t.Fatal(err)
	}
	producer, err := acevents.NewProducer("0123456789abcdef0123456789abcdef", "context-guru", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	em, err := acevents.New(logger, hasher, producer, acevents.WithNames(cgevents.Names()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Close)
	return em, logger
}

func runWithCalls() apply.Trace {
	return apply.Trace{Session: "s1", Run: &components.RunReport{Components: []components.Report{
		{Component: "extract_llm", Calls: []components.ModelCall{
			{ID: "in1", Reason: components.ReasonInline, Model: "claude-3", PromptTokens: 10, ParentRequestID: "r1"}}},
		{Component: "cache_aware_summarizer", Calls: []components.ModelCall{
			{ID: "late1", Reason: components.ReasonDeferred, Model: "claude-3", CompletionTokens: 5, ParentRequestID: "r0"}}},
	}}}
}

// emitCalls sends one accountant.call per call of the run, once, whether or not the accountant opened a record.
func TestEmitCallsSendsOneEventPerCallOnce(t *testing.T) {
	em, logger := newCallsEmitter(t)
	c := &capture{events: em, tenant: "acme", project: "proj1", start: time.Now()} // no accMeta: no request record
	tr := runWithCalls()
	c.emitCalls(tr)
	c.emitCalls(tr) // a second path that notes the trace sends none
	recs := logger.all()
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2 (one for each call)", len(recs))
	}
	reasons := map[string]bool{}
	for _, r := range recs {
		if name, _ := attr(r, "call.reason"); name.AsString() != "" {
			reasons[name.AsString()] = true
		}
		if v, ok := attr(r, "call.id"); !ok || v.AsString() == "" {
			t.Error("a call event has no call.id")
		}
	}
	if !reasons["inline"] || !reasons["deferred"] {
		t.Errorf("reasons = %v, want inline and deferred", reasons)
	}
}

func TestEmitCallsIsOffWithoutTheStreamOrASessionOrARun(t *testing.T) {
	em, logger := newCallsEmitter(t)
	var nilC *capture
	nilC.emitCalls(runWithCalls())
	(&capture{}).emitCalls(runWithCalls()) // stream off
	tr := runWithCalls()
	tr.Session = ""
	(&capture{events: em}).emitCalls(tr)
	(&capture{events: em}).emitCalls(apply.Trace{Session: "s1"})
	if n := len(logger.all()); n != 0 {
		t.Errorf("got %d records, want 0", n)
	}
}

// The request record names the call whose result a rewrite applied: acct.ops[].applied_call.
func TestEmitEventNamesTheAppliedCall(t *testing.T) {
	em, logger := newCallsEmitter(t)
	c := openedCapture(em)
	opID := "cg:applied:chg1"
	c.accRes = &accountant.Result{Ops: []accountant.PricedOp{{OpID: opID, Kind: accountant.KindRewrite, Operator: "x", ChangeID: "chg1"}}}
	c.noteAppliedCalls(map[string]string{opID: "call:r0:cache_aware_summarizer:x-1"})
	c.emitEvent(Usage{FreshInput: 1}, true)
	r := onlyRecord(t, logger)
	ops, ok := attr(r, "acct.ops")
	if !ok || !strings.Contains(ops.AsString(), `"applied_call"`) {
		t.Errorf("acct.ops = %q (present %v), want an applied_call", ops.AsString(), ok)
	}

	// With no applied call, the field stays absent.
	em2, logger2 := newCallsEmitter(t)
	c2 := openedCapture(em2)
	c2.accRes = c.accRes
	c2.emitEvent(Usage{FreshInput: 1}, true)
	if ops, _ := attr(onlyRecord(t, logger2), "acct.ops"); strings.Contains(ops.AsString(), "applied_call") {
		t.Errorf("acct.ops = %q, want no applied_call", ops.AsString())
	}
}

// callMaker is a component that reports one model call on its report, as extract_llm does.
type callMaker struct{}

func (callMaker) Name() string                 { return "callmaker" }
func (callMaker) Enabled(*components.Ctx) bool { return true }
func (callMaker) Reformat(_ *bschemas.BifrostChatRequest, rep *components.Report, c *components.Ctx) error {
	rep.Calls = []components.ModelCall{{Component: "extract_llm", Model: "claude-3", PromptTokens: 20, CompletionTokens: 4,
		Reason: components.ReasonInline, ParentRequestID: c.RequestID, Status: 200}}
	return nil
}

// A call that the pipeline makes is reported once in every mode. Observe mode runs the pipeline off-path on a
// copy, and the request path gets the zero trace, so the off-path job must send the events (#1844).
func TestEveryModeSendsOneCallEventForTheRunsCall(t *testing.T) {
	for _, mode := range []components.Mode{components.ModeSync, components.ModeObserve} {
		t.Run(string(mode), func(t *testing.T) {
			em, logger := newCallsEmitter(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"ok":true}`))
			}))
			defer up.Close()
			h := New(components.NewPipeline([]components.Component{callMaker{}}, nil), store.NewMemory(store.Options{}), nil,
				Options{OpenAIUpstream: up.URL, AnthropicUpstream: up.URL, Mode: mode, Events: em})
			defer h.Close()
			srv := httptest.NewServer(h.Mux())
			defer srv.Close()
			body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hello there"}]}`
			resp, err := http.Post(srv.URL+"/openai/v1/chat/completions", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()

			isCall := func() (n int) {
				for _, r := range logger.all() {
					if _, ok := attr(r, "call.reason"); ok {
						n++
					}
				}
				return n
			}
			testutil.WaitFor(t, "the call event", func() bool { return isCall() >= 1 })
			if n := isCall(); n != 1 {
				t.Errorf("got %d call events, want 1", n)
			}
		})
	}
}

// newCallsEmitterWithThreadKind is newCallsEmitter plus cgevents.ThreadKindExtra() (context-
// guru#1916), the declaration proxyapp/eventsexport.Start makes on a real Emitter. Without it
// WithExtra's own undeclared-key rule drops x.context-guru.thread_kind silently.
func newCallsEmitterWithThreadKind(t *testing.T) (*acevents.Emitter, *capturingLogger) {
	t.Helper()
	logger := &capturingLogger{}
	hasher, err := acevents.NewHasher(make([]byte, 32), "k1")
	if err != nil {
		t.Fatal(err)
	}
	producer, err := acevents.NewProducer("0123456789abcdef0123456789abcdef", "context-guru", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	em, err := acevents.New(logger, hasher, producer, acevents.WithNames(cgevents.Names()), cgevents.ThreadKindExtra())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Close)
	return em, logger
}

// TestEmitCallsSetsThreadKindExtra checks sendRunCalls (c.emitCalls) sets x.context-guru.
// thread_kind (context-guru#1916) on each call event, from that call's own ParentThread.
func TestEmitCallsSetsThreadKindExtra(t *testing.T) {
	em, logger := newCallsEmitterWithThreadKind(t)
	c := &capture{events: em, tenant: "acme", project: "proj1", start: time.Now()}
	c.emitCalls(apply.Trace{Session: "s1", Run: &components.RunReport{Components: []components.Report{
		{Component: "extract_llm", Calls: []components.ModelCall{
			{ID: "in1", Reason: components.ReasonInline, Model: "claude-3", PromptTokens: 10, ParentThread: ""}}},
		{Component: "cache_aware_summarizer", Calls: []components.ModelCall{
			{ID: "late1", Reason: components.ReasonDeferred, Model: "claude-3", CompletionTokens: 5, ParentThread: "a:sub-1"}}},
	}}})

	// call.id is a keyed hash (events' own id_hash), so this test reads the two records in RunCalls'
	// own order instead: the "in1" (main thread) call first, the report order RunModelCalls keeps,
	// then the "late1" (agent thread) call.
	recs := logger.all()
	if len(recs) != 2 {
		t.Fatalf("got %d call records, want 2", len(recs))
	}
	want := []string{cgevents.ThreadKindMain, cgevents.ThreadKindAgent}
	for i, w := range want {
		got, ok := attr(recs[i], "x.context-guru.thread_kind")
		if !ok || got.AsString() != w {
			t.Errorf("record %d thread_kind = %v (present %v), want %q", i, got, ok, w)
		}
	}
}
