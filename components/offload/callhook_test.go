package offload

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/store"
)

// hookLog records the calls a host's CallRecordHook got.
type hookLog struct {
	mu    sync.Mutex
	calls []components.ModelCall
}

func (h *hookLog) hook(session string, c components.ModelCall) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, c)
}

func (h *hookLog) all() []components.ModelCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]components.ModelCall(nil), h.calls...)
}

// With a hook, each late call is booked once when its record is written, also past the detail cap (an
// overflow row) and a billed-elsewhere call on a full list. The request that takes the record gets the rows
// marked EventSent and SpendBooked (a hook that books both), so accrec.LateCalls and accrec.LateSpendOps book nothing again (#2600 option B).
func TestCallRecordHookBooksEachLateCallOnce(t *testing.T) {
	st := store.NewMemory(store.Options{})
	log := &hookLog{}
	origin := callOrigin{RequestID: "r1", Hook: log.hook, Books: components.CallBooking{Event: true, Spend: true}}
	const session = "hook-1"
	n := maxDeferredCallDetails + 2
	for i := 0; i < n; i++ {
		ctx, sink := cheapmodel.WithDetachedSink(context.Background())
		cheapmodel.ReplayUsage(ctx, "claude-x", 100, 10, 0, 0)
		deferUsageAs(origin, st, session, "cache_aware_summarizer", "prefix_ask", "turn", 5, sink, false, fmt.Sprintf("h-%d", i))
	}
	bctx, bsink := cheapmodel.WithDetachedSink(context.Background())
	cheapmodel.ReplayUsage(bctx, "claude-x", 50, 0, 0, 0)
	deferUsageAs(origin, st, session, "cache_aware_summarizer", "prefix_ask", "keepalive_substitute_billed", 5, bsink, true, "billed")

	got := log.all()
	if len(got) != n+1 {
		t.Fatalf("hook got %d calls, want %d", len(got), n+1)
	}
	for i, c := range got[:n] {
		if c.ID != fmt.Sprintf("h-%d", i) || c.PromptTokens != 100 || c.EventSent || c.SpendBooked || c.Reason != components.ReasonDeferred {
			t.Errorf("hook call %d = %+v", i, c)
		}
	}
	if !got[n].BilledElsewhere {
		t.Errorf("the billed-elsewhere call = %+v", got[n])
	}
	// The billed-elsewhere call gets no event (#1844): the ping it replaced already has the one event for it.
	evs := accrec.LateCalls(got, accrec.LateCallIn{})
	ops, _ := accrec.LateSpendOps(got, nil, time.Now())
	if len(evs) != n || len(ops) != n {
		t.Errorf("the hook side books %d events and %d spends, want %d and %d", len(evs), len(ops), n, n)
	}

	var rep components.Report
	takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: session, Store: st}, &rep)
	if len(rep.Calls) == 0 {
		t.Fatal("the record still reaches the next request")
	}
	for _, c := range rep.Calls {
		if !c.EventSent || !c.SpendBooked {
			t.Errorf("row %s is not marked booked", c.ID)
		}
	}
	if evs := accrec.LateCalls(rep.Calls, accrec.LateCallIn{}); len(evs) != 0 {
		t.Errorf("the next request sends %d booked calls again", len(evs))
	}
	if ops, _ := accrec.LateSpendOps(rep.Calls, nil, time.Now()); len(ops) != 0 {
		t.Errorf("the next request books %d booked spends again", len(ops))
	}
}

// With no hook, nothing is marked: the next request books the calls, as before.
func TestNoHookLeavesTheCallsToTheNextRequest(t *testing.T) {
	st := store.NewMemory(store.Options{})
	deferBilled(t, st, "nohook-1", "n1", 100)
	var rep components.Report
	takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: "nohook-1", Store: st}, &rep)
	if len(rep.Calls) != 1 || rep.Calls[0].EventSent || rep.Calls[0].SpendBooked || len(accrec.LateCalls(rep.Calls, accrec.LateCallIn{})) != 1 {
		t.Errorf("calls = %+v", rep.Calls)
	}
}

// The hook on the request's context reaches the detached summary when it ends, with no next request.
func TestCallRecordHookReachesADetachedSummary(t *testing.T) {
	t.Cleanup(cheapmodel.SnapshotUsageForTest()) // the host model adds to the process totals the cost gate reads
	s := newCacheAware(t, caBaseCfg+"instruction_role: auto\n")
	asker := &hostAsker{turnStash: turnStash{out: "<summary>explored the handler via prefix ask.</summary>"}}
	ctx := caCtxNoModel("hook-detached", asker)
	ctx.RequestID = "r7"
	log := &hookLog{}
	ctx.Ctx = components.WithCallRecordHook(ctx.Ctx, log.hook, components.CallBooking{Event: true, Spend: true})
	in := caFixture()
	_, start, end := summarizeSpan(in, 1, s.keepLastTurns, nil)
	end = retreatPastLastToolExchange(in, nil, start, end)
	asker.put(end - 1)
	req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), in...)}
	var rep components.Report
	if _, err := s.Offload(req, &rep, ctx); err != nil {
		t.Fatal(err)
	}
	asker.put(len(in))
	ResolveDeferredCacheAwareSummary(ctx.Session, ctx.Thread)
	if !WaitForSummaryForTest(convKey(ctx), 5*time.Second) {
		t.Fatal("the detached call did not end")
	}
	got := log.all()
	if len(got) != 1 || got[0].ParentRequestID != "r7" || got[0].PromptTokens != 30 || got[0].Reason != components.ReasonDeferred {
		t.Fatalf("hook calls = %+v, want the one detached summary", got)
	}
}

