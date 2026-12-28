package offload

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant/host/providerfacts"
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
	if o := originOf(nil); o.RequestID != "" || o.Thread != "" || o.AfterError || o.Hook != nil {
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

			// The checkpoint names the call that wrote it, and a later request that splices the summary reports
			// that call (Report.AppliedCall), so its rewrite can name it (acct.ops[].applied_call).
			if cp, _ := loadCheckpoint(ctx); cp.CallID != c.ID {
				t.Errorf("checkpoint call id = %q, want the reported call's %q", cp.CallID, c.ID)
			}
			later := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), in...)}
			var lrep components.Report
			if _, err := s.Offload(later, &lrep, ctx); err != nil {
				t.Fatalf("later Offload: %v", err)
			}
			if len(later.Input) >= len(in) {
				t.Fatalf("the later request did not splice the summary (gates %v)", lrep.Gates)
			}
			if lrep.AppliedCall != c.ID {
				t.Errorf("AppliedCall = %q, want %q", lrep.AppliedCall, c.ID)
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

// A committed keep-alive substitute names its call on the checkpoint, with the id of its deferred record, so a
// later splice of that summary names the same call.
func TestSubstituteCheckpointNamesItsCall(t *testing.T) {
	s := newCacheAware(t, substituteCfg)
	ctx := caCtxNoModel("ca-substitute-call-id", &usageAsker{fakePrefixAsker{out: "<summary>ok</summary>"}})
	ctx.RequestID = "r5"
	ctx.CacheTTLMs, ctx.IdleMs = 5*60*1000, 30*1000
	t.Cleanup(func() { ClearKeepAliveCandidate(ctx.Session) })
	req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), caFixture()...)}
	var rep components.Report
	if _, err := s.Offload(req, &rep, ctx); err != nil {
		t.Fatal(err)
	}
	dispatch, _, _, ok := KeepAliveSubstitute(ctx.Session)
	if !ok {
		t.Fatal("no keep-alive candidate registered")
	}
	if res := dispatch(5 * time.Second); !res.Committed {
		t.Fatalf("the substitute did not commit: %q", res.Reason)
	}
	cp, ok := loadCheckpoint(ctx)
	if !ok || cp.CallID == "" {
		t.Fatalf("checkpoint = %+v, want a call id", cp)
	}
	next := &components.Ctx{Ctx: context.Background(), Session: ctx.Session, Store: ctx.Store}
	var nrep components.Report
	takeDeferredUsage(next, &nrep)
	if len(nrep.Calls) != 1 || nrep.Calls[0].ID != cp.CallID || !nrep.Calls[0].BilledElsewhere || nrep.Calls[0].ParentRequestID != "r5" {
		t.Errorf("calls = %+v, want one billed-elsewhere call of parent r5 with id %q", nrep.Calls, cp.CallID)
	}
}

// usageAsker is fakePrefixAsker plus a billed usage on the call's sink, so the call leaves a deferred record.
type usageAsker struct{ fakePrefixAsker }

func (a *usageAsker) Ask(ctx context.Context, session, ask string) (string, components.PrefixUsage, error) {
	out, u, err := a.fakePrefixAsker.Ask(ctx, session, ask)
	if err == nil {
		cheapmodel.ReplayUsage(ctx, "claude-sonnet-5", 10, 20, 0, 1000)
	}
	return out, u, err
}

// The detached context of a held keep-alive call keeps the parent request id, so the late call names its parent.
// The sweep question and the summary substitute both read it (originOf).
func TestHeldCandidatesKeepTheParentRequestID(t *testing.T) {
	c := &components.Ctx{Ctx: context.Background(), Session: "s1", Thread: "t1", RequestID: "r9", Store: store.NewMemory(store.Options{})}
	cand := (&ExtractSweep{}).snapshotCandidate(c, &bschemas.BifrostChatRequest{})
	if o := originOf(cand.ctx); o.RequestID != "r9" || o.Thread != "t1" {
		t.Errorf("sweep candidate origin = %+v, want r9/t1", o)
	}
}

// fillDeferredDetails puts a full detail list on the session's deferred record, so the next call's detail row
// cannot land (maxDeferredCallDetails).
func fillDeferredDetails(t *testing.T, st store.Store, session string) {
	t.Helper()
	u := deferredUsage{Model: "claude-sonnet-5"}
	for i := 0; i < maxDeferredCallDetails; i++ {
		u.Calls = append(u.Calls, deferredCall{Model: "claude-sonnet-5", In: 1, Component: "summarize", ID: "old"})
	}
	b, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	st.Put(store.UsagePrefix+session, b)
}

