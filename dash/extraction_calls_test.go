package dash

import (
	"testing"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
)

// The new table must cascade with its parent. Retention, session eviction, archive
// migration and a manager purge all delete from `requests`; an orphaned extraction row
// would keep transcript content alive after the request that produced it was deleted.
func TestExtractionCallsCascadeWithTheRequest(t *testing.T) {
	db := openTestDB(t)
	e := &Event{TS: 1, TenantID: "t1", SessionID: "s1", Model: "m",
		Extractions: []ExtractionRow{
			{Component: "extract_llm", CandidateTokens: 900, SavedTokens: 120,
				CostUSD: 0.002, LatencyMs: 900, Accepted: true, Before: "b", After: "a"},
			{Component: "extract_llm", CandidateTokens: 400, GateReason: "suppressed: x"},
		}}
	if err := db.insertBatch([]*Event{e}); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := db.sql.QueryRow(`SELECT COUNT(*) FROM extraction_calls`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count(); got != 2 {
		t.Fatalf("stored %d extraction rows, want 2", got)
	}
	if _, err := db.sql.Exec(`DELETE FROM requests`); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 0 {
		t.Fatalf("%d extraction rows survived the request being deleted", got)
	}
}

// A failed call that billed nothing is on the report only for its accountant.call event (#1844). It adds no
// extraction row, so the call count, the cost sums and the latency average stay as before. A failed call
// that billed tokens keeps its row.
func TestFromTraceLeavesOutAFailedUnbilledCall(t *testing.T) {
	rep := components.Report{Component: "cache_aware_summarizer", Kind: "offload", Calls: []components.ModelCall{
		{Component: "cache_aware_summarizer", Model: "m", PromptTokens: 100, CostUSD: 0.01, LatencyMs: 50},
		{Component: "cache_aware_summarizer", Failure: "upstream_timeout", LatencyMs: 90000},
		{Component: "cache_aware_summarizer", Status: 400},
		{Component: "cache_aware_summarizer", Status: 500, PromptTokens: 10, LatencyMs: 20},
	}}
	var e Event
	e.FromTrace(apply.Trace{Run: &components.RunReport{Components: []components.Report{rep}}}, nil)
	if len(e.Extractions) != 2 {
		t.Fatalf("extractions = %+v, want the 2 calls that billed tokens", e.Extractions)
	}
	db := openTestDB(t)
	e.TS, e.TenantID, e.SessionID, e.Model = 1, "t1", "s1", "m"
	if err := db.insertBatch([]*Event{&e}); err != nil {
		t.Fatal(err)
	}
	var n int
	var avg float64
	if err := db.sql.QueryRow(`SELECT COUNT(*), AVG(latency_ms) FROM extraction_calls`).Scan(&n, &avg); err != nil {
		t.Fatal(err)
	}
	if n != 2 || avg != 35 {
		t.Errorf("stored %d rows, average latency %v; want 2 rows and 35 ms", n, avg)
	}
}
