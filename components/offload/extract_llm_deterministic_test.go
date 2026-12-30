package offload

import (
	"context"
	"strings"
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

// neverCalledModel fails the test the moment Complete runs. Mode: "deterministic" never
// touches `model` (DeterministicProject takes no Model at all) — see extract.go's
// rawStrategyOrder, which returns []string{"deterministic"} for that mode — so a fixture
// that actually needs this strategy must prove the model was never consulted, not merely
// that a result came back some other way.
type neverCalledModel struct{ t *testing.T }

func (m *neverCalledModel) Complete(context.Context, string) (string, error) {
	m.t.Fatal("neverCalledModel.Complete was invoked: the deterministic strategy must never " +
		"touch the model")
	return "", nil
}

// newDeterministicTestComponent is newTimeoutTestComponent's shape (see its own comment for
// why the registered constructor is mandatory here), but with `strategy: deterministic`,
// so the only strategy rawStrategyOrder offers is the one that sends no provider call.
func newDeterministicTestComponent(t *testing.T) *ExtractLLM {
	t.Helper()
	model := &neverCalledModel{t: t}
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
	return e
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
	e := newDeterministicTestComponent(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	// Well over sampleChars (4000 chars): large enough that the deterministic window is a
	// real reduction of the body, not a no-op that validateExtraction would refuse.
	body := strings.Repeat("2026-08-31T10:00:00Z INFO worker: processed batch\n", 400)
	req := &bschemas.BifrostChatRequest{Input: []bschemas.ChatMessage{
		userMsg("summarize the worker log"), toolResultMsg(body),
	}}
	c := pricedCtx("deterministic-no-call", st, e.modelClient)
	rep := &components.Report{Component: "extract_llm"}
	callsBefore := extractCalls("extract_llm")
	savedBefore := extractGrossSaved("extract_llm")
	valueBefore := extractGrossValue("extract_llm")
	ratioBefore := e.ratios.ratio()
	removedBefore, totalBefore := trackerState(&e.ratios)

	if _, err := e.Offload(req, rep, c); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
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
