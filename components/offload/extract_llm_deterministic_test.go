package offload

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

// extractCalls reads the number of billed extraction calls recorded for one component, the
// same snapshot the other Gross* helpers in this package read.
func extractCalls(name string) int64 {
	if s := metricsExtractByComponent(name); s != nil {
		return s.Calls
	}
	return 0
}

// neverCalledModel records whether Complete ran, so a fixture that actually needs the
// `deterministic` strategy can prove the model was never consulted, not merely that a
// result came back some other way. Mode: "deterministic" never touches `model`
// (DeterministicProject takes no Model at all) — see extract.go's rawStrategyOrder, which
// returns []string{"deterministic"} for that mode.
//
// Complete runs on a goroutine runCall starts (extract_llm.go's `go func(k int) {...}`),
// never the test goroutine, so it must not call t.Fatal/t.Fatalf/t.FailNow itself —
// testing's own contract restricts those to the goroutine running the test. It sets an
// atomic flag instead; the test asserts on the flag with t.Errorf after Offload returns,
// and Complete also returns an error so a call that does slip through cannot be mistaken
// for a real compaction result.
type neverCalledModel struct{ called atomic.Bool }

func (m *neverCalledModel) Complete(context.Context, string) (string, error) {
	m.called.Store(true)
	return "", errors.New("neverCalledModel: Complete must not be invoked by the " +
		"deterministic strategy")
}

// newDeterministicTestComponent is newTimeoutTestComponent's shape (see its own comment for
// why the registered constructor is mandatory here), but with `strategy: deterministic`,
// so the only strategy rawStrategyOrder offers is the one that sends no provider call. It
// returns the component and the model, so the caller can assert on neverCalledModel.called
// after Offload returns.
func newDeterministicTestComponent(t *testing.T) (*ExtractLLM, *neverCalledModel) {
	t.Helper()
	model := &neverCalledModel{}
	c, err := newExtractLLM([]byte("min_tokens: 1\nstrategy: deterministic\neconomic_gate: false\n"))
	if err != nil {
		t.Fatalf("newExtractLLM: %v", err)
	}
	e, ok := c.(*ExtractLLM)
	if !ok {
		t.Fatalf("newExtractLLM returned %T, want *ExtractLLM", c)
	}
	e.modelClient = model
	e.mode = markerFull
	return e, model
}

// THE DEFECT (#1901): extract_llm wrote a ModelCall row, counted a model call and fed the
// ratio tracker for an extraction that sent no provider call at all. This happens when the
// only strategy that runs is `deterministic` — DeterministicProject never touches the model,
// so the "call" was free, yet the component recorded it exactly like a real one.
//
// This pins the fix's three parts at once: no ledger row, no RecordExtractionCall sample, no
// ratio observation — but the splice still happens and the saving is still booked on the
// component's own metrics, because a deterministic reduction is real work even though it
// cost nothing.
func TestExtractLLMDeterministicModeSendsNoProviderCall(t *testing.T) {
	e, model := newDeterministicTestComponent(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	// Well over sampleChars (4000 chars): large enough that the deterministic window is a
	// real reduction of the body, not a no-op that validateExtraction would refuse.
	body := strings.Repeat("2026-08-31T10:00:00Z INFO worker: processed batch\n", 400)
	req := &bschemas.BifrostChatRequest{Input: []bschemas.ChatMessage{
		userMsg("summarize the worker log"), toolResultMsg(body),
	}}
	c := pricedCtx("deterministic-no-call", st, model)
	rep := &components.Report{Component: "extract_llm"}
	callsBefore := extractCalls("extract_llm")
	savedBefore := extractGrossSaved("extract_llm")
	valueBefore := extractGrossValue("extract_llm")
	ratioBefore := e.ratios.ratio()
	removedBefore, totalBefore := trackerState(&e.ratios)

	if _, err := e.Offload(req, rep, c); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}

	// THE MODEL WAS NEVER CONSULTED. Asserted here, in the test goroutine, after Offload has
	// returned — runCall's own goroutines (extract_llm.go's `go func(k int) {...}`) have all
	// finished by then, so neverCalledModel.called cannot still be written concurrently with
	// this read.
	if model.called.Load() {
		t.Error("the deterministic strategy consulted the model; it must never touch it")
	}

	// PRECONDITION: the splice actually happened, or none of the assertions below mean
	// anything.
	spliced := schema.MessageText(req.Input[1])
	if spliced == body {
		t.Fatal("the candidate was not spliced, so this fixture exercises nothing")
	}

	// THE LEDGER: no row for a call that was never sent.
	if len(rep.Calls) != 0 {
		t.Errorf("rep.Calls = %+v, want none: a deterministic run sent no provider call, so "+
			"there is nothing for a ModelCall row to describe", rep.Calls)
	}
	// THE CALL COUNTER: not incremented.
	if got := extractCalls("extract_llm") - callsBefore; got != 0 {
		t.Errorf("llm call counter moved by %d; a deterministic run must not be counted as a "+
			"billed model call", got)
	}
	// THE RATIO TRACKER: not fed. It prices a provider call, and this run sent none.
	if got := e.ratios.ratio(); got != ratioBefore {
		t.Errorf("e.ratios.ratio() moved from %v to %v: a deterministic run must not teach "+
			"the economic gate that a provider call this cheap is the going rate", ratioBefore, got)
	}
	removedAfter, totalAfter := trackerState(&e.ratios)
	if removedAfter != removedBefore || totalAfter != totalBefore {
		t.Errorf("e.ratios accumulators moved (removed %d->%d, total %d->%d) on a run that "+
			"sent no provider call", removedBefore, removedAfter, totalBefore, totalAfter)
	}

	// THE SAVING: still booked. A deterministic reduction is real work, and the component's
	// own saving metrics are not the ratio tracker.
	if got := extractGrossSaved("extract_llm") - savedBefore; got <= 0 {
		t.Errorf("RecordExtractionSaving booked %d tokens for a real splice, want a positive "+
			"saving", got)
	}
	if got := extractGrossValue("extract_llm") - valueBefore; got <= 0 {
		t.Errorf("RecordExtractionValue booked %v for a real splice, want a positive value", got)
	}
}

