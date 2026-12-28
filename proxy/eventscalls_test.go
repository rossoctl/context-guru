package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	acevents "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/components"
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
