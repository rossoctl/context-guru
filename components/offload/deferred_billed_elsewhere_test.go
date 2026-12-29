package offload

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/store"
)

// #455: a detail-only deferral (a call another record already bills) still produces its
// extraction_calls row on the next turn, but is NOT replayed into that turn's LLM-cost ledger.
// An ordinary deferral still is.
func TestDeferDetailOnlyListsTheCallButDoesNotBillItAgain(t *testing.T) {
	for _, tc := range []struct {
		name       string
		detailOnly bool
		wantCalls  int64 // calls the next turn's ledger sink sees
	}{
		{"detail only", true, 0},
		{"ordinary", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.NewMemory(store.Options{MaxEntries: 50})
			callCtx, callSink := cheapmodel.WithDetachedSink(context.Background())
			cheapmodel.ReplayUsage(callCtx, "claude-sonnet-5", 281, 683, 0, 43400)
			if tc.detailOnly {
				deferDetailOnly(callOrigin{}, st, "s1", "cache_aware_summarizer", "prefix_ask", "keepalive_substitute", 12, callSink)
			} else {
				deferUsage(callOrigin{}, st, "s1", "cache_aware_summarizer", "prefix_ask", "keepalive_substitute", 12, callSink)
			}

			turnSink := &cheapmodel.Sink{}
			c := &components.Ctx{Ctx: cheapmodel.WithSink(context.Background(), turnSink), Session: "s1", Store: st}
			rep := &components.Report{}
			takeDeferredUsage(c, rep)
			if len(rep.Calls) != 1 || rep.Calls[0].Strategy != "prefix_ask/keepalive_substitute" ||
				rep.Calls[0].CacheRead != 43400 {
				t.Fatalf("want one detail row for the call, got %+v", rep.Calls)
			}
			if rep.Calls[0].BilledElsewhere != tc.detailOnly {
				t.Fatalf("the reported call has BilledElsewhere = %v, want %v: a host that books spend operations would book it twice",
					rep.Calls[0].BilledElsewhere, tc.detailOnly)
			}
			if calls, _, _ := turnSink.Totals(); calls != tc.wantCalls {
				t.Fatalf("next turn's ledger saw %d calls, want %d", calls, tc.wantCalls)
			}
		})
	}
}

// #1844 live bug: a keep-alive ping committed on context-guru v0.7.23 wrote a deferredCall row with
// BilledElsewhere but no Reason, ID, ParentRequestID or ParentThread -- those fields did not exist on
// deferredCall yet at that version (added later by #1845/#1859). Cortex's state store is a SQLite file
// that survives a process restart, so a context-guru bump between the ping and the next real request can
// swap in a binary whose takeDeferredUsage reads that same old row: BilledElsewhere round-trips through
// the JSON unchanged, but Reason/ID/parent come back as Go zero values because the keys were simply
// absent.
//
// This test writes exactly that old shape straight into the store (bypassing deferUsageAs, which today
// always fills Reason/ID/parent) and proves #1878's fix covers it too: CallOps, LateSpendOps and
// LateCalls all key their BilledElsewhere skip on the field itself, never on Reason being set, so a call
// that predates Reason gets neither a spend nor an event, same as a same-version BilledElsewhere call.
func TestAnOldPreReasonBilledElsewhereRecordStillGetsNoEventOrSpend(t *testing.T) {
	st := store.NewMemory(store.Options{MaxEntries: 50})
	old := deferredUsage{Model: "claude-x", Calls: []deferredCall{{
		Model: "claude-x", Component: "cache_aware_summarizer", Path: "prefix_ask",
		Trigger: "keepalive_substitute_billed", CacheRead: 5000, BilledElsewhere: true,
		// Reason, ID, ParentRequestID and ParentThread are intentionally left zero: the old writer
		// never had these fields.
	}}}
	b, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	st.Put(store.UsagePrefix+"old-session", b)

	var rep components.Report
	takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: "old-session", Store: st}, &rep)
	if len(rep.Calls) != 1 {
		t.Fatalf("want one replayed row, got %+v", rep.Calls)
	}
	c := rep.Calls[0]
	if !c.BilledElsewhere || c.Reason != "" || c.ID != "" || c.ParentRequestID != "" || c.ParentThread != "" {
		t.Fatalf("row = %+v, want BilledElsewhere true and Reason/ID/parent empty (the old shape)", c)
	}

	if evs := accrec.LateCalls(rep.Calls, accrec.LateCallIn{}); len(evs) != 0 {
		t.Errorf("LateCalls = %+v, want none", evs)
	}
	run := &components.RunReport{Components: []components.Report{{Component: "cache_aware_summarizer", Calls: rep.Calls}}}
	if evs := accrec.RunCalls(run, accrec.LateCallIn{}); len(evs) != 0 {
		t.Errorf("RunCalls = %+v, want none: this is the path sendRunCalls uses in production", evs)
	}
	ops, _, _ := accrec.CallOps(rep.Calls, nil, time.Now())
	if len(ops) != 0 {
		t.Errorf("CallOps = %+v, want none", ops)
	}
	lateOps, _ := accrec.LateSpendOps(rep.Calls, nil, time.Now())
	if len(lateOps) != 0 {
		t.Errorf("LateSpendOps = %+v, want none", lateOps)
	}
}