// A DETERMINISTIC RUN STILL GETS A DEBUG ROW, even though it gets no ledger row (#1901): the
// ledger row and the per-component counters are deliberately dropped because nothing was
// billed, but an operator with DEBUG on still needs a per-candidate trace to see what the
// strategy did — otherwise a `strategy: deterministic` deployment is the one mode with no
// trace left at all once #1901's ledger row goes away. The row carries `billed: false`
// rather than the zeroed latency/model/token fields being left to imply it.
func TestExtractLLMDeterministicModeStillLogsADebugRow(t *testing.T) {
	e, model := newDeterministicTestComponent(t)
	ctx, buf := debugCtx(t)
	body := strings.Repeat("2026-08-31T10:00:00Z INFO worker: processed batch\n", 400)
	req := &bschemas.BifrostChatRequest{Input: []bschemas.ChatMessage{
		userMsg("summarize the worker log"), toolResultMsg(body),
	}}
	c := &components.Ctx{
		Session: "det-debug-row", Store: store.NewMemory(store.Options{MaxEntries: 400}),
		Ctx: ctx, Model: components.ModelSpec{Static: model, Incoming: model},
	}
	rep := &components.Report{Component: "extract_llm"}
	if _, err := e.Offload(req, rep, c); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if len(rep.Calls) != 0 {
		t.Fatalf("rep.Calls = %+v, want none: this test is about the debug row surviving the "+
			"ledger row's absence, not about the ledger itself", rep.Calls)
	}

	got := records(t, buf, "cg.extract_llm.call")
	if len(got) != 1 {
		t.Fatalf("got %d cg.extract_llm.call records, want 1 — the one candidate that ran the "+
			"deterministic strategy. Log was:\n%s", len(got), buf.String())
	}
	rec := got[0]
	if rec["billed"] != false {
		t.Errorf(`billed = %v, want false: this row describes a run that sent no provider call`,
			rec["billed"])
	}
	if rec["strategy"] != "deterministic" {
		t.Errorf("strategy = %v, want %q", rec["strategy"], "deterministic")
	}
	if rec["accepted"] != true {
		t.Errorf("accepted = %v, want true: the splice happened and phase 3 must still fill "+
			"this in for a no-call row", rec["accepted"])
	}
	if st, _ := rec["saved_tokens"].(float64); st <= 0 {
		t.Errorf("saved_tokens = %v, want a positive figure on an accepted splice", rec["saved_tokens"])
	}
	if rec["session"] != "det-debug-row" {
		t.Errorf("session = %v, want det-debug-row", rec["session"])
	}
}

// The normal model-call path must still record all three — this is the fixture
// TestExtractLLMDeterministicModeSendsNoProviderCall's assertions are a NEGATIVE of, so a
// mutant that stops recording calls across the board would pass the deterministic test
// vacuously without this one.
func TestExtractLLMModelCallPathStillRecordsEverything(t *testing.T) {
	model := &shrinkingModel{}
	e := newTimeoutTestComponent(t, model) // min_tokens: 1, strategy: code, gate off
	st := store.NewMemory(store.Options{MaxEntries: 400})
	body := strings.Repeat("2026-08-31T10:00:00Z INFO worker: processed batch\n", 400)
	req := &bschemas.BifrostChatRequest{Input: []bschemas.ChatMessage{
		userMsg("summarize the worker log"), toolResultMsg(body),
	}}
	c := pricedCtx("model-call-still-recorded", st, model)
	rep := &components.Report{Component: "extract_llm"}
	callsBefore := extractCalls("extract_llm")
	ratioBefore := e.ratios.ratio()

	if _, err := e.Offload(req, rep, c); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if model.calls == 0 {
		t.Fatal("the model was never called, so this fixture proves nothing about the normal path")
	}
	if len(rep.Calls) != 1 {
		t.Fatalf("rep.Calls = %+v, want exactly one row for the one call that was sent", rep.Calls)
	}
	if got := extractCalls("extract_llm") - callsBefore; got != 1 {
		t.Errorf("llm call counter moved by %d, want 1", got)
	}
	if got := e.ratios.ratio(); got == ratioBefore {
		t.Error("e.ratios.ratio() did not move: a real provider call must still feed the " +
			"economic gate")
	}
}