// deferBilled writes one billed late call of session to st, with id, and no hook.
func deferBilled(t *testing.T, st store.Store, session, id string, in int) {
	t.Helper()
	ctx, sink := cheapmodel.WithDetachedSink(context.Background())
	cheapmodel.ReplayUsage(ctx, "claude-x", in, 10, 0, 0)
	deferUsageAs(callOrigin{RequestID: "r1"}, st, session, "cache_aware_summarizer", "prefix_ask", "turn", 5, sink, false, id)
}

// A full detail list does not lose money: a billed call past the cap goes into an overflow row, so the rows
// hold every billed token of the record's totals. A billed-elsewhere call past the cap carries no money and
// keeps no row.
func TestFullDetailListMergesBilledCallsIntoAnOverflowRow(t *testing.T) {
	st := store.NewMemory(store.Options{})
	const session = "overflow-1"
	for i := 0; i < maxDeferredCallDetails+3; i++ {
		deferBilled(t, st, session, fmt.Sprintf("o-%d", i), 100+i)
	}
	bctx, bsink := cheapmodel.WithDetachedSink(context.Background())
	cheapmodel.ReplayUsage(bctx, "claude-x", 999, 0, 0, 0)
	deferUsageAs(callOrigin{}, st, session, "cache_aware_summarizer", "prefix_ask", "keepalive_substitute_billed", 5, bsink, true, "billed")
	var rep components.Report
	takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: session, Store: st}, &rep)
	if len(rep.Calls) != maxDeferredCallDetails+1 {
		t.Fatalf("rows = %d, want %d and one overflow row", len(rep.Calls), maxDeferredCallDetails)
	}
	var sum, want int64
	for i := 0; i < maxDeferredCallDetails+3; i++ {
		want += int64(100 + i)
	}
	for _, c := range rep.Calls {
		sum += c.PromptTokens
		if c.ID == "billed" {
			t.Error("a billed-elsewhere call past the cap kept a row")
		}
	}
	if sum != want {
		t.Errorf("rows hold %d input tokens, want every billed token %d", sum, want)
	}
}

// The overflow rows stay bounded: one per component, model, reason and booked value, at most maxOverflowRows.
func TestOverflowRowsAreBounded(t *testing.T) {
	calls := make([]deferredCall, maxDeferredCallDetails)
	for i := 0; i < 50; i++ {
		calls = mergeOverflow(calls, deferredCall{Component: fmt.Sprintf("c%d", i), Model: "m", In: 1})
	}
	if len(calls) != maxDeferredCallDetails+maxOverflowRows {
		t.Fatalf("rows = %d, want %d", len(calls), maxDeferredCallDetails+maxOverflowRows)
	}
	in := 0
	for _, c := range calls[maxDeferredCallDetails:] {
		in += c.In
	}
	if in != 50 {
		t.Errorf("overflow rows hold %d tokens, want 50", in)
	}
}

// The hook also reaches the keeper's summary substitute, through the context of the request that registered
// it. A committed substitute is booked with BilledElsewhere, so it gets no call event at all (#1844): the
// ping it replaced already has the one event for it.
func TestCallRecordHookReachesTheKeepAliveSubstitute(t *testing.T) {
	t.Cleanup(cheapmodel.SnapshotUsageForTest()) // the host model adds to the process totals the cost gate reads
	s := newCacheAware(t, substituteCfg)
	ctx := caCtxNoModel("hook-substitute", &usageAsker{fakePrefixAsker{out: "<summary>ok</summary>"}})
	ctx.RequestID = "r5"
	ctx.CacheTTLMs, ctx.IdleMs = 5*60*1000, 30*1000
	log := &hookLog{}
	ctx.Ctx = components.WithCallRecordHook(ctx.Ctx, log.hook, components.CallBooking{Event: true, Spend: true})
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
	got := log.all()
	if len(got) != 1 || !got[0].BilledElsewhere || got[0].ParentRequestID != "r5" {
		t.Fatalf("hook calls = %+v", got)
	}
	if evs := accrec.LateCalls(got, accrec.LateCallIn{}); len(evs) != 0 {
		t.Errorf("events = %+v, want none: the ping already has the one event for this call", evs)
	}
}

