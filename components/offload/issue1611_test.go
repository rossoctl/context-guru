package offload

import (
	"testing"
	"time"

	"github.com/rossoctl/context-guru/components"
)

// Tests for rossoctl/context-guru#1611: with an active keep-alive, an answer the sweep asked at the ping
// is never applied.
//
// These tests EXPECT THE FIX. On the code that has the bug they FAIL, and they are not skipped: the fix
// for #1611 is what makes them pass.
//
// The numbers come from one laptop's proxy logs (2026-11-29 to 2026-12-02, preset xhigh): 87 answers
// held at the ping, 69 of them followed by more requests in the same session (median 39), 0 drops
// applied. The only two cg.sweep.applied lines were kind=cold with applied=0 and
// dropped_reasons=map[conversation_shorter:N].

// issue1611WarmTurns is the median count of later requests after a held answer, in those logs.
const issue1611WarmTurns = 39

// changedMessages counts the messages of req whose text is not the text in want.
func changedMessages(req []string, want []string) int {
	n := 0
	for i := range want {
		if req[i] != want[i] {
			n++
		}
	}
	return n
}

// The xhigh sweep (no `warm: true`) holds an answer at the ping. The keep-alive keeps the thread warm,
// so each later request is warm with an unchanged prefix. The agent then compacts and the next request
// is cold. An answer that was paid for must apply at least one of its drops in that thread.
//
// Today: the cold apply leaves the answer held on every warm request, and the cold request after the
// compaction finds the conversation shorter than the answer and applies nothing.
func TestIssue1611APingAnswerAppliesWhileTheKeepAliveKeepsTheThreadWarm(t *testing.T) {
	const n, session = 3, "issue1611-xhigh"
	e, st, _ := heldApply(t, session, n)
	if e.warm {
		t.Fatal("fixture: the xhigh sweep has the warm path off; this test needs it off")
	}

	applied := 0
	for turn := 1; turn <= issue1611WarmTurns; turn++ {
		req := applyConv(n, turn) // the conversation grows; its prefix does not change
		want := texts(req)
		rep := &components.Report{Component: "extract_llm_sweep"}
		if _, err := e.Offload(req, rep, warmCtx(session, st)); err != nil {
			t.Fatal(err)
		}
		applied += changedMessages(texts(req), want)
	}

	// The agent compacts: fewer messages than the answer judged, and the cache is gone.
	short := applyConv(1, 0)
	want := texts(short)
	rep := &components.Report{Component: "extract_llm_sweep"}
	if _, err := e.Offload(short, rep, coldCtx(session, st)); err != nil {
		t.Fatal(err)
	}
	applied += changedMessages(texts(short), want)

	if applied == 0 {
		t.Fatalf("#1611: %d warm turns and one cold turn applied 0 of the %d drops the ping answer proposed",
			issue1611WarmTurns, n)
	}
}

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