// A checkpoint names its call only when the call's detail row landed. A full detail list or a call that
// billed nothing writes no row, so the checkpoint names no call: a later splice must not name a call that no
// report holds.
func TestDetachedCheckpointNamesNoCallWhenTheRecordDidNotLand(t *testing.T) {
	for _, tc := range []struct {
		name  string
		full  bool
		usage bool
	}{
		{"detail list full", true, true},
		{"no usage", false, false},
		{"landed", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCacheAware(t, caBaseCfg+"instruction_role: auto\n")
			var asker components.PrefixAsker = &turnStash{out: "<summary>explored the handler via prefix ask.</summary>"}
			ts := asker.(*turnStash)
			if tc.usage {
				us := &usageStash{turnStash: turnStash{out: ts.out}}
				asker, ts = us, &us.turnStash
			}
			ctx := caCtxNoModel("ca-landed-"+tc.name, asker)
			ctx.RequestID = "r1"
			in := caFixture()
			_, start, end := summarizeSpan(in, 1, s.keepLastTurns, nil)
			end = retreatPastLastToolExchange(in, nil, start, end)
			ts.put(end - 1)
			req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), in...)}
			var rep components.Report
			if _, err := s.Offload(req, &rep, ctx); err != nil {
				t.Fatalf("Offload: %v", err)
			}
			if !deferralPending(convKey(ctx)) {
				t.Fatalf("the commission was not held (gates %v)", rep.Gates)
			}
			if tc.full {
				fillDeferredDetails(t, ctx.Store, ctx.Session) // after Offload: a request takes the record
			}
			ts.put(len(in))
			ResolveDeferredCacheAwareSummary(ctx.Session, ctx.Thread)
			testutil.WaitFor(t, "the detached call commits its checkpoint", func() bool {
				_, ok := loadCheckpoint(ctx)
				return ok
			})
			cp, _ := loadCheckpoint(ctx)
			landed := tc.usage && !tc.full
			if landed && cp.CallID == "" {
				t.Error("the record landed, want the checkpoint to name the call")
			}
			if !landed && cp.CallID != "" {
				t.Errorf("checkpoint names %q, want no call: the record did not land", cp.CallID)
			}
		})
	}
}

// The keep-alive substitute writes its checkpoint before its record. When the record cannot land, the id
// comes off the checkpoint again.
func TestSubstituteCheckpointNamesNoCallWhenTheRecordDidNotLand(t *testing.T) {
	s := newCacheAware(t, substituteCfg)
	ctx := caCtxNoModel("ca-substitute-full", &usageAsker{fakePrefixAsker{out: "<summary>ok</summary>"}})
	ctx.RequestID = "r5"
	ctx.CacheTTLMs, ctx.IdleMs = 5*60*1000, 30*1000
	t.Cleanup(func() { ClearKeepAliveCandidate(ctx.Session) })
	req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), caFixture()...)}
	var rep components.Report
	if _, err := s.Offload(req, &rep, ctx); err != nil {
		t.Fatal(err)
	}
	fillDeferredDetails(t, ctx.Store, ctx.Session)
	dispatch, _, _, ok := KeepAliveSubstitute(ctx.Session)
	if !ok {
		t.Fatal("no keep-alive candidate registered")
	}
	if res := dispatch(5 * time.Second); !res.Committed {
		t.Fatalf("the substitute did not commit: %q", res.Reason)
	}
	cp, ok := loadCheckpoint(ctx)
	if !ok || cp.SummaryMsg == "" {
		t.Fatalf("checkpoint = %+v, want the committed summary", cp)
	}
	if cp.CallID != "" {
		t.Errorf("checkpoint names %q, want no call: the detail list was full", cp.CallID)
	}
}

