package offload

import (
	"testing"
	"time"

	"github.com/rossoctl/context-guru/components"
)

// A test for rossoctl/context-guru#1611: an answer the sweep asked at the ping is never applied.
//
// The main cause is in Cortex, not here: Cortex gave the engine no cache clock (apply.Opts.Tracker), so
// every request read as warm and the cold apply never ran (rossoctl/cortex#2277, fixed by
// rossoctl/cortex#2279). That cause is tested in Cortex.
//
// This file keeps the one part of #1611 that IS in context-guru: the warm path cannot use an answer
// asked at the ping. The test EXPECTS THE FIX, so it FAILS on the current code. It is not skipped.

// With `warm: true` the warm path can apply on a warm request, through its economic gate (#491). An
// answer asked at the ping must be one it can use.
//
// Today: the warm path reads only the answers the WARM question holds in process memory (memHeld). The
// ping's answer is in the store (putHeld), so the warm path never sees it.
func TestIssue1611TheWarmPathSeesAnAnswerAskedAtThePing(t *testing.T) {
	const n, session = 3, "issue1611-warm"
	resetSweepLedgerForTest()
	t.Cleanup(resetSweepLedgerForTest)
	resetWarmForTest()
	t.Cleanup(resetWarmForTest)
	e := shippedSweep(t, "warm: true\n")
	if !e.warm {
		t.Fatal("fixture: want the warm path on")
	}
	st := newMemStore()
	key, _ := registered(t, e, session, pingAsker(), st, applyConv(n, 0))
	dispatch, _, reason, ok := SweepPingSubstitute(key)
	if !ok {
		t.Fatalf("no question offered: %s", reason)
	}
	if res := dispatch(time.Second, SweepPingWait{}); !res.Held || res.Proposed != n {
		t.Fatalf("fixture: want a held answer proposing %d drops, got %+v", n, res)
	}

	// One warm request, with no asker (warmCtx): the warm path cannot ask its own question, so any held
	// answer it has must be the ping's.
	req := applyConv(n, 1)
	if _, err := e.Offload(req, &components.Report{Component: "extract_llm_sweep"}, warmCtx(session, st)); err != nil {
		t.Fatal(err)
	}
	_, inStore := getHeld(st, key)
	_, inWarm := (memHeld{key}).get(key)
	if !inWarm && inStore {
		t.Fatal("#1611: the warm path cannot see the answer asked at the ping; it is only in the store")
	}
}
