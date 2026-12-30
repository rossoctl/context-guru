package offload

import (
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/store"
)

// These tests cover context-guru#1910: components.Report's SummaryGateBasis/SummaryGateTokens/
// SummaryReserveWritten/SummaryReserveUsed/SummaryReserveAgeS, which feed cg.summary.* (events.md
// §6.9.1) via cgevents.SummaryFactsFor. One test per field, plus the back-compat case for a
// checkpoint persisted before ReserveCommittedAtUnix existed.

// TestCacheAwareBooksGateBasisAndTokens covers cg.summary.gate_basis/.gate_tokens: Trigger.Fires
// always compares against the request's own thread (c.PrevBilledInputThread), so basis is
// "thread" whenever the gate runs at all.
func TestCacheAwareBooksGateBasisAndTokens(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	model := &capturingModel{out: "<summary>explored the handler, 3 tests fail.</summary>"}
	s.modelClient = model
	st := store.NewMemory(store.Options{MaxEntries: 400})

	msgs := caTranscript(3)
	turn := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), msgs...)}
	ctx := caGatedCtx("ca-facts-gate", st, "warm", 0, false, 5000)
	var rep components.Report
	if _, err := s.Offload(turn, &rep, ctx); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if rep.SummaryGateBasis != "thread" {
		t.Errorf("SummaryGateBasis = %q, want %q", rep.SummaryGateBasis, "thread")
	}
	if rep.SummaryGateTokens != 5000 {
		t.Errorf("SummaryGateTokens = %d, want 5000 (c.PrevBilledInputThread)", rep.SummaryGateTokens)
	}
}

// TestCacheAwareGateBasisEmptyWhenGateNeverEvaluated covers the nil-when-not-evaluated side: a
// transcript too short for keep_last_turns declines with "summary_span_empty" before the
// component even computes a span to reuse or summarize, so SummaryGateBasis must stay "" rather
// than report a comparison the component never made.
//
// A side request (ThreadInherits && !DeclaresTools) is NOT this case: it still reaches tryReuse
// unconditionally (Offload's own comment on why reuse is unconditional on the trigger), which is
// exactly the turn SummaryReserveUsed needs the gate facts booked on too (round-1 review of
// context-guru#1910) — so a side request DOES get SummaryGateBasis/.Tokens now, same as any
// other turn that reaches a real span.
func TestCacheAwareGateBasisEmptyWhenGateNeverEvaluated(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	st := store.NewMemory(store.Options{MaxEntries: 400})

	// A single message: keep_last_turns: 1 leaves nothing to summarize (end <= start), so
	// Offload declines with "summary_span_empty" before computing phase or calling tryReuse.
	msgs := caTranscript(0)
	turn := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), msgs...)}
	ctx := caGatedCtx("ca-facts-no-gate", st, "warm", 0, false, 5000)
	var rep components.Report
	if _, err := s.Offload(turn, &rep, ctx); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if rep.Gates["summary_span_empty"] == 0 {
		t.Fatalf("precondition: want a summary_span_empty decline (gates: %v)", rep.Gates)
	}
	if rep.SummaryGateBasis != "" {
		t.Errorf("SummaryGateBasis = %q, want \"\": an empty span never reaches a real span to gate", rep.SummaryGateBasis)
	}
}

// TestCacheAwareReserveWrittenAndAgeOnAWarmTurn covers cg.summary.reserve_written/.reserve_age_s:
// a warm turn that finds a reserve (but does not graduate it) still reports its size and age.
func TestCacheAwareReserveWrittenAndAgeOnAWarmTurn(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\nresummarize_tokens: 50\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: pre_expiry\n")
	model := &capturingModel{out: "<summary>explored the handler, 3 tests fail.</summary>"}
	s.modelClient = model
	st := store.NewMemory(store.Options{MaxEntries: 400})

	msgs := caTranscript(3)
	turn1 := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), msgs...)}
	ctx := caGatedCtx("ca-facts-reserve-warm", st, "pre_expiry", 0, false, 0)
	var rep components.Report
	if _, err := s.Offload(turn1, &rep, ctx); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if !WaitForSummaryForTest(ctx.Session, 5*time.Second) {
		t.Fatal("turn 1's summary never landed")
	}
	cp, ok := loadCheckpoint(ctx)
	if !ok || !cp.Reserved {
		t.Fatalf("precondition: want a reserved checkpoint (gates: %v)", rep.Gates)
	}
	if cp.ReserveTokens <= 0 {
		t.Fatalf("precondition: want ReserveTokens > 0, got %d", cp.ReserveTokens)
	}

	// Turn 2: warm. The reserve is found but must not graduate -- still report written/age.
	turn2 := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), msgs...)}
	rep = components.Report{}
	if _, err := s.Offload(turn2, &rep, caGatedCtx("ca-facts-reserve-warm", st, "warm", 0, false, 0)); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if rep.SummaryReserveWritten == nil || *rep.SummaryReserveWritten != cp.ReserveTokens {
		t.Errorf("SummaryReserveWritten = %v, want %d", rep.SummaryReserveWritten, cp.ReserveTokens)
	}
	if rep.SummaryReserveAgeS == nil {
		t.Error("SummaryReserveAgeS is nil, want a real age: the checkpoint carries a commit time")
	} else if *rep.SummaryReserveAgeS < 0 {
		t.Errorf("SummaryReserveAgeS = %d, want >= 0", *rep.SummaryReserveAgeS)
	}
	if rep.SummaryReserveUsed != nil {
		t.Errorf("SummaryReserveUsed = %v, want nil: a warm turn must not graduate the reserve", rep.SummaryReserveUsed)
	}
}

