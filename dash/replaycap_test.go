package dash

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

func fixedWindow(w int) windowFn { return func(string) (int, bool) { return w, true } }

// row builds a request: billed is the provider's count, removed the tokens a component took out
// (tokens_before - tokens_after), and usd that component's stored credit on it.
func capTestRow(ts int64, before, removed, billed int64, comp string, usd float64) capRow {
	r := capRow{Tenant: "t", Session: "s", Model: "m1", TS: ts,
		TokensBefore: before, TokensAfter: before - removed, Billed: billed}
	if usd != 0 {
		r.Credits = []compCredit{{Component: comp, Gross: removed, Unique: 0, USD: usd}}
	}
	return r
}

// The credit ends on the turn the counterfactual transcript (billed + removed) reaches the
// ceiling, although the real transcript is far below it: the removals must not move the cap.
func TestReplayCapEndsAtTheCounterfactualCompaction(t *testing.T) {
	// m1 has an unmeasured tokenizer factor, so f = 1. Window 1,000,000 at ceiling 1.00.
	rows := []capRow{
		capTestRow(1, 100_000, 50_000, 400_000, "extract_llm", 1),  // cf 450k: counted
		capTestRow(2, 110_000, 50_000, 450_000, "extract_llm", 1),  // cf 500k: counted
		capTestRow(3, 120_000, 500_000, 480_000, "extract_llm", 1), // cf 980k: counted
		capTestRow(4, 130_000, 500_000, 500_000, "extract_llm", 1), // cf 1,000k: the world without us compacted
		capTestRow(5, 140_000, 500_000, 510_000, "extract_llm", 1), // after
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	c := l.ByComponent["extract_llm"]
	nearEq(t, "counted", c.CountedUSD, 3)
	nearEq(t, "past cap", c.PastCapUSD, 2)
	nearEq(t, "past cf", c.PastCounterfactual, 2)
	nearEq(t, "past real", c.PastClientCompact, 0)
	nearEq(t, "delta", l.DeltaUSD(), -2)
	if l.ClosedCounterfactual != 1 || l.ClosedClientCompaction != 0 {
		t.Errorf("closed cf=%d real=%d, want 1/0", l.ClosedCounterfactual, l.ClosedClientCompaction)
	}
}

// A real client compaction: tokens_before falls after the agent's own compaction request went by.
func TestReplayCapEndsAtARealClientCompaction(t *testing.T) {
	compaction := capTestRow(3, 130_000, 0, 130_000, "", 0)
	compaction.Bypassed = true
	rows := []capRow{
		capTestRow(1, 100_000, 10_000, 100_000, "searchfold", 1),
		capTestRow(2, 120_000, 10_000, 120_000, "searchfold", 1),
		compaction,
		capTestRow(4, 30_000, 10_000, 30_000, "searchfold", 1), // the client compacted
		capTestRow(5, 40_000, 10_000, 40_000, "searchfold", 1),
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	c := l.ByComponent["searchfold"]
	nearEq(t, "counted", c.CountedUSD, 2)
	nearEq(t, "past real", c.PastClientCompact, 2)
	nearEq(t, "past cf", c.PastCounterfactual, 0)
	if l.ClosedClientCompaction != 1 {
		t.Errorf("closed by client compaction = %d, want 1", l.ClosedClientCompaction)
	}
}

// A subagent shares the session and the model, and its smaller transcript interleaves with the
// main one. That drop is not a client compaction: no compaction request went by.
func TestReplayCapDoesNotReadASubagentAsACompaction(t *testing.T) {
	rows := []capRow{
		capTestRow(1, 100_000, 10_000, 100_000, "extract_llm", 1),
		capTestRow(2, 120_000, 10_000, 120_000, "extract_llm", 1),
		capTestRow(3, 5_000, 1_000, 5_000, "extract_llm", 1), // subagent turn
		capTestRow(4, 130_000, 10_000, 130_000, "extract_llm", 1),
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	nearEq(t, "counted", l.ByComponent["extract_llm"].CountedUSD, 4)
	if l.ClosedClientCompaction != 0 {
		t.Errorf("a subagent turn read as a client compaction")
	}
}

// The compaction request can be on another model than the turn it shrinks (a summarizer fork),
// so the evidence is looked up across the session.
func TestReplayCapFindsTheCompactionRequestOnAnotherModel(t *testing.T) {
	other := capTestRow(3, 130_000, 0, 130_000, "", 0)
	other.Model, other.Bypassed = "m2", true
	rows := []capRow{
		capTestRow(1, 100_000, 10_000, 100_000, "extract_llm", 1),
		capTestRow(2, 120_000, 10_000, 120_000, "extract_llm", 1),
		capTestRow(4, 30_000, 10_000, 30_000, "extract_llm", 1),
	}
	// Ordered by model: m1's rows, then m2's.
	l := walkReplayCap(append(rows, other), fixedWindow(1_000_000))
	nearEq(t, "past real", l.ByComponent["extract_llm"].PastClientCompact, 1)
}

// Every capped component follows the same rule; summarize keeps its own ledger.
func TestReplayCapAppliesToEveryComponentOnTheTurn(t *testing.T) {
	r := capTestRow(1, 100_000, 600_000, 500_000, "extract_llm", 0) // cf 1.1M: closed
	r.Credits = []compCredit{
		{Component: "extract_llm", Gross: 1, USD: 1}, {Component: "dedup", Gross: 1, USD: 2},
	}
	l := walkReplayCap([]capRow{r}, fixedWindow(1_000_000))
	nearEq(t, "extract_llm", l.ByComponent["extract_llm"].PastCapUSD, 1)
	nearEq(t, "dedup", l.ByComponent["dedup"].PastCapUSD, 2)
	nearEq(t, "total", l.DeltaUSD(), -3)
}

// The first-removal / replay split follows the credit through the cap.
func TestReplayCapSplitsFirstRemovalAndReplay(t *testing.T) {
	r1 := capTestRow(1, 100_000, 10_000, 100_000, "extract_llm", 0)
	r1.Credits = []compCredit{{Component: "extract_llm", Gross: 10, USD: 4, FirstUSD: 3}}
	r2 := capTestRow(2, 110_000, 600_000, 500_000, "extract_llm", 0) // cf 1.1M
	r2.Credits = []compCredit{{Component: "extract_llm", Gross: 10, USD: 5, FirstUSD: 2}}
	c := walkReplayCap([]capRow{r1, r2}, fixedWindow(1_000_000)).ByComponent["extract_llm"]
	// Row 2 closes the epoch, and its first removal ($2) is the first of the new one (#940), so it counts.
	// Its replay part ($3) is past the cap: the new epoch has no first removal before this row.
	nearEq(t, "first", c.FirstRemovalUSD, 5)
	nearEq(t, "replay", c.ReplayUSD, 1)
	nearEq(t, "past first", c.PastCapFirstUSD, 0)
	nearEq(t, "past cap", c.PastCapUSD, 3)
	nearEq(t, "stored", c.StoredUSD, 9)
}

// No exact window: the credit is capped against a conservative assumed window and labelled so,
// not left uncapped.
func TestReplayCapAssumesAWindowWhenNoneIsExact(t *testing.T) {
	unknown := func(string) (int, bool) { return 0, false }
	rows := []capRow{
		capTestRow(1, 50_000, 10_000, 50_000, "extract_llm", 1),    // cf 60k: under the assumed 200k
		capTestRow(2, 300_000, 100_000, 150_000, "extract_llm", 1), // cf 250k: past it
	}
	l := walkReplayCap(rows, unknown)
	c := l.ByComponent["extract_llm"]
	nearEq(t, "counted", c.CountedUSD, 1)
	nearEq(t, "past cap", c.PastCapUSD, 1)
	nearEq(t, "assumed", c.WindowAssumedUSD, 2)
	// A larger guessed window is lowered to the assumed one; a smaller one is kept.
	big := func(string) (int, bool) { return 1_000_000, false }
	nearEq(t, "inexact 1M", walkReplayCap(rows, big).ByComponent["extract_llm"].PastCapUSD, 1)
	small := func(string) (int, bool) { return 50_000, false }
	nearEq(t, "inexact 50k", walkReplayCap(rows, small).ByComponent["extract_llm"].PastCapUSD, 2)
	row := &ComponentRow{Component: "extract_llm", SavedUSD: 2}
	applyReplayLedgerToRow(row, l)
	if !row.ReplayWindowAssumed {
		t.Error("row is not labelled window assumed")
	}
}

// The tokenizer factor scales the added-back tokens into the ceiling's ruler.
func TestReplayCapScalesRemovedTokensByTheBilledFactor(t *testing.T) {
	mk := func(model string) capRow {
		r := capTestRow(1, 100_000, 400_000, 700_000, "extract_llm", 1)
		r.Model = model
		return r
	}
	// 700k + 400k = 1.1M closes at f=1 (m1); the same row on a haiku (f=1.3686) closes too, and
	// 700k + 400k*1.3686 is farther past the ceiling than 1.1M.
	if d := walkReplayCap([]capRow{mk("m1")}, fixedWindow(1_000_000)).DeltaUSD(); d != -1 {
		t.Errorf("m1 delta = %v, want -1", d)
	}
	r := capTestRow(2, 100_000, 250_000, 700_000, "extract_llm", 1)
	r.Model = "claude-haiku-4-5"
	// 700k + 250k = 950k is below the ceiling at f=1 but 700k + 250k*1.3686 = 1.042M is above it.
	if d := walkReplayCap([]capRow{r}, fixedWindow(1_000_000)).DeltaUSD(); d != -1 {
		t.Errorf("haiku delta = %v, want -1 (factor applied)", d)
	}
}

// Through SQL: stored component rows are read, capped, and move the headline and the row.
func TestReplayLedgerThroughSQLMovesTheHeadlineAndTheRow(t *testing.T) {
	db := openTestDB(t)
	mk := func(ts int64, before, after int, fresh, read int64, usd float64) *Event {
		e := mkEvent(ts, "s", "m1", before, after)
		e.TenantID = "t1"
		e.FreshInput, e.CacheRead = fresh, read
		e.CacheMissReason = CacheHit
		e.TokenAccounting = AccountingComplete
		e.Components = []CompRow{{Component: "extract_llm", Kind: "offload", Acted: true, Mutated: true,
			SavedGross: before - after, SavedUnique: 0, SavedUSD: usd, SavedReplayUSD: usd, PricedBy: PricedByAccountant}}
		return e
	}
	if err := db.insertBatch([]*Event{
		mk(DayMs+1, 300_000, 200_000, 1_000, 300_000, 0.5),
		mk(DayMs+2, 310_000, 200_000, 1_000, 310_000, 0.5),
		mk(DayMs+3, 320_000, 100_000, 1_000, 620_000, 0.5), // cf = 621k + 220k: still open
		mk(DayMs+4, 330_000, 100_000, 1_000, 900_000, 0.5), // cf = 901k + 230k: closed
		mk(DayMs+5, 340_000, 100_000, 1_000, 900_000, 0.5),
	}); err != nil {
		t.Fatal(err)
	}
	l, err := db.ReplayLedgerFor(Filter{TenantAll: true}, testWindows{}, handPrice)
	if err != nil {
		t.Fatal(err)
	}
	c := l.ByComponent["extract_llm"]
	if c == nil {
		t.Fatalf("no extract_llm in %+v", l)
	}
	if c.Rows != 5 || c.PastRows != 2 {
		t.Errorf("rows = %d past = %d, want 5 and 2", c.Rows, c.PastRows)
	}
	o := &Overview{BaselineCostUSD: 10, NetSavedUSD: 4, TotalSavedUSD: 5}
	o.ApplyReplayLedger(l)
	nearEq(t, "baseline", o.BaselineCostUSD, 10+l.DeltaUSD())
	nearEq(t, "correction", o.ReplayCapCorrectionUSD, l.DeltaUSD())
	nearEq(t, "net saved", o.NetSavedUSD, 4+l.DeltaUSD())
	nearEq(t, "total saved", o.TotalSavedUSD, 5+l.DeltaUSD())
	if l.DeltaUSD() >= 0 {
		t.Fatal("the fixture does not cap anything")
	}
	row := &ComponentRow{Component: "extract_llm", SavedUSD: c.StoredUSD, NetUSD: c.StoredUSD,
		NetUSDWithEstimate: c.StoredUSD, SavedUSDReplay: c.StoredUSD, SavedUSDDecomposed: c.StoredUSD}
	applyReplayLedgerToRow(row, l)
	nearEq(t, "row saved", row.SavedUSD, c.CountedUSD)
	nearEq(t, "row net", row.NetUSD, c.CountedUSD)
	nearEq(t, "row net with estimate", row.NetUSDWithEstimate, c.CountedUSD)
	nearEq(t, "row replay", row.SavedUSDReplay, c.CountedUSD)
	nearEq(t, "row past cap", row.ReplayCreditPastCapUSD, c.PastCapUSD)
	// summarize's own component is left to its ledger.
	for _, name := range SummarizerComponents {
		other := &ComponentRow{Component: name, SavedUSD: 1}
		applyReplayLedgerToRow(other, l)
		if other.SavedUSD != 1 {
			t.Errorf("%s row moved by the replay ledger: %v", name, other.SavedUSD)
		}
	}
}

// The three read paths agree: the headline (full and session-scoped lean), /api/components and the
// episode view all read the one ledger.
func TestReplayCapReachesEveryReadPath(t *testing.T) {
	db := openTestDB(t)
	mk := func(ts int64, before, after int, fresh, read int64) *Event {
		e := mkEvent(ts, "s", "aws/claude-sonnet-5", before, after)
		e.TenantID = "t1"
		e.FreshInput, e.CacheRead, e.CacheWrite = fresh, read, 0
		e.TokenAccounting = AccountingComplete
		// SavedUnique 0: every token here is a replay, so the whole stored figure is the replay part.
		e.Components = []CompRow{{Component: "extract_llm", Kind: "offload", Acted: true, Mutated: true,
			SavedGross: before - after, SavedUnique: 0, SavedUSD: 1, SavedReplayUSD: 1, PricedBy: PricedByAccountant}}
		return e
	}
	if err := db.insertBatch([]*Event{
		mk(DayMs+1, 300_000, 200_000, 1_000, 300_000), // cf 300k + 1.69*100k: open
		// 700k - 100k removed = 600k * 1.6857 = 1.01M on top of 450k: the world without us compacted.
		mk(DayMs+2, 700_000, 100_000, 1_000, 449_000),
		mk(DayMs+3, 710_000, 100_000, 1_000, 450_000),
	}); err != nil {
		t.Fatal(err)
	}
	rec := &Recorder{db: db, hub: NewHub(), done: make(chan struct{})}
	t.Cleanup(func() { rec.Close() })
	api := NewAPI(rec)
	api.SetPricer(staticPricer{ibmSonnet})
	api.SetWindows(testWindows{})
	mux := http.NewServeMux()
	api.Mount(mux)
	get := func(path string, v any) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
	}
	type stats struct {
		Correction float64 `json:"replay_cap_correction_usd"`
		TotalSaved float64 `json:"total_saved_usd"`
	}
	var full, lean stats
	get("/api/stats?session=s", &full)
	get("/api/stats?lean=1&session=s", &lean)
	nearEq(t, "full correction", full.Correction, -2)
	nearEq(t, "lean correction", lean.Correction, -2)
	nearEq(t, "full and lean agree", full.TotalSaved, lean.TotalSaved)

	var comps struct {
		Components []ComponentRow `json:"components"`
	}
	get("/api/components?session=s", &comps)
	var row *ComponentRow
	for i := range comps.Components {
		if comps.Components[i].Component == "extract_llm" {
			row = &comps.Components[i]
		}
	}
	if row == nil {
		t.Fatal("no extract_llm row")
	}
	nearEq(t, "row saved", row.SavedUSD, 1)
	nearEq(t, "row past cap", row.ReplayCreditPastCapUSD, 2)

	var eps CompactionEpisodes
	get("/api/components/compaction-episodes?session=s", &eps)
	if eps.ReplayLedger == nil {
		t.Fatal("the episode view carries no replay ledger")
	}
	nearEq(t, "episode view past cap", eps.ReplayLedger.ByComponent["extract_llm"].PastCapUSD, 2)
}

// An interleaved subagent turn right after a compaction request is not a compaction: the main
// thread's next turn is as large as before. A real compaction stays small.
func TestReplayCapRequiresTheDropToPersist(t *testing.T) {
	compaction := capTestRow(3, 130_000, 0, 130_000, "", 0)
	compaction.Bypassed = true
	mk := func(afterDrop int64) []capRow {
		return []capRow{
			capTestRow(1, 100_000, 10_000, 100_000, "searchfold", 1),
			capTestRow(2, 120_000, 10_000, 120_000, "searchfold", 1),
			compaction,
			capTestRow(4, 30_000, 10_000, 30_000, "searchfold", 1), // the drop
			capTestRow(5, afterDrop, 10_000, afterDrop, "searchfold", 1),
		}
	}
	if l := walkReplayCap(mk(135_000), fixedWindow(1_000_000)); l.ClosedClientCompaction != 0 {
		t.Errorf("a drop the main thread recovered from read as a compaction")
	}
	if l := walkReplayCap(mk(40_000), fixedWindow(1_000_000)); l.ClosedClientCompaction != 1 {
		t.Errorf("a persistent drop after the compaction request was missed")
	}
}

// request_components has no UNIQUE: two rows for one (request, component) count once, at the larger.
func TestReplayLedgerKeepsTheLargerOfDuplicateRows(t *testing.T) {
	db := openTestDB(t)
	e := mkEvent(DayMs+1, "s", "m1", 300_000, 200_000)
	e.TenantID = "t1"
	e.TokenAccounting = AccountingComplete
	e.Components = []CompRow{
		{Component: "extract_llm", Acted: true, SavedGross: 100_000, SavedUSD: 0.25, SavedReplayUSD: 0.25, PricedBy: PricedByAccountant},
		{Component: "extract_llm", Acted: true, SavedGross: 100_000, SavedUSD: 0.75, SavedReplayUSD: 0.75, PricedBy: PricedByAccountant},
		{Component: "extract_llm", Acted: true, SavedGross: 100_000, SavedUSD: 0.5, SavedReplayUSD: 0.5, PricedBy: PricedByAccountant},
	}
	if err := db.insertBatch([]*Event{e}); err != nil {
		t.Fatal(err)
	}
	l, err := db.ReplayLedgerFor(Filter{TenantAll: true}, testWindows{}, handPrice)
	if err != nil {
		t.Fatal(err)
	}
	nearEq(t, "stored", l.ByComponent["extract_llm"].StoredUSD, 0.75)
	if l.ByComponent["extract_llm"].Rows != 1 {
		t.Errorf("rows = %d, want 1", l.ByComponent["extract_llm"].Rows)
	}
}

// A cancelled caller stops the scan.
func TestReplayLedgerStopsWhenItsContextIsCancelled(t *testing.T) {
	db := openTestDB(t)
	if err := db.insertBatch([]*Event{mkEvent(DayMs+1, "s", "m1", 1000, 900)}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := db.ReplayLedgerForCtx(ctx, Filter{TenantAll: true}, testWindows{}, handPrice); err == nil {
		t.Error("a cancelled context did not stop the scan")
	}
}

// The assumed window is the smallest of the known window, the family floor and 200k.
func TestAssumedWindowIsTheSmallestOfKnownFamilyAndDefault(t *testing.T) {
	for _, tc := range []struct {
		model string
		known int
		want  int
	}{
		{"claude-x", 0, 200_000}, {"claude-x", 1_000_000, 200_000}, {"claude-x", 100_000, 100_000},
		{"gpt-4o-mini", 0, 128_000}, {"gpt-4o-mini", 1_000_000, 128_000}, {"mistral-large", 0, 32_000},
		{"Llama-3", 0, 128_000},
		{"gpt-4.1", 0, 128_000}, {"GPT-4o", 0, 128_000}, {"o1-mini", 0, 200_000}, {"gemini-2.5-pro", 0, 200_000},
		{"gpt-5.4", 0, 200_000}, {"claude-opus-5-5", 0, 200_000}, {"unlisted-model", 0, 200_000}, {"mistral-large", 20_000, 20_000},
	} {
		if got := assumedWindowFor(tc.model, tc.known); got != tc.want {
			t.Errorf("assumedWindowFor(%q, %d) = %d, want %d", tc.model, tc.known, got, tc.want)
		}
	}
}

// Every summarizer is outside the replay ledger: the summarize ledger owns it.
func TestReplayLedgerLeavesEverySummarizerToItsOwnLedger(t *testing.T) {
	db := openTestDB(t)
	e := mkEvent(DayMs+1, "s", "m1", 300_000, 200_000)
	e.TenantID = "t1"
	e.TokenAccounting = AccountingComplete
	e.Components = nil
	for _, name := range append([]string{"extract_llm"}, SummarizerComponents...) {
		e.Components = append(e.Components, CompRow{Component: name, Acted: true, SavedGross: 100_000,
			SavedUSD: 1, SavedReplayUSD: 1, PricedBy: PricedByAccountant})
	}
	if err := db.insertBatch([]*Event{e}); err != nil {
		t.Fatal(err)
	}
	l, err := db.ReplayLedgerFor(Filter{TenantAll: true}, testWindows{}, handPrice)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.ByComponent) != 1 || l.ByComponent["extract_llm"] == nil {
		t.Errorf("ledger components = %v, want only extract_llm", l.ByComponent)
	}
}

// A drop that persists but with no compaction request in between is not a client compaction: the
// request is the evidence, not the drop alone.
func TestReplayCapNeedsTheCompactionRequestAsEvidence(t *testing.T) {
	rows := []capRow{
		capTestRow(1, 100_000, 10_000, 100_000, "searchfold", 1),
		capTestRow(2, 120_000, 10_000, 120_000, "searchfold", 1),
		capTestRow(3, 30_000, 10_000, 30_000, "searchfold", 1), // a persistent drop, no request
		capTestRow(4, 40_000, 10_000, 40_000, "searchfold", 1),
		capTestRow(5, 50_000, 10_000, 50_000, "searchfold", 1),
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	nearEq(t, "counted", l.ByComponent["searchfold"].CountedUSD, 5)
	if l.ClosedClientCompaction != 0 {
		t.Error("a drop with no compaction request closed the credit")
	}
	// A compaction request BEFORE the previous turn is not evidence for this drop either.
	early := capTestRow(1, 100_000, 0, 100_000, "", 0)
	early.Bypassed = true
	rows2 := append([]capRow{early}, rows...)
	for i := range rows2[1:] {
		rows2[i+1].TS += 10
	}
	if l := walkReplayCap(rows2, fixedWindow(1_000_000)); l.ClosedClientCompaction != 0 {
		t.Error("a compaction request before the previous turn closed the credit")
	}
	// And one after the drop is not evidence either.
	late := capTestRow(99, 100_000, 0, 100_000, "", 0)
	late.Bypassed = true
	if l := walkReplayCap(append(append([]capRow{}, rows...), late), fixedWindow(1_000_000)); l.ClosedClientCompaction != 0 {
		t.Error("a compaction request after the drop closed the credit")
	}
}

// The ledger reads the first-removal/replay split from the accountant library's own stored
// figures (saved_first_usd, saved_replay_usd) on a row it priced — it is never re-split at read
// time (see TestALegacyRowWithNoPricedByContributesNoReplayCredit for the row it used to, and no
// longer, values).
func TestReplayLedgerUsesTheStoredSplitForAnAccountantRow(t *testing.T) {
	db := openTestDB(t)
	e := mkEvent(DayMs+1, "s", "m1", 300_000, 299_000)
	e.TenantID = "t1"
	e.TokenAccounting = AccountingComplete
	e.FreshInput, e.CacheRead, e.CacheWrite = 10, 50_000, 0
	e.CacheMissReason = CacheHit
	e.Components = []CompRow{{Component: "extract_llm", Acted: true, SavedGross: 1000, SavedUnique: 100,
		SavedUSD: 2, SavedFirstUSD: 1.2, SavedReplayUSD: 0.8, PricedBy: PricedByAccountant}}
	if err := db.insertBatch([]*Event{e}); err != nil {
		t.Fatal(err)
	}
	l, err := db.ReplayLedgerFor(Filter{TenantAll: true}, testWindows{}, handPrice)
	if err != nil {
		t.Fatal(err)
	}
	c := l.ByComponent["extract_llm"]
	nearEq(t, "first removal", c.FirstRemovalUSD, 1.2)
	nearEq(t, "replay", c.ReplayUSD, 0.8)
}

// context-guru#1123: a row written before the accountant switch (priced_by ”) used to be split by
// a read-time formula over its own tokens (firstShare/Event.ComponentSavedUSD, since removed). That
// read-time support is dropped, not replaced: such a row now contributes no credit to the replay
// ledger at all, whatever its stored saved_usd — capSelect's join requires priced_by = 'accountant'.
func TestALegacyRowWithNoPricedByContributesNoReplayCredit(t *testing.T) {
	db := openTestDB(t)
	e := mkEvent(DayMs+1, "s", "m1", 300_000, 299_000)
	e.TenantID = "t1"
	e.TokenAccounting = AccountingComplete
	e.FreshInput, e.CacheRead, e.CacheWrite = 10, 50_000, 0
	e.CacheMissReason = CacheHit
	// No PricedBy set: the zero value, indistinguishable from a genuine pre-switch row.
	e.Components = []CompRow{{Component: "extract_llm", Acted: true, SavedGross: 1000, SavedUnique: 100, SavedUSD: 2}}
	if err := db.insertBatch([]*Event{e}); err != nil {
		t.Fatal(err)
	}
	l, err := db.ReplayLedgerFor(Filter{TenantAll: true}, testWindows{}, handPrice)
	if err != nil {
		t.Fatal(err)
	}
	if c := l.ByComponent["extract_llm"]; c != nil && (c.StoredUSD != 0 || c.CountedUSD != 0) {
		t.Fatalf("a legacy priced_by='' row contributed credit: %+v, want none", c)
	}
}

// The lean and the full read of one window give the same net and total, so the figure on the page
// does not move when the full read replaces the lean one.
func TestLeanStatsMatchFullForTheSameWindow(t *testing.T) {
	api, until := replayCapAPI(t)
	type body struct {
		Net        float64 `json:"net_saved_usd"`
		Total      float64 `json:"total_saved_usd"`
		Correction float64 `json:"replay_cap_correction_usd"`
	}
	for _, path := range []string{fmt.Sprintf("/api/stats?since=0&until=%d", until), "/api/stats?session=s"} {
		var full, lean body
		api.get(t, path, &full)
		api.get(t, strings.Replace(path, "/api/stats?", "/api/stats?lean=1&", 1), &lean)
		if full.Correction >= 0 {
			t.Fatalf("%s: the fixture is not capped (%v)", path, full.Correction)
		}
		nearEq(t, path+" correction", lean.Correction, full.Correction)
		nearEq(t, path+" net_saved_usd", lean.Net, full.Net)
		nearEq(t, path+" total_saved_usd", lean.Total, full.Total)
	}
}

// When the cap cannot be computed the headline says so, on both reads, instead of silently showing
// the uncapped figure.
func TestHeadlineSaysWhenTheCapWasNotApplied(t *testing.T) {
	api, until := replayCapAPI(t)
	api.a.replayLedgerFn = func(*DB, Filter) (*ReplayLedger, error) { return nil, errors.New("timed out") }
	for _, path := range []string{fmt.Sprintf("/api/stats?since=0&until=%d", until), fmt.Sprintf("/api/stats?lean=1&since=0&until=%d", until)} {
		var b struct {
			NotApplied bool    `json:"replay_cap_not_applied"`
			Correction float64 `json:"replay_cap_correction_usd"`
		}
		api.get(t, path, &b)
		if !b.NotApplied || b.Correction != 0 {
			t.Errorf("%s: not_applied=%v correction=%v, want true and 0", path, b.NotApplied, b.Correction)
		}
	}
	var ok struct {
		NotApplied bool `json:"replay_cap_not_applied"`
	}
	api.a.replayLedgerFn = nil
	api.a.statsCache = jsonCache{}
	api.get(t, fmt.Sprintf("/api/stats?since=0&until=%d", until), &ok)
	if ok.NotApplied {
		t.Error("a working cap reported not_applied")
	}
}

type replayCapHarness struct {
	a   *API
	mux *http.ServeMux
}

func (h replayCapHarness) get(t *testing.T, path string, v any) {
	t.Helper()
	w := httptest.NewRecorder()
	h.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
}

// replayCapAPI serves a session whose credit is capped from its second turn.
func replayCapAPI(t *testing.T) (replayCapHarness, int64) {
	t.Helper()
	db := openTestDB(t)
	mk := func(ts int64, before, after int, fresh, read int64) *Event {
		e := mkEvent(ts, "s", "aws/claude-sonnet-5", before, after)
		e.TenantID = "t1"
		e.FreshInput, e.CacheRead, e.CacheWrite = fresh, read, 0
		e.TokenAccounting = AccountingComplete
		// SavedUnique 0: every token here is a replay, so the whole stored figure is the replay part.
		e.Components = []CompRow{{Component: "extract_llm", Kind: "offload", Acted: true, Mutated: true,
			SavedGross: before - after, SavedUnique: 0, SavedUSD: 1, SavedReplayUSD: 1, PricedBy: PricedByAccountant}}
		return e
	}
	if err := db.insertBatch([]*Event{
		mk(DayMs+1, 300_000, 200_000, 1_000, 300_000),
		mk(DayMs+2, 700_000, 100_000, 1_000, 449_000),
		mk(DayMs+3, 710_000, 100_000, 1_000, 450_000),
	}); err != nil {
		t.Fatal(err)
	}
	rec := &Recorder{db: db, hub: NewHub(), done: make(chan struct{})}
	t.Cleanup(func() { rec.Close() })
	api := NewAPI(rec)
	api.SetPricer(staticPricer{ibmSonnet})
	api.SetWindows(testWindows{})
	mux := http.NewServeMux()
	api.Mount(mux)
	return replayCapHarness{a: api, mux: mux}, DayMs + 10
}

// With no price table or no window resolver the cap cannot run, and the headline says so.
func TestHeadlineSaysCapNotAppliedWithoutAPriceTable(t *testing.T) {
	for _, tc := range []struct {
		name           string
		pricer, window bool
	}{{"no pricer", false, true}, {"no windows", true, false}, {"neither", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			api, until := replayCapAPI(t)
			if !tc.pricer {
				api.a.pricer = nil
			}
			if !tc.window {
				api.a.windows = nil
			}
			for _, path := range []string{fmt.Sprintf("/api/stats?since=0&until=%d", until), fmt.Sprintf("/api/stats?lean=1&since=0&until=%d", until)} {
				var b struct {
					NotApplied bool `json:"replay_cap_not_applied"`
				}
				api.get(t, path, &b)
				if !b.NotApplied {
					t.Errorf("%s: replay_cap_not_applied is false with the cap unable to run", path)
				}
			}
		})
	}
}

// The agent's own compaction request is no longer bypassed. A row flagged AgentCompaction alone
// closes the cap, exactly as the bypassed row of an older proxy does.
func TestReplayCapEndsAtAnAgentCompactionRowThatIsNotBypassed(t *testing.T) {
	for _, tc := range []struct {
		name            string
		bypassed, agent bool
	}{
		{"new row: agent_compaction only", false, true},
		{"old row: bypassed only", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compaction := capTestRow(3, 130_000, 0, 130_000, "", 0)
			compaction.Bypassed, compaction.AgentCompaction = tc.bypassed, tc.agent
			rows := []capRow{
				capTestRow(1, 100_000, 10_000, 100_000, "searchfold", 1),
				capTestRow(2, 120_000, 10_000, 120_000, "searchfold", 1),
				compaction,
				capTestRow(4, 30_000, 10_000, 30_000, "searchfold", 1), // the client compacted
				capTestRow(5, 40_000, 10_000, 40_000, "searchfold", 1),
			}
			l := walkReplayCap(rows, fixedWindow(1_000_000))
			c := l.ByComponent["searchfold"]
			nearEq(t, "counted", c.CountedUSD, 2)
			nearEq(t, "past real", c.PastClientCompact, 2)
			if l.ClosedClientCompaction != 1 {
				t.Errorf("closed by client compaction = %d, want 1", l.ClosedClientCompaction)
			}
		})
	}
	// Control: no flag on the compaction row, the cap stays open and credit is not cut.
	rows := []capRow{
		capTestRow(1, 100_000, 10_000, 100_000, "searchfold", 1),
		capTestRow(3, 130_000, 0, 130_000, "", 0),
		capTestRow(4, 30_000, 10_000, 30_000, "searchfold", 1),
	}
	if l := walkReplayCap(rows, fixedWindow(1_000_000)); l.ClosedClientCompaction != 0 {
		t.Errorf("an unflagged row closed the cap: %d", l.ClosedClientCompaction)
	}
}

// Through SQL: the flag is stored on the row and read back by the cap query, so a compaction row
// with bypassed = 0 and agent_compaction = 1 closes the cap.
func TestReplayLedgerThroughSQLReadsAgentCompaction(t *testing.T) {
	db := openTestDB(t)
	mk := func(ts int64, before, after int, comp, agent bool) *Event {
		e := mkEvent(ts, "s", "m1", before, after)
		e.TenantID = "t1"
		e.FreshInput, e.CacheRead = 1_000, int64(before)
		e.CacheMissReason = CacheHit
		e.TokenAccounting = AccountingComplete
		e.AgentCompaction = agent
		if comp {
			e.Components = []CompRow{{Component: "searchfold", Kind: "offload", Acted: true, Mutated: true,
				SavedGross: before - after, SavedUSD: 1, SavedReplayUSD: 1, PricedBy: PricedByAccountant}}
		}
		return e
	}
	if err := db.insertBatch([]*Event{
		mk(DayMs+1, 100_000, 90_000, true, false),
		mk(DayMs+2, 120_000, 110_000, true, false),
		mk(DayMs+3, 130_000, 130_000, false, true), // the compaction request: not bypassed
		mk(DayMs+4, 30_000, 20_000, true, false),   // the client compacted
	}); err != nil {
		t.Fatal(err)
	}
	l, err := db.ReplayLedgerFor(Filter{TenantAll: true}, testWindows{}, handPrice)
	if err != nil {
		t.Fatal(err)
	}
	if l.ClosedClientCompaction != 1 {
		t.Fatalf("closed by client compaction = %d, want 1 (the agent_compaction column was not read)", l.ClosedClientCompaction)
	}
	nearEq(t, "past real", l.ByComponent["searchfold"].PastClientCompact, 1)
}

// The cap closes the credit of a replay. It must never erase a cost. Since the accountant library prices
// breaks and TTL premiums, a stored saving can be negative, and a negative row after the cap is money that was
// spent. Before, DeltaUSD removed every row past the cap, so a loss was taken out of the net and the "correction"
// raised it (context-guru#768 B5: rows +1, +1, -2 gave a correction of +1.00).
//
// The row that reaches the ceiling is already past the cap: the walker closes the cap before it reads that row.
func TestReplayCapNeverErasesACost(t *testing.T) {
	rows := []capRow{
		capTestRow(1, 100_000, 50_000, 400_000, "extract_llm", 1),   // counted
		capTestRow(2, 110_000, 500_000, 500_000, "extract_llm", 1),  // cf 1,000k: closes the cap, so this credit is past it
		capTestRow(3, 120_000, 500_000, 500_000, "extract_llm", -2), // after the cap: a cost
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	c := l.ByComponent["extract_llm"]
	nearEq(t, "the credit past the cap", c.PastCapUSD, 1)
	nearEq(t, "the cost stays in the net", c.CountedUSD, -1) // +1 counted, -2 kept
	if d := l.DeltaUSD(); d > 1e-9 {
		t.Fatalf("DeltaUSD = %g: a cap must never raise the net", d)
	}
	nearEq(t, "delta", l.DeltaUSD(), -1)
}

// A positive row past the cap is still removed: this is the cap's job, and it must not change.
func TestReplayCapStillRemovesAPositiveCreditPastTheCap(t *testing.T) {
	rows := []capRow{
		capTestRow(1, 100_000, 50_000, 400_000, "extract_llm", 1),   // counted
		capTestRow(2, 110_000, 500_000, 500_000, "extract_llm", 1),  // closes the cap: credit, removed
		capTestRow(3, 120_000, 500_000, 500_000, "extract_llm", 3),  // after the cap: credit, removed
		capTestRow(4, 130_000, 500_000, 500_000, "extract_llm", -2), // after the cap: a cost, kept
	}
	c := walkReplayCap(rows, fixedWindow(1_000_000)).ByComponent["extract_llm"]
	nearEq(t, "past cap", c.PastCapUSD, 4)
	nearEq(t, "counted", c.CountedUSD, -1) // +1 counted, -2 kept
}

// After the cap removes credit, a component whose costs exceed what is left must not print a gain: its replay
// multiple is the amortized verdict over the first-removal credit, and a negative verdict is 0, as in
// decomposeFromGroups (review of #893).
func TestReplayLedgerRowKeepsTheReplayMultipleAtZeroForALoss(t *testing.T) {
	row := &ComponentRow{Component: "extract_llm", SavedUSDFirstRemoval: 1, SavedUSDReplay: 3, SavedUSDCosts: -9}
	l := walkReplayCap([]capRow{
		capTestRow(1, 100_000, 50_000, 400_000, "extract_llm", 1),
		capTestRow(2, 110_000, 500_000, 500_000, "extract_llm", 3),
	}, fixedWindow(1_000_000))
	applyReplayLedgerToRow(row, l)
	if row.ReplayMultiple < 0 {
		t.Fatalf("ReplayMultiple = %g for a loss, want 0", row.ReplayMultiple)
	}
}

// epochRow is a request with one component credit of the given first and replay tokens, priced at $1
// per 10 tokens of each so the expected figures read off the tokens.
func epochRow(ts, before, removed, billed int64, first, replay int64) capRow {
	r := capTestRow(ts, before, removed, billed, "", 0)
	r.Credits = []compCredit{{Component: "extract_llm", Gross: first + replay, Unique: first,
		USD: float64(first+replay) / 10, FirstUSD: float64(first) / 10}}
	return r
}

// A real compaction closes the epoch of the removals made before it. A removal first made after it earns
// credit, and its replays count up to the first-removal tokens of the new epoch (#940).
func TestReplayCapARemovalAfterARealCompactionEarnsAndIsReplayed(t *testing.T) {
	compaction := capTestRow(3, 130_000, 0, 130_000, "", 0)
	compaction.Bypassed = true
	rows := []capRow{
		epochRow(1, 100_000, 100, 100_000, 100, 0), // first epoch: a first removal of 100 tokens
		epochRow(2, 120_000, 100, 120_000, 0, 100), // its replay: counts
		compaction,                               // the client compacts
		epochRow(4, 30_000, 100, 30_000, 100, 0), // a new first removal: counts
		epochRow(5, 40_000, 100, 40_000, 0, 100), // its replay: counts, 100 of 100 first tokens
		epochRow(6, 50_000, 100, 50_000, 0, 100), // a second replay of it: counts, the removal is still in the transcript
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	c := l.ByComponent["extract_llm"]
	nearEq(t, "stored", c.StoredUSD, 10+10+10+10+10)
	nearEq(t, "first", c.FirstRemovalUSD, 20)
	// Row 5 and row 6 each replay 100 tokens against 100 first-removal tokens: both count in full.
	nearEq(t, "counted", c.CountedUSD, 50)
	nearEq(t, "past cap", c.PastCapUSD, 0)
	if l.ClosedClientCompaction != 1 || l.ReopenedEpochs != 1 {
		t.Errorf("real closes=%d reopened=%d, want 1/1", l.ClosedClientCompaction, l.ReopenedEpochs)
	}
}

// After a close, a replay of a removal made BEFORE it is past the cap: the removal is inside the summary.
func TestReplayCapDoesNotReplayAcrossACompaction(t *testing.T) {
	compaction := capTestRow(3, 130_000, 0, 130_000, "", 0)
	compaction.Bypassed = true
	rows := []capRow{
		epochRow(1, 100_000, 100, 100_000, 100, 0), // first removal, before the compaction
		epochRow(2, 120_000, 100, 120_000, 0, 100), // replay: counts
		compaction,
		epochRow(4, 30_000, 100, 30_000, 0, 100), // replay of the old removal: it is in the summary, past the cap
	}
	c := walkReplayCap(rows, fixedWindow(1_000_000)).ByComponent["extract_llm"]
	nearEq(t, "counted", c.CountedUSD, 20)
	nearEq(t, "past cap", c.PastCapUSD, 10)
	nearEq(t, "past real", c.PastClientCompact, 10)
}

// A counterfactual close reopens too. The baseline then restarts from a summary: cf = S + f * (growth since
// the close), so the next close is far away, and a removal made after the close earns credit.
func TestReplayCapACounterfactualCloseStartsAnEpochFromASummary(t *testing.T) {
	rows := []capRow{
		epochRow(1, 100_000, 500_000, 500_000, 100, 0), // cf 1,000k: closes at once
		epochRow(2, 110_000, 100, 110_000, 100, 0),     // a new first removal after the close: counts
		epochRow(3, 120_000, 100, 120_000, 0, 100),     // its replay: counts
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	c := l.ByComponent["extract_llm"]
	nearEq(t, "past cap", c.PastCapUSD, 0)
	nearEq(t, "counted", c.CountedUSD, 30)
	if l.ClosedCounterfactual != 1 || l.ReopenedEpochs != 1 {
		t.Errorf("cf closes=%d reopened=%d, want 1/1", l.ClosedCounterfactual, l.ReopenedEpochs)
	}
}

// A second counterfactual close: the baseline grows from S, and when it reaches the ceiling again the epoch
// closes again. 80k summary + 920k of growth = 1,000k.
func TestReplayCapASecondCounterfactualCloseComesWhenTheSummaryGrowsToTheCeiling(t *testing.T) {
	rows := []capRow{
		epochRow(1, 100_000, 500_000, 500_000, 100, 0), // close 1 (tokens_before 100k)
		epochRow(2, 600_000, 100, 600_000, 100, 0),     // growth 500k: cf 580k, open
		epochRow(3, 1_020_000, 100, 700_000, 0, 100),   // growth 920k: cf 1,000k, close 2; this row opens the next epoch
		epochRow(4, 1_030_000, 100, 710_000, 0, 100),   // after close 2: its first removals are not in this epoch
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	if l.ClosedCounterfactual != 2 {
		t.Errorf("cf closes = %d, want 2", l.ClosedCounterfactual)
	}
	c := l.ByComponent["extract_llm"]
	// The row that closes an epoch is the first row of the next one. Rows 3 and 4 are replays with no first
	// removal in the epoch that close 2 started: both are past the cap.
	nearEq(t, "past cap", c.PastCapUSD, 20)
}

// A real compaction inside an epoch that a counterfactual close started: the baseline restarts from the
// real size and the summary size no longer applies.
func TestReplayCapARealCompactionInsideACounterfactualEpoch(t *testing.T) {
	compaction := capTestRow(4, 400_000, 0, 400_000, "", 0)
	compaction.Bypassed = true
	rows := []capRow{
		epochRow(1, 100_000, 500_000, 500_000, 100, 0), // counterfactual close
		epochRow(2, 300_000, 100, 300_000, 100, 0),
		epochRow(3, 400_000, 100, 400_000, 0, 100),
		compaction,
		epochRow(5, 30_000, 100, 30_000, 100, 0), // after the real compaction: new first removal, counts
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	if l.ClosedCounterfactual != 1 || l.ClosedClientCompaction != 1 || l.ReopenedEpochs != 2 {
		t.Errorf("cf=%d real=%d reopened=%d, want 1/1/2", l.ClosedCounterfactual, l.ClosedClientCompaction, l.ReopenedEpochs)
	}
	nearEq(t, "past cap", l.ByComponent["extract_llm"].PastCapUSD, 0)
}

// The first close of a conversation does not limit the replay before it: a window that starts mid-session
// cannot know what was first removed earlier.
func TestReplayCapTheFirstEpochCountsItsReplayInFull(t *testing.T) {
	rows := []capRow{
		epochRow(1, 100_000, 100, 100_000, 0, 100), // a replay with no first removal in the window
		epochRow(2, 110_000, 100, 110_000, 0, 100),
	}
	nearEq(t, "past cap", walkReplayCap(rows, fixedWindow(1_000_000)).ByComponent["extract_llm"].PastCapUSD, 0)
}

// A negative credit is a cost and always counts, after a close too.
func TestReplayCapACostStillCountsAfterAClose(t *testing.T) {
	compaction := capTestRow(2, 130_000, 0, 130_000, "", 0)
	compaction.Bypassed = true
	cost := epochRow(4, 30_000, 100, 30_000, 0, 100)
	cost.Credits[0].USD = -5
	cost.Credits[0].FirstUSD = 0
	rows := []capRow{epochRow(1, 100_000, 100, 100_000, 100, 0), compaction, cost}
	nearEq(t, "past cap", walkReplayCap(rows, fixedWindow(1_000_000)).ByComponent["extract_llm"].PastCapUSD, 0)
}

// The avoided compaction: at each counterfactual close the baseline pays for a compaction request that we do
// not. It is its own figure and moves no total.
func TestReplayLedgerPricesTheAvoidedCompaction(t *testing.T) {
	rows := []capRow{
		epochRow(1, 100_000, 500_000, 500_000, 100, 0), // close 1
		epochRow(2, 600_000, 100, 600_000, 0, 0),
		epochRow(3, 1_020_000, 100, 700_000, 0, 0), // close 2
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	l.priceAvoided(func(string) (modelinfo.Price, bool) {
		return modelinfo.Price{Input: 3e-6, Output: 15e-6, CacheRead: 0.3e-6}, true
	})
	// 2 closes: 2 x 1,000,000 tokens read at $0.30/M, 2 x 80,000 tokens written at $15/M.
	nearEq(t, "avoided", l.AvoidedCompactionUSD, 2*1_000_000*0.3e-6+2*assumedSummaryTokens*15e-6)
	if !l.SummaryAssumed {
		t.Error("SummaryAssumed = false, want true: the summary size is an assumption")
	}
	nearEq(t, "delta", l.DeltaUSD(), 0)
}

// A model with no price adds nothing to the avoided figure: it is a lower bound there.
func TestReplayLedgerAvoidedCompactionNeedsAPrice(t *testing.T) {
	l := walkReplayCap([]capRow{epochRow(1, 100_000, 500_000, 500_000, 100, 0)}, fixedWindow(1_000_000))
	l.priceAvoided(func(string) (modelinfo.Price, bool) { return modelinfo.Price{}, false })
	nearEq(t, "avoided", l.AvoidedCompactionUSD, 0)
	if l.SummaryAssumed {
		t.Error("SummaryAssumed = true with no price")
	}
}

// After a counterfactual close the baseline is the summary plus what the transcript grew by, and not the
// billed size plus the removals. Here the billed size and the removals alone would close the epoch again
// at row 2 (billed 900k + removed 200k = 1,100k); the summary baseline is 80k + 100k of growth = 180k, so
// it stays open.
func TestReplayCapTheBaselineAfterACounterfactualCloseIsTheSummaryPlusGrowth(t *testing.T) {
	rows := []capRow{
		epochRow(1, 100_000, 500_000, 500_000, 100, 0), // close 1, tokens_before 100k
		epochRow(2, 200_000, 200_000, 900_000, 100, 0), // growth 100k: the summary baseline stays open
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	if l.ClosedCounterfactual != 1 {
		t.Errorf("cf closes = %d, want 1", l.ClosedCounterfactual)
	}
}

// The avoided compaction reaches the headline as its own field and moves no total.
func TestApplyReplayLedgerCarriesTheAvoidedCompactionApart(t *testing.T) {
	l := walkReplayCap([]capRow{epochRow(1, 100_000, 500_000, 500_000, 100, 0)}, fixedWindow(1_000_000))
	l.priceAvoided(func(string) (modelinfo.Price, bool) {
		return modelinfo.Price{Output: 15e-6, CacheRead: 0.3e-6}, true
	})
	o := &Overview{NetSavedUSD: 10, TotalSavedUSD: 10, BaselineCostUSD: 20}
	o.ApplyReplayLedger(l)
	nearEq(t, "avoided", o.AvoidedCompactionUSD, 1_000_000*0.3e-6+assumedSummaryTokens*15e-6)
	if !o.AvoidedCompactionAssumed {
		t.Error("AvoidedCompactionAssumed = false, want true")
	}
	nearEq(t, "net saved", o.NetSavedUSD, 10)
	nearEq(t, "baseline", o.BaselineCostUSD, 20)
}

// The cap only removes credit: a row after a close whose first removal is worth more than its net (the rest of
// it is a cost) counts no more than it stored.
func TestReplayCapNeverCountsMoreThanARowStored(t *testing.T) {
	compaction := capTestRow(2, 130_000, 0, 130_000, "", 0)
	compaction.Bypassed = true
	mixed := capTestRow(3, 30_000, 100, 30_000, "", 0)
	mixed.Credits = []compCredit{{Component: "extract_llm", Gross: 200, Unique: 100, USD: 1, FirstUSD: 3}} // net 1, first 3
	rows := []capRow{epochRow(1, 100_000, 100, 100_000, 100, 0), compaction, mixed}
	c := walkReplayCap(rows, fixedWindow(1_000_000)).ByComponent["extract_llm"]
	if c.CountedUSD > c.StoredUSD+1e-9 {
		t.Errorf("counted %v > stored %v: the cap added credit", c.CountedUSD, c.StoredUSD)
	}
	nearEq(t, "past cap", c.PastCapUSD, 0)
}

// A user's own compaction point (#948) replaces the table value for the walk: the credit ends when
// the counterfactual transcript reaches IT, and the ledger says which C was used.
func TestReplayCapUsesTheUsersOwnCompactionPoint(t *testing.T) {
	mk := func(ts, before, removed, billed int64, cpt int) capRow {
		r := capTestRow(ts, before, removed, billed, "extract_llm", 1)
		if cpt > 0 {
			r.CPoint, r.CPointSource = cpt, "configured"
		}
		return r
	}
	rows := func(cpt int) []capRow {
		return []capRow{
			mk(1, 100_000, 50_000, 100_000, cpt), // cf 150k
			mk(2, 110_000, 50_000, 140_000, cpt), // cf 190k
			mk(3, 120_000, 50_000, 160_000, cpt), // cf 210k: past 200k
			mk(4, 130_000, 50_000, 170_000, cpt),
		}
	}
	// Table: C = the window, 1,000,000: nothing closes.
	tbl := walkReplayCap(rows(0), fixedWindow(1_000_000))
	if tbl.ClosedCounterfactual != 0 || tbl.ByComponent["extract_llm"].CountedUSD != 4 || len(tbl.CeilingConfigured) != 0 {
		t.Fatalf("table: closed=%d counted=%v configured=%v", tbl.ClosedCounterfactual, tbl.ByComponent["extract_llm"].CountedUSD, tbl.CeilingConfigured)
	}
	// The user's setting: C = 200,000. Row 3 closes it, so rows 3 and 4 are past the cap.
	got := walkReplayCap(rows(200_000), fixedWindow(1_000_000))
	c := got.ByComponent["extract_llm"]
	if got.ClosedCounterfactual != 1 || c.CountedUSD != 2 || c.PastCapUSD != 2 {
		t.Errorf("configured: closed=%d counted=%v past=%v", got.ClosedCounterfactual, c.CountedUSD, c.PastCapUSD)
	}
	if got.CeilingConfigured["m1"] != 200_000 {
		t.Errorf("ledger C = %v / %v", got.CeilingConfigured, got.CeilingFrac)
	}
	if _, in := got.CeilingFrac["m1"]; in {
		t.Errorf("a configured-only model must not carry a table fraction: %v", got.CeilingFrac)
	}
	if tbl.CeilingFrac["m1"] != 1 {
		t.Errorf("table ledger frac = %v, want 1", tbl.CeilingFrac)
	}
}

// One configured conversation and one table conversation on the same model: the two maps agree
// (each source has its own entry) whatever the walk order.
func TestReplayCapCeilingMapsAgreeWhenSourcesMix(t *testing.T) {
	cfg := capTestRow(1, 100_000, 10_000, 100_000, "extract_llm", 1)
	cfg.Session, cfg.CPoint, cfg.CPointSource = "a", 200_000, "configured"
	tbl := capTestRow(2, 100_000, 10_000, 100_000, "extract_llm", 1)
	tbl.Session = "b"
	for _, rows := range [][]capRow{{cfg, tbl}, {tbl, cfg}} {
		l := walkReplayCap(rows, fixedWindow(1_000_000))
		if l.CeilingConfigured["m1"] != 200_000 || l.CeilingFrac["m1"] != 1 {
			t.Errorf("configured=%v frac=%v", l.CeilingConfigured, l.CeilingFrac)
		}
	}
}

// A client_default row (#963) is read back exactly like a configured one: the walk uses its absolute C
// and the ledger carries it in CeilingConfigured.
func TestReplayCapUsesAClientDefaultCompactionPoint(t *testing.T) {
	rows := []capRow{
		capTestRow(1, 100_000, 50_000, 100_000, "extract_llm", 1),
		capTestRow(2, 110_000, 50_000, 140_000, "extract_llm", 1),
		capTestRow(3, 120_000, 50_000, 160_000, "extract_llm", 1), // cf 210k: past 200k
		capTestRow(4, 130_000, 50_000, 170_000, "extract_llm", 1),
	}
	for i := range rows {
		rows[i].CPoint, rows[i].CPointSource = 200_000, "client_default"
	}
	got := walkReplayCap(rows, fixedWindow(1_000_000))
	c := got.ByComponent["extract_llm"]
	if got.ClosedCounterfactual != 1 || c.CountedUSD != 2 || c.PastCapUSD != 2 {
		t.Errorf("client_default: closed=%d counted=%v past=%v", got.ClosedCounterfactual, c.CountedUSD, c.PastCapUSD)
	}
	if got.CeilingConfigured["m1"] != 200_000 {
		t.Errorf("ledger C = %v / %v", got.CeilingConfigured, got.CeilingFrac)
	}
}

// A small compaction point: when C is at or below the assumed summary, the baseline cannot restart
// from S, or every later row reaches C at once and closes again. Claude Code reaches it with
// CLAUDE_CODE_AUTO_COMPACT_WINDOW=100k, which gives C = 67,000. The summary is capped at half of C, so
// the counterfactual closes once per real cycle and books one avoided compaction for it.
func TestReplayCapASmallCompactionPointClosesOncePerCycle(t *testing.T) {
	var rows []capRow
	for i := int64(1); i <= 10; i++ { // 10 rows that grow by 1,000 tokens each, all above C
		r := epochRow(i, 60_000+i*1_000, 0, 70_000+i*1_000, 0, 0)
		r.CPoint, r.CPointSource = 67_000, "configured"
		rows = append(rows, r)
	}
	l := walkReplayCap(rows, fixedWindow(200_000))
	if l.ClosedCounterfactual != 1 || l.ReopenedEpochs != 1 {
		t.Errorf("cf closes=%d reopened=%d, want 1/1: the summary restart must stay below C", l.ClosedCounterfactual, l.ReopenedEpochs)
	}
	l.priceAvoided(func(string) (modelinfo.Price, bool) { return modelinfo.Price{Output: 15e-6, CacheRead: 0.3e-6}, true })
	// One compaction: C = 67,000 read, and a summary of C/2 = 33,500 written.
	nearEq(t, "avoided", l.AvoidedCompactionUSD, 67_000*0.3e-6+33_500*15e-6)
}

// The summary of a close is capped at half of C, and it grows again from there. The next close comes when
// that summary plus the growth since the close reaches C: 33,500 + 33,500 = 67,000.
func TestReplayCapASmallCompactionPointClosesAgainAfterItsSummaryGrowsToC(t *testing.T) {
	mk := func(ts, before int64) capRow {
		r := epochRow(ts, before, 0, before+10_000, 0, 0)
		r.CPoint, r.CPointSource = 67_000, "configured"
		return r
	}
	rows := []capRow{
		mk(1, 60_000), // billed 70,000 >= 67,000: close 1, closedAt 60,000
		mk(2, 93_000), // 33,500 + 33,000 = 66,500: open
		mk(3, 93_500), // 33,500 + 33,500 = 67,000: close 2
		mk(4, 94_000), // 33,500 + 500: open
	}
	if l := walkReplayCap(rows, fixedWindow(200_000)); l.ClosedCounterfactual != 2 {
		t.Errorf("cf closes = %d, want 2", l.ClosedCounterfactual)
	}
}

// verdictRow is capTestRow with the client compaction verdict the proxy stored (#947).
func verdictRow(ts, before, removed, billed int64, comp string, usd float64, verdict string) capRow {
	r := capTestRow(ts, before, removed, billed, comp, usd)
	r.Verdict, r.HasVerdict = verdict, true
	return r
}

// #947: a row with a verdict closes the epoch on that row. The drop detector is not asked: here the
// transcript comes back within recoveryLookahead turns, which would rule the drop out, and no
// compaction request is in the rows at all.
func TestReplayCapClosesOnTheStoredVerdict(t *testing.T) {
	rows := []capRow{
		verdictRow(1, 100_000, 10_000, 100_000, "searchfold", 1, ""),
		verdictRow(2, 120_000, 10_000, 120_000, "searchfold", 1, ""),
		verdictRow(3, 30_000, 10_000, 30_000, "searchfold", 1, "unknown"), // the first request after it
		verdictRow(4, 125_000, 10_000, 125_000, "searchfold", 1, ""),
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	if l.ClosedClientCompaction != 1 {
		t.Fatalf("closed by client compaction = %d, want 1", l.ClosedClientCompaction)
	}
	nearEq(t, "past real", l.ByComponent["searchfold"].PastClientCompact, 2)
}

// #947: a row with a verdict of "" is not a compaction, even where the drop detector would read one:
// a compaction request went by and the transcript does not come back. That is the #585 case, a
// thread the tracker tells apart and the drop detector cannot.
func TestReplayCapAnEmptyVerdictIsNotACompaction(t *testing.T) {
	summary := verdictRow(3, 130_000, 0, 130_000, "", 0, "")
	summary.AgentCompaction = true
	rows := []capRow{
		verdictRow(1, 100_000, 10_000, 100_000, "searchfold", 1, ""),
		verdictRow(2, 120_000, 10_000, 120_000, "searchfold", 1, ""),
		summary,
		verdictRow(4, 30_000, 10_000, 30_000, "searchfold", 1, ""),
		verdictRow(5, 40_000, 10_000, 40_000, "searchfold", 1, ""),
	}
	l := walkReplayCap(rows, fixedWindow(1_000_000))
	if l.ClosedClientCompaction != 0 {
		t.Fatalf("closed by client compaction = %d, want 0: the verdict said none", l.ClosedClientCompaction)
	}
	// Control: the same rows with no verdict (written before #947) still close on the drop detector.
	for i := range rows {
		rows[i].HasVerdict = false
	}
	if l := walkReplayCap(rows, fixedWindow(1_000_000)); l.ClosedClientCompaction != 1 {
		t.Fatalf("control: rows without a verdict closed %d times, want 1", l.ClosedClientCompaction)
	}
}

// #947 through SQL: the verdict is stored, read back, and NULL (a row the tracker did not see) stays
// apart from "" (none).
func TestReplayLedgerThroughSQLReadsTheVerdict(t *testing.T) {
	db := openTestDB(t)
	mk := func(ts int64, before, after int, known bool, verdict string) *Event {
		e := mkEvent(ts, "s", "m1", before, after)
		e.TenantID = "t1"
		e.FreshInput, e.CacheRead = 1_000, int64(before)
		e.CacheMissReason = CacheHit
		e.TokenAccounting = AccountingComplete
		e.ClientCompaction, e.ClientCompactionKnown = verdict, known
		e.Components = []CompRow{{Component: "searchfold", Kind: "offload", Acted: true, Mutated: true,
			SavedGross: before - after, SavedUSD: 1}}
		return e
	}
	if err := db.insertBatch([]*Event{
		mk(DayMs+1, 100_000, 90_000, true, ""),
		mk(DayMs+2, 120_000, 110_000, true, ""),
		mk(DayMs+3, 30_000, 20_000, true, "unknown"), // the first request after the compaction
		mk(DayMs+4, 40_000, 30_000, false, ""),       // no verdict: NULL
	}); err != nil {
		t.Fatal(err)
	}
	var null, empty, unknown int
	if err := db.sql.QueryRow(`SELECT
		SUM(client_compaction IS NULL), SUM(client_compaction = ''), SUM(client_compaction = 'unknown')
		FROM requests`).Scan(&null, &empty, &unknown); err != nil {
		t.Fatal(err)
	}
	if null != 1 || empty != 2 || unknown != 1 {
		t.Fatalf("stored NULL/''/unknown = %d/%d/%d, want 1/2/1", null, empty, unknown)
	}
	l, err := db.ReplayLedgerFor(Filter{TenantAll: true}, testWindows{}, handPrice)
	if err != nil {
		t.Fatal(err)
	}
	if l.ClosedClientCompaction != 1 {
		t.Fatalf("closed by client compaction = %d, want 1 (the client_compaction column was not read)", l.ClosedClientCompaction)
	}
}

// A conversation whose rows run from the assumed point to a learned one (#1629) is walked with the
// NEWEST stored point, the learned one, in both walks. The ledger lists it as an absolute ceiling.
func TestWalksReadTheLearnedPointNotTheAssumedOne(t *testing.T) {
	table := func(string, int) compactionpoint.Point {
		return compactionpoint.Point{Frac: 1, Source: compactionpoint.WindowFallback}
	}
	conv := []capRow{
		{Model: "claude-opus-5", CPoint: 367_000, CPointSource: string(compactionpoint.ClaudeAssumed)},
		{Model: "claude-opus-5", CPoint: 500_000, CPointSource: string(compactionpoint.Learned)},
	}
	if p := capConversationPoint(conv, table, 1_000_000); p.Source != compactionpoint.Learned || p.Abs != 500_000 {
		t.Errorf("replay cap walk: %+v", p)
	}
	crow := []compactRow{
		{Model: "claude-opus-5", CPoint: 367_000, CPointSource: string(compactionpoint.ClaudeAssumed)},
		{Model: "claude-opus-5", CPoint: 500_000, CPointSource: string(compactionpoint.Learned)},
	}
	if p := episodeConversationPoint(crow, 1_000_000, table); p.Source != compactionpoint.Learned || p.Abs != 500_000 {
		t.Errorf("episode walk: %+v", p)
	}
	// An absolute client-side C is listed as a configured-kind ceiling, not as a fraction of the window.
	rows := []capRow{
		capTestRow(1, 100_000, 50_000, 100_000, "extract_llm", 1),
		capTestRow(2, 110_000, 50_000, 140_000, "extract_llm", 1),
	}
	for i := range rows {
		rows[i].Model, rows[i].CPoint, rows[i].CPointSource = "m1", 367_000, string(compactionpoint.ClaudeAssumed)
	}
	led := walkReplayCap(rows, fixedWindow(1_000_000))
	if led.CeilingConfigured["m1"] != 367_000 || len(led.CeilingFrac) != 0 {
		t.Errorf("ledger ceilings: configured=%v frac=%v", led.CeilingConfigured, led.CeilingFrac)
	}
}
