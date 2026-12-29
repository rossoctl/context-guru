package offload

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// hostSweepAsker is a host's own PrefixAsker (Option B): it records each call on the call's sink with
// cheapmodel.BeginCall and End, as Cortex does, so the library has the question's tokens.
type hostSweepAsker struct{ inner *labelAsker }

func (a *hostSweepAsker) Ask(ctx context.Context, session, ask string) (string, components.PrefixUsage, error) {
	call := cheapmodel.BeginCall(ctx, "claude-sonnet-5")
	out, u, err := a.inner.Ask(ctx, session, ask)
	call.End(cheapmodel.CallOutcome{Status: 200, Usage: &cheapmodel.CallUsage{Fresh: 400 + u.Fresh, Output: 30 + u.Output,
		CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}})
	return out, u, err
}

// heldPanicStore panics on a read of the held answer only (putHeld, after the batch loop), so the
// question's deferred record can still be written.
type heldPanicStore struct {
	store.Store
	armed atomic.Bool
}

func (s *heldPanicStore) Get(k string) ([]byte, bool) {
	if s.armed.Load() && strings.HasPrefix(k, store.SweepHeldPrefix) {
		panic("boom in putHeld")
	}
	return s.Store.Get(k)
}

// The sweep's question has no request-path ("cold") call: it is asked only at a keep-alive ping, or after a
// warm request, so it is always a late call, reported through the deferred record (deferBilling), never an
// inline call. Its dollars reach exactly one record (#2600):
//   - it replaced the ping (it read the cache): BilledElsewhere. The keeper books it on the ping row, so no
//     spend op and no call event at all (#1844, "No replay event"): the ping's own event already is that
//     call.
//   - it did not touch the cache: reason substitute, one late spend (accrec.LateSpendOps) and one call event.
//   - a panic after the batch loop: no ping row gets it, so one late spend, not billed elsewhere.
//
// It never reaches CallOps: no request-path report lists it, and CallOps skips a late call.
func TestTheSweepQuestionReachesExactlyOneRecord(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cacheRead  int
		panicAfter bool
		wantBilled bool
		wantReason string
	}{
		{"replaced the ping", 19595, false, true, components.ReasonSubstitute},
		{"did not touch the cache", 0, false, false, components.ReasonSubstitute},
		{"panic after the batches", 19595, true, false, components.ReasonSubstitute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(cheapmodel.SnapshotUsageForTest())
			inner := &labelAsker{verdict: "drop", needed: "none"}
			inner.cacheRead = tc.cacheRead
			asker := &hostSweepAsker{inner: inner}
			st := &heldPanicStore{Store: newMemStore()}
			e := shippedSweep(t, "")
			session := "sweep-booking-" + strings.ReplaceAll(tc.name, " ", "-")
			key, _ := registered(t, e, session, asker, st, deepCandidates(1))
			dispatch, _, reason, ok := SweepPingSubstitute(key)
			if !ok {
				t.Fatalf("no question offered (reason %q)", reason)
			}
			st.armed.Store(tc.panicAfter)
			dispatch(time.Second, SweepPingWait{})
			st.armed.Store(false)

			var rep components.Report
			takeDeferredUsage(&components.Ctx{Ctx: context.Background(), Session: key, Store: st}, &rep)
			if key != thread.Key(session, "") || len(rep.Calls) != 1 {
				t.Fatalf("calls = %+v, want the one question", rep.Calls)
			}
			q := rep.Calls[0]
			if q.Component != "extract_llm_sweep" || q.BilledElsewhere != tc.wantBilled || q.Reason != tc.wantReason ||
				q.PromptTokens < 400 || q.CompletionTokens < 30 || q.ID == "" {
				t.Fatalf("question = %+v", q)
			}
			if ops, _, _ := accrec.CallOps(rep.Calls, nil, time.Now()); len(ops) != 0 {
				t.Errorf("CallOps booked %d spends for a late question", len(ops))
			}
			spends, _ := accrec.LateSpendOps(rep.Calls, nil, time.Now())
			evs := accrec.LateCalls(rep.Calls, accrec.LateCallIn{})
			switch {
			case tc.wantBilled && len(evs) != 0:
				t.Errorf("a question booked on the ping got %d call events, want none", len(evs))
			case !tc.wantBilled && (len(evs) != 1 || evs[0].ID != q.ID):
				t.Errorf("events = %+v, want one", evs)
			}
			switch {
			case tc.wantBilled && len(spends) != 0:
				t.Errorf("a question booked on the ping got %d late spends", len(spends))
			case !tc.wantBilled && (len(spends) != 1 || spends[0].Call.Usage.Input != int(q.PromptTokens)):
				t.Errorf("spends = %+v, want one with the question's tokens", spends)
			}
		})
	}
}