// The deferred record keeps the call's start, status and provider error class from its sink, and the report
// gives them back on the ModelCall (#1844).
func TestDeferredRecordKeepsTheCallOutcome(t *testing.T) {
	st := store.NewMemory(store.Options{MaxEntries: 50})
	callCtx, callSink := cheapmodel.WithDetachedSink(context.Background())
	cheapmodel.NoteResultForTest(callCtx, time.UnixMilli(1_700_000_000_000), cheapmodel.CallResult{
		Status: 400, Error: providerfacts.ProviderError{Type: "invalid_request_error", Class: "prompt_too_long", PromptTokens: 9, Limit: 8}})
	cheapmodel.ReplayUsage(callCtx, "claude-sonnet-5", 100, 0, 0, 0)
	if !deferUsageAs(callOrigin{RequestID: "r1"}, st, "s1", "cache_aware_summarizer", "prefix_ask", "turn", 5, callSink, false, "id-1") {
		t.Fatal("the record did not land")
	}
	var rep components.Report
	takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: "s1", Store: st}, &rep)
	if len(rep.Calls) != 1 {
		t.Fatalf("calls = %+v", rep.Calls)
	}
	c := rep.Calls[0]
	if c.ID != "id-1" || c.Status != 400 || c.Failure != "" || c.ProviderError.Class != "prompt_too_long" || c.ProviderError.PromptTokens != 9 ||
		!c.StartedAt.Equal(time.UnixMilli(1_700_000_000_000)) {
		t.Errorf("call = %+v", c)
	}
}

// A late call that failed and billed nothing writes its record (owner decision on #1855), so its call event
// says it was sent and failed. A call that billed nothing and did not fail writes none, as before.
func TestZeroUsageCallWritesARecordOnlyWhenItFailed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result cheapmodel.CallResult
		want   bool
	}{
		{"timeout", cheapmodel.CallResult{Failure: "upstream_timeout"}, true},
		{"4xx", cheapmodel.CallResult{Status: 400, Error: providerfacts.ProviderError{Type: "invalid_request_error", Class: "prompt_too_long", PromptTokens: 9, Limit: 8}}, true},
		{"5xx", cheapmodel.CallResult{Status: 529}, true},
		{"success", cheapmodel.CallResult{Status: 200}, false},
		{"never sent", cheapmodel.CallResult{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.NewMemory(store.Options{MaxEntries: 50})
			callCtx, callSink := cheapmodel.WithDetachedSink(context.Background())
			if tc.result != (cheapmodel.CallResult{}) {
				cheapmodel.NoteResultForTest(callCtx, time.UnixMilli(1_700_000_000_000), tc.result)
			}
			landed := deferUsageAs(callOrigin{RequestID: "r1"}, st, "s1", "cache_aware_summarizer", "prefix_ask", "turn", 7, callSink, false, "id-z")
			if landed != tc.want {
				t.Fatalf("landed = %v, want %v", landed, tc.want)
			}
			var rep components.Report
			takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: "s1", Store: st}, &rep)
			if !tc.want {
				if len(rep.Calls) != 0 {
					t.Errorf("calls = %+v, want none", rep.Calls)
				}
				return
			}
			if len(rep.Calls) != 1 {
				t.Fatalf("calls = %+v, want one", rep.Calls)
			}
			c := rep.Calls[0]
			if c.ID != "id-z" || !c.FailedUnbilled() || c.Status != tc.result.Status || c.Failure != string(tc.result.Failure) ||
				c.ProviderError != tc.result.Error || c.Reason != components.ReasonDeferred || c.ParentRequestID != "r1" {
				t.Errorf("call = %+v", c)
			}
		})
	}
}

// A failed call followed by a retry on the same sink that also billed nothing keeps the failure, and the
// record names the model the request asked for (#1844 Phase 2b).
func TestZeroUsageRetryAfterAFailureKeepsTheFailure(t *testing.T) {
	st := store.NewMemory(store.Options{MaxEntries: 50})
	callCtx, callSink := cheapmodel.WithDetachedSink(context.Background())
	cheapmodel.NoteResultForTest(callCtx, time.UnixMilli(1_700_000_000_000), cheapmodel.CallResult{Model: "claude-x", Status: 529})
	cheapmodel.NoteResultForTest(callCtx, time.UnixMilli(1_700_000_001_000), cheapmodel.CallResult{Model: "claude-x", Status: 200})
	if !deferUsageAs(callOrigin{RequestID: "r1"}, st, "s1", "cache_aware_summarizer", "prefix_ask", "turn", 7, callSink, false, "id-r") {
		t.Fatal("the failed call left no record")
	}
	var rep components.Report
	takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: "s1", Store: st}, &rep)
	if len(rep.Calls) != 1 || rep.Calls[0].Status != 529 || rep.Calls[0].Model != "claude-x" {
		t.Errorf("calls = %+v, want the 529 with model claude-x", rep.Calls)
	}
}
