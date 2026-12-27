package lifecycle

import "testing"

// Finish tells the release of a held cache-aware summary whether the request got a 2xx answer. A request that
// did not makes the summary call a retry after an error (#1844). A client's own compaction drops the summary
// and releases nothing.
func TestFinishReleasesTheHeldSummaryWithTheOutcomeOfTheRequest(t *testing.T) {
	var calls []bool
	old := resolveDeferredSummary
	resolveDeferredSummary = func(session, thread string, afterError bool) {
		if session != "s" || thread != "th" {
			t.Errorf("released for %q/%q, want s/th", session, thread)
		}
		calls = append(calls, afterError)
	}
	t.Cleanup(func() { resolveDeferredSummary = old })

	Finish(Fin{Session: "s", ThreadID: "th", Forwarded: true})
	Finish(Fin{Session: "s", ThreadID: "th", Forwarded: false})
	Finish(Fin{Session: "s", ThreadID: "th", Forwarded: false, Compaction: true})
	if len(calls) != 2 || calls[0] != false || calls[1] != true {
		t.Fatalf("afterError per release = %v, want [false true] (and none for a compaction request)", calls)
	}
}