// TestCacheAwareReserveUsedOnAColdTurn covers cg.summary.reserve_used: the cold turn that
// graduates the reserve reports it as used.
func TestCacheAwareReserveUsedOnAColdTurn(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\nresummarize_tokens: 50\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: pre_expiry\n")
	model := &capturingModel{out: "<summary>explored the handler, 3 tests fail.</summary>"}
	s.modelClient = model
	st := store.NewMemory(store.Options{MaxEntries: 400})

	msgs := caTranscript(3)
	turn1 := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), msgs...)}
	ctx := caGatedCtx("ca-facts-reserve-cold", st, "pre_expiry", 0, false, 0)
	var rep components.Report
	if _, err := s.Offload(turn1, &rep, ctx); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if !WaitForSummaryForTest(ctx.Session, 5*time.Second) {
		t.Fatal("turn 1's summary never landed")
	}
	cp, ok := loadCheckpoint(ctx)
	if !ok || !cp.Reserved {
		t.Fatalf("precondition: want a reserved checkpoint (gates: %v)", rep.Gates)
	}

	turn2 := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), msgs...)}
	rep = components.Report{}
	if _, err := s.Offload(turn2, &rep, caGatedCtx("ca-facts-reserve-cold", st, "cold", 0, false, 0)); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if rep.SummaryReserveUsed == nil || *rep.SummaryReserveUsed != cp.ReserveTokens {
		t.Errorf("SummaryReserveUsed = %v, want %d", rep.SummaryReserveUsed, cp.ReserveTokens)
	}
	if rep.SummaryReserveWritten == nil || *rep.SummaryReserveWritten != cp.ReserveTokens {
		t.Errorf("SummaryReserveWritten = %v, want %d", rep.SummaryReserveWritten, cp.ReserveTokens)
	}
}

// TestCacheAwareReserveAgeNilForACheckpointWithNoCommitTime is the back-compat case:
// sumCheckpoint.ReserveCommittedAtUnix did not exist before this change, so a checkpoint
// persisted by an older build decodes it as 0. Both SummaryReserveAgeS and SummaryReserveWritten
// must report nil then, never a 0 or epoch-based value: ReserveTokens == 0 on such a checkpoint
// is an unmeasured placeholder, not a real reserve of size 0 (round-1 review finding).
func TestCacheAwareReserveAgeNilForACheckpointWithNoCommitTime(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\nresummarize_tokens: 50\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: pre_expiry\n")
	st := store.NewMemory(store.Options{MaxEntries: 400})
	ctx := caGatedCtx("ca-facts-reserve-old", st, "warm", 0, false, 0)

	msgs := caTranscript(3)
	span := msgs[1:3]
	// Write a checkpoint shaped like one an older build left behind: Reserved true, ReserveTokens
	// and ReserveCommittedAtUnix both at their zero value (fields an old build never set).
	saveCheckpoint(ctx, sumCheckpoint{
		SummaryMsg:   "<summary>stub</summary>",
		CoveredCount: 2,
		CoveredHash:  spanHash(span),
		Reserved:     true,
	})

	turn := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), msgs...)}
	var rep components.Report
	if _, err := s.Offload(turn, &rep, ctx); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	if rep.SummaryReserveAgeS != nil {
		t.Errorf("SummaryReserveAgeS = %v, want nil: the checkpoint carries no commit time", *rep.SummaryReserveAgeS)
	}
	if rep.SummaryReserveWritten != nil {
		t.Errorf("SummaryReserveWritten = %v, want nil: the checkpoint carries no commit time, "+
			"so its ReserveTokens is an unmeasured placeholder, not a real size", *rep.SummaryReserveWritten)
	}
}