// A hook that books the event only (the context-guru proxy) marks the row EventSent only: the next request
// sends no event for it, and still books its spend (#1870 review).
func TestAnEventOnlyHookLeavesTheSpendToTheNextRequest(t *testing.T) {
	st := store.NewMemory(store.Options{})
	log := &hookLog{}
	origin := callOrigin{RequestID: "r1", Hook: log.hook, Books: components.CallBooking{Event: true}}
	ctx, sink := cheapmodel.WithDetachedSink(context.Background())
	cheapmodel.ReplayUsage(ctx, "claude-x", 100, 10, 0, 0)
	deferUsageAs(origin, st, "hook-event-only", "cache_aware_summarizer", "prefix_ask", "turn", 5, sink, false, "e1")
	if len(log.all()) != 1 {
		t.Fatalf("hook calls = %d, want 1", len(log.all()))
	}
	var rep components.Report
	takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: "hook-event-only", Store: st}, &rep)
	if len(rep.Calls) != 1 || !rep.Calls[0].EventSent || rep.Calls[0].SpendBooked {
		t.Fatalf("calls = %+v, want EventSent only", rep.Calls)
	}
	if evs := accrec.LateCalls(rep.Calls, accrec.LateCallIn{}); len(evs) != 0 {
		t.Errorf("the next request sends %d events again", len(evs))
	}
	if ops, _ := accrec.LateSpendOps(rep.Calls, nil, time.Now()); len(ops) != 1 {
		t.Errorf("the next request books %d spends, want 1", len(ops))
	}
}

// An overflow row reports how many calls it holds (ModelCall.Merged).
func TestAnOverflowRowReportsItsMergedCount(t *testing.T) {
	st := store.NewMemory(store.Options{})
	for i := 0; i < maxDeferredCallDetails+3; i++ {
		deferBilled(t, st, "merged-1", fmt.Sprintf("m-%d", i), 10)
	}
	var rep components.Report
	takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: "merged-1", Store: st}, &rep)
	merged := 0
	for _, c := range rep.Calls {
		merged += c.Merged
	}
	if last := rep.Calls[len(rep.Calls)-1]; last.Merged != 3 || merged != 3 {
		t.Errorf("merged counts = %d (last row %d), want 3 on the overflow row", merged, last.Merged)
	}
}

// A last-resort merge never mixes booking marks (#1870 round 2): with every overflow row EventSent, a call that
// no hook booked (observe mode's off-path run) gets a row of its own, so its event is still sent at the next
// request. The rows stay bounded.
func TestTheLastResortMergeKeepsBookingMarksApart(t *testing.T) {
	calls := make([]deferredCall, maxDeferredCallDetails)
	for i := 0; i < maxOverflowRows+3; i++ {
		calls = mergeOverflow(calls, deferredCall{ID: fmt.Sprintf("s-%d", i), Component: fmt.Sprintf("c%d", i), Model: "m", In: 1, EventSent: true})
	}
	if len(calls) != maxDeferredCallDetails+maxOverflowRows {
		t.Fatalf("rows = %d, want %d", len(calls), maxDeferredCallDetails+maxOverflowRows)
	}
	calls = mergeOverflow(calls, deferredCall{ID: "plain", Component: "other", Model: "m", In: 7})
	calls = mergeOverflow(calls, deferredCall{ID: "plain-2", Component: "other-2", Model: "m", In: 5})
	if len(calls) != maxDeferredCallDetails+maxOverflowRows+1 {
		t.Fatalf("rows = %d, want one more row for the unmarked calls", len(calls))
	}
	for _, c := range calls[maxDeferredCallDetails : len(calls)-1] {
		if !c.EventSent {
			t.Errorf("an unmarked call merged into marked row %+v", c)
		}
	}
	plain := calls[len(calls)-1]
	if plain.EventSent || plain.SpendBooked || plain.In != 12 || plain.Overflow != 2 {
		t.Errorf("the unmarked row = %+v, want both unmarked calls (12 tokens, 2 calls)", plain)
	}
	// The next request still sends the unmarked row's event, and skips the marked rows.
	rows := calls[maxDeferredCallDetails:]
	for i := range rows {
		rows[i].Reason = components.ReasonDeferred
	}
	if evs := accrec.LateCalls(callsOfRecord(deferredUsage{Calls: rows}, nil), accrec.LateCallIn{}); len(evs) != 1 || evs[0].ID != "plain" {
		t.Errorf("events = %+v, want the unmarked row only", evs)
	}
	// Every mark set gets at most one extra row, and a later call of that set merges into it (rule 3 for a rule-4
	// row): the record ends at exactly the bound, 11 rows.
	for i, m := range []deferredCall{{SpendBooked: true}, {EventSent: true, SpendBooked: true}, {SpendBooked: true}, {SpendBooked: true}} {
		m.ID, m.Component, m.In = fmt.Sprintf("x-%d", i), fmt.Sprintf("x%d", i), 1
		calls = mergeOverflow(calls, m)
	}
	if want := maxDeferredCallDetails + maxOverflowRows + bookingMarkSets - 1; len(calls) != want || want != 11 {
		t.Fatalf("rows = %d, want exactly %d (11)", len(calls), want)
	}
	for _, c := range calls[maxDeferredCallDetails:] {
		if c.SpendBooked && !c.EventSent && c.Overflow != 3 {
			t.Errorf("the {SpendBooked} row holds %d calls, want 3", c.Overflow)
		}
	}
}
