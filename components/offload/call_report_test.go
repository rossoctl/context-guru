package offload

import (
	"context"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/store"
)

// A late call keeps its op id, its parent request and thread, its reason and its 1-hour write, from the
// moment the call ends to the report of the request that takes it (#1844).
func TestLateCallCarriesIDParentAndReason(t *testing.T) {
	for _, tc := range []struct {
		name       string
		trigger    string
		afterError bool
		want       string
	}{
		{"detached turn", "turn", false, components.ReasonDeferred},
		{"cold deferral", "cold_deferred", false, components.ReasonDeferred},
		{"after a failed parent", "turn", true, components.ReasonRetryAfterError},
		{"keep-alive substitute", "keepalive_substitute", false, components.ReasonSubstitute},
		{"keep-alive substitute after an error stays a substitute", "keepalive_substitute", true, components.ReasonSubstitute},
		{"sweep question as a ping", "keepalive_ping", false, components.ReasonSubstitute},
		{"warm sweep question", "warm_question", false, components.ReasonDeferred},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.NewMemory(store.Options{MaxEntries: 50})
			parent := &components.Ctx{Ctx: context.Background(), Session: "s1", Thread: "sub-7", RequestID: "r42"}
			if tc.afterError {
				parent = markAfterError(parent)
			}
			callCtx, callSink := cheapmodel.WithDetachedSink(context.Background())
			cheapmodel.ReplayUsage(callCtx, "claude-sonnet-5", 100, 50, 900, 4000)
			deferUsage(originOf(parent), st, "s1", "cache_aware_summarizer", "prefix_ask", tc.trigger, 12, callSink)

			next := &components.Ctx{Ctx: context.Background(), Session: "s1", Store: st}
			rep := &components.Report{}
			takeDeferredUsage(next, rep)
			if len(rep.Calls) != 1 {
				t.Fatalf("want one call, got %+v", rep.Calls)
			}
			c := rep.Calls[0]
			if c.ParentRequestID != "r42" || c.ParentThread != "sub-7" || c.Reason != tc.want {
				t.Errorf("call = %+v, want parent r42/sub-7 and reason %s", c, tc.want)
			}
			if c.ID == "" || c.ID[:len("call:r42:cache_aware_summarizer:")] != "call:r42:cache_aware_summarizer:" {
				t.Errorf("id = %q", c.ID)
			}
		})
	}
}

func TestOriginOfAndMarkAfterErrorNilSafe(t *testing.T) {
	if o := originOf(nil); o != (callOrigin{}) {
		t.Errorf("origin of nil = %+v", o)
	}
	if markAfterError(nil) != nil {
		t.Error("markAfterError(nil) must stay nil")
	}
	c := &components.Ctx{Ctx: context.Background(), RequestID: "r1", Thread: "t"}
	m := markAfterError(c)
	if originOf(c).AfterError {
		t.Error("marking a copy changed the original")
	}
	if o := originOf(m); !o.AfterError || o.RequestID != "r1" || o.Thread != "t" {
		t.Errorf("origin of the marked copy = %+v", o)
	}
}

// usageStash is turnStash whose answer is billed into the ambient sink, as the host's prefix asker does.
type usageStash struct{ turnStash }

func (a *usageStash) AskCovered(ctx context.Context, k string, count int, h string, q string) (string, components.PrefixUsage, error) {
	out, u, err := a.turnStash.AskCovered(ctx, k, count, h, q)
	if err == nil {
		cheapmodel.ReplayUsage(ctx, "claude-sonnet-5", 10, 20, 0, 1000)
	}
	return out, u, err
}

// The whole path: a request commissions a summary, the host resolves the deferral when the request ends, and the
// next request reports the call with its id, its parent request and thread, and why it ran. A failed parent
// makes the reason retry_after_error (#1844).
func TestSummaryCallIsReportedWithItsParentAndReason(t *testing.T) {
	for _, tc := range []struct {
		name       string
		afterError bool
		want       string
	}{
		{"parent answered", false, components.ReasonDeferred},
		{"parent failed", true, components.ReasonRetryAfterError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCacheAware(t, caBaseCfg+"instruction_role: auto\n")
			asker := &usageStash{turnStash: turnStash{out: "<summary>explored the handler via prefix ask.</summary>"}}
			ctx := caCtxNoModel("ca-call-report-"+tc.name, asker)
			ctx.RequestID, ctx.Thread = "r77", "sub-3"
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
				t.Fatalf("the commission was not held (gates %v, events %v): the test would not reach the resolve", rep.Gates, rep.Events)
			}
			asker.put(len(in))
			ResolveDeferredCacheAwareSummaryAfter(ctx.Session, ctx.Thread, tc.afterError)
			testutil.WaitFor(t, "the detached call records its usage", func() bool {
				_, ok := loadCheckpoint(ctx)
				return ok
			})

			next := &components.Ctx{Ctx: context.Background(), Session: ctx.Session, Store: ctx.Store}
			var nrep components.Report
			takeDeferredUsage(next, &nrep)
			if len(nrep.Calls) != 1 {
				t.Fatalf("want one reported call, got %+v", nrep.Calls)
			}
			c := nrep.Calls[0]
			if c.ID == "" || c.ParentRequestID != "r77" || c.ParentThread != "sub-3" || c.Reason != tc.want {
				t.Errorf("call = %+v, want parent r77/sub-3, reason %s", c, tc.want)
			}
		})
	}
}

// The sweep question: only the one that replaced the ping is billed elsewhere (the keeper books it on the ping
// row). One that did not touch the cache goes out as an ordinary ping, so nothing else books it (#1844).
func TestSweepQuestionIsBilledElsewhereOnlyWhenItReplacedThePing(t *testing.T) {
	for _, tc := range []struct {
		name        string
		substituted bool
		warm        bool
		wantBilled  bool
		wantReason  string
	}{
		{"replaced the ping", true, false, true, components.ReasonSubstitute},
		{"did not touch the cache", false, false, false, components.ReasonSubstitute},
		{"warm question", false, true, false, components.ReasonDeferred},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.NewMemory(store.Options{MaxEntries: 50})
			callCtx, callSink := cheapmodel.WithDetachedSink(context.Background())
			cheapmodel.ReplayUsage(callCtx, "claude-sonnet-5", 100, 50, 0, 4000)
			cand := &sweepPingCandidate{ctx: &components.Ctx{Ctx: context.Background(), Session: "s1", RequestID: "r3", Store: st}, warm: tc.warm}
			cand.deferBilling(callSink, 5, tc.substituted)
			var rep components.Report
			takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: "s1", Store: st}, &rep)
			if len(rep.Calls) != 1 || rep.Calls[0].BilledElsewhere != tc.wantBilled || rep.Calls[0].Reason != tc.wantReason {
				t.Fatalf("calls = %+v, want BilledElsewhere %v, reason %s", rep.Calls, tc.wantBilled, tc.wantReason)
			}
		})
	}
}
