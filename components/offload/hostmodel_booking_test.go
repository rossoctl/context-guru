package offload

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/store"
)

// hostModel is a host's own components.Model, as Cortex has one: it does not go through cheapmodel's
// clients, so it records each call itself with cheapmodel.BeginCall and End (#1844, one booking path).
type hostModel struct{ shrinkingModel }

func (m *hostModel) Complete(ctx context.Context, prompt string) (string, error) {
	call := cheapmodel.BeginCall(ctx, "claude-host")
	out, err := m.shrinkingModel.Complete(ctx, prompt)
	call.End(cheapmodel.CallOutcome{Status: 200, Usage: &cheapmodel.CallUsage{Fresh: 400, Output: 60, CacheRead: 2000}})
	return out, err
}

// An inline call through a host's own model: the report carries its tokens, id and reason, and CallOps books
// it once as a spend. It is no late call, so it gets no call event.
func TestHostModelInlineCallIsOneSpend(t *testing.T) {
	t.Cleanup(cheapmodel.SnapshotUsageForTest()) // the host model adds to the process totals the cost gate reads
	model := &hostModel{}
	e := newTimeoutTestComponent(t, model)
	original := strings.Repeat("2026-08-31T10:00:00Z INFO  worker: processed batch\n", 400)
	req := &bschemas.BifrostChatRequest{Input: []bschemas.ChatMessage{
		userMsg("Summarize the worker log and tell me if any batch failed."),
		toolResultMsg(original),
	}}
	c := &components.Ctx{Session: "host-inline", RequestID: "r5", Thread: "th-1", Store: store.NewMemory(store.Options{}),
		Ctx: context.Background(), Model: components.ModelSpec{Static: model, Incoming: model}}
	rep := &components.Report{Component: "extract_llm"}
	if _, err := e.Offload(req, rep, c); err != nil {
		t.Fatalf("Offload: %v", err)
	}
	if len(rep.Calls) == 0 {
		t.Fatal("no call was reported")
	}
	mc := rep.Calls[0]
	if mc.ID == "" || mc.Reason != components.ReasonInline || mc.PromptTokens != 400 || mc.CompletionTokens != 60 || mc.CacheRead != 2000 {
		t.Fatalf("call = %+v, want the host's tokens, an id and reason inline", mc)
	}
	ops, facts, _ := accrec.CallOps(rep.Calls, nil, time.Now())
	if len(ops) != len(rep.Calls) || facts.Calls[mc.ID].ID != mc.ID {
		t.Errorf("ops = %d for %d calls, facts %+v", len(ops), len(rep.Calls), facts.Calls)
	}
	if evs := accrec.LateCalls(rep.Calls, accrec.LateCallIn{}); len(evs) != 0 {
		t.Errorf("an inline call gave %d call events", len(evs))
	}
}

// hostAsker is a host's own PrefixAsker that records its call with BeginCall and End. status and err make
// it fail like a host transport would.
type hostAsker struct {
	turnStash
	status int
	err    error
}

func (a *hostAsker) AskCovered(ctx context.Context, k string, count int, h string, q string) (string, components.PrefixUsage, error) {
	call := cheapmodel.BeginCall(ctx, "claude-host")
	if a.err != nil {
		call.End(cheapmodel.CallOutcome{Status: a.status, Err: a.err,
			ErrorBody: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 9 > 8"}}`)})
		return "", components.PrefixUsage{}, a.err
	}
	out, u, err := a.turnStash.AskCovered(ctx, k, count, h, q)
	if err == nil {
		call.End(cheapmodel.CallOutcome{Status: 200, Usage: &cheapmodel.CallUsage{Fresh: 30, Output: 20, CacheRead: u.CacheRead}})
	} else {
		call.End(cheapmodel.CallOutcome{Err: err})
	}
	return out, u, err
}

// A detached summary through a host's own asker: the deferred record carries the host's tokens, id and
// reason, the next request reports it, and it gives one call event and no spend. A failed host call gives a
// failed call event with its error class.
func TestHostAskerDetachedCallIsOneLateCall(t *testing.T) {
	t.Cleanup(cheapmodel.SnapshotUsageForTest()) // the host model adds to the process totals the cost gate reads
	for _, tc := range []struct {
		name    string
		fail    bool
		outcome string
	}{{"answered", false, "sent"}, {"failed", true, "failed"}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCacheAware(t, caBaseCfg+"instruction_role: auto\n")
			asker := &hostAsker{turnStash: turnStash{out: "<summary>explored the handler via prefix ask.</summary>"}}
			if tc.fail {
				asker.status, asker.err = 400, errors.New("host transport: status 400")
			}
			ctx := caCtxNoModel("host-detached-"+tc.name, asker)
			ctx.RequestID = "r9"
			in := caFixture()
			_, start, end := summarizeSpan(in, 1, s.keepLastTurns, nil)
			end = retreatPastLastToolExchange(in, nil, start, end)
			asker.put(end - 1)
			req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), in...)}
			var rep components.Report
			if _, err := s.Offload(req, &rep, ctx); err != nil {
				t.Fatalf("Offload: %v", err)
			}
			if !deferralPending(convKey(ctx)) {
				t.Fatalf("the commission was not held (gates %v)", rep.Gates)
			}
			asker.put(len(in))
			ResolveDeferredCacheAwareSummary(ctx.Session, ctx.Thread)
			if !WaitForSummaryForTest(convKey(ctx), 5*time.Second) {
				t.Fatal("the detached call did not end")
			}
			next := &components.Ctx{Ctx: context.Background(), Session: ctx.Session, Store: ctx.Store}
			var nrep components.Report
			testutil.WaitFor(t, "the deferred record", func() bool {
				takeDeferredUsage(next, &nrep)
				return len(nrep.Calls) > 0
			})
			if len(nrep.Calls) != 1 {
				t.Fatalf("calls = %+v, want one", nrep.Calls)
			}
			mc := nrep.Calls[0]
			if mc.ID == "" || mc.ParentRequestID != "r9" || mc.Reason != components.ReasonDeferred || mc.Model != "claude-host" {
				t.Errorf("call = %+v", mc)
			}
			if !tc.fail && (mc.PromptTokens != 30 || mc.CompletionTokens != 20 || mc.CacheRead != 1000) {
				t.Errorf("tokens = %d/%d/%d, want the host's 30/20/1000", mc.PromptTokens, mc.CompletionTokens, mc.CacheRead)
			}
			if ops, _, _ := accrec.CallOps(nrep.Calls, nil, time.Now()); len(ops) != 0 {
				t.Errorf("a late call made %d spend ops", len(ops))
			}
			evs := accrec.LateCalls(nrep.Calls, accrec.LateCallIn{})
			if len(evs) != 1 || evs[0].ID != mc.ID || evs[0].Host.Fields.Outcome != tc.outcome {
				t.Fatalf("events = %+v, want one %s event for %s", evs, tc.outcome, mc.ID)
			}
			if tc.fail {
				f := evs[0].Host.Fields
				if f.Status == nil || *f.Status != 400 || f.Error == nil || f.Error.Class != "prompt_too_long" || f.Cost != nil || evs[0].UsagePresent {
					t.Errorf("failed event fields = %+v", f)
				}
			}
		})
	}
}
