package offload

import (
	"reflect"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/store"
)

const caCompactionCfg = "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n" +
	"trigger:\n  min_request_frac: 0\n  cache_state: any\n"

// runCA runs one Offload on a fresh 3-exchange transcript and returns the report.
func runCA(t *testing.T, s *CacheAwareSummarizer, ctx *components.Ctx) components.Report {
	t.Helper()
	req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), caTranscript(3)...)}
	var rep components.Report
	if _, err := s.Offload(req, &rep, ctx); err != nil {
		t.Fatalf("Offload must fail open: %v", err)
	}
	return rep
}

// The client's own compaction request commissions nothing, in every cache phase: no cold deferral, no
// sync or async call, no keep-alive candidate. A normal request of the same shape still commissions
// (the control: the same transcript, ClientCompaction false).
func TestCacheAwareClientCompactionCommissionsNothing(t *testing.T) {
	cases := []struct {
		phase      string
		compaction bool
		wantDefer  bool // a held cold deferral
		wantCall   bool // the model is called after the host hook ran and the call finished
	}{
		{"cold", true, false, false},
		{"warm", true, false, false},
		{"unknown", true, false, false},
		{"cold", false, true, true}, // control: today's behavior
		{"warm", false, false, true},
		{"unknown", false, false, true},
	}
	for _, tc := range cases {
		name := tc.phase + "/compaction"
		if !tc.compaction {
			name = tc.phase + "/normal"
		}
		t.Run(name, func(t *testing.T) {
			s := newCacheAware(t, caCompactionCfg)
			model := &capturingModel{out: "<summary>ok</summary>"}
			s.modelClient = model
			st := store.NewMemory(store.Options{MaxEntries: 400})
			ctx := caGatedCtx("ca-compaction-"+name, st, tc.phase, 0, false, 0)
			ctx.ClientCompaction = tc.compaction
			gatedBefore, _ := CacheAwareClientCompactionStats()

			rep := runCA(t, s, ctx)

			if got := deferralPending(ctx.Session); got != tc.wantDefer {
				t.Fatalf("deferral held = %v, want %v (gates %v, events %v)", got, tc.wantDefer, rep.Gates, rep.Events)
			}
			if tc.compaction {
				if rep.Gates["client_compaction"] == 0 {
					t.Errorf("the skip must say why: want gate client_compaction, got %v", rep.Gates)
				}
				if gated, _ := CacheAwareClientCompactionStats(); gated != gatedBefore+1 {
					t.Errorf("gated counter = %d, want %d", gated, gatedBefore+1)
				}
				if _, _, _, ok := KeepAliveSubstitute(ctx.Session); ok {
					t.Error("a keep-alive candidate was registered for a compaction request")
				}
			} else if rep.Gates["client_compaction"] != 0 {
				t.Errorf("a normal request must not hit the compaction gate: %v", rep.Gates)
			}
			// The host hook runs when the response ends, then any detached call is awaited.
			ResolveDeferredCacheAwareSummary(ctx.Session, ctx.Thread)
			WaitForSummaryForTest(ctx.Session, 5*time.Second)
			if (model.calls > 0) != tc.wantCall {
				t.Errorf("model calls = %d, want a call = %v", model.calls, tc.wantCall)
			}
			if _, ok := loadCheckpoint(ctx); ok != tc.wantCall {
				t.Errorf("checkpoint committed = %v, want %v", ok, tc.wantCall)
			}
		})
	}
}

// A commission an earlier turn still holds belongs to the transcript the client is about to replace. The
// compaction request drops it, so neither the host hook nor the fallback timer pays for it.
func TestCacheAwareClientCompactionDropsAHeldDeferral(t *testing.T) {
	s := newCacheAware(t, caCompactionCfg)
	model := &capturingModel{out: "<summary>ok</summary>"}
	s.modelClient = model
	st := store.NewMemory(store.Options{MaxEntries: 400})

	first := caGatedCtx("ca-compaction-held", st, "cold", 0, false, 0)
	if rep := runCA(t, s, first); rep.Events["cold_commission_deferred"] == 0 {
		t.Fatalf("precondition: the first request must hold a deferral (%v %v)", rep.Gates, rep.Events)
	}
	if !deferralPending(first.Session) {
		t.Fatal("precondition: no deferral is held")
	}
	_, droppedBefore := CacheAwareClientCompactionStats()

	compaction := caGatedCtx("ca-compaction-held", st, "cold", 0, false, 0)
	compaction.ClientCompaction = true
	runCA(t, s, compaction)

	if deferralPending(first.Session) {
		t.Fatal("the held deferral survived the compaction request")
	}
	if _, dropped := CacheAwareClientCompactionStats(); dropped != droppedBefore+1 {
		t.Errorf("dropped counter = %d, want %d", dropped, droppedBefore+1)
	}
	ResolveDeferredCacheAwareSummary(first.Session, first.Thread)
	WaitForSummaryForTest(first.Session, 2*time.Second)
	if model.calls != 0 {
		t.Errorf("the model was called %d times for a dropped commission, want 0", model.calls)
	}
}

// DropDeferredCacheAwareSummary is what lifecycle.Finish runs for a compaction request the pipeline did
// not see (a bypassed one): it discards both registries and starts no call.
func TestDropDeferredCacheAwareSummaryDiscardsWithoutACall(t *testing.T) {
	s := newCacheAware(t, caCompactionCfg)
	model := &capturingModel{out: "<summary>ok</summary>"}
	s.modelClient = model
	st := store.NewMemory(store.Options{MaxEntries: 400})
	ctx := caGatedCtx("ca-compaction-drop", st, "cold", 0, false, 0)
	runCA(t, s, ctx)
	if !deferralPending(ctx.Session) {
		t.Fatal("precondition: no deferral is held")
	}

	DropDeferredCacheAwareSummary(ctx.Session, ctx.Thread)

	if deferralPending(ctx.Session) {
		t.Fatal("the deferral is still held after the drop")
	}
	ResolveDeferredCacheAwareSummary(ctx.Session, ctx.Thread)
	WaitForSummaryForTest(ctx.Session, 2*time.Second)
	if model.calls != 0 {
		t.Errorf("the model was called %d times, want 0", model.calls)
	}
	// A drop with nothing held is a no-op.
	DropDeferredCacheAwareSummary(ctx.Session, ctx.Thread)
}

// The compaction request forwards exactly the body it forwarded before the gate existed. Only the paid
// steps go. With a stale checkpoint on the thread (its tail grew past resummarize_tokens):
//   - cold: the old path deferred a commission and forwarded the request UNTOUCHED, so it still does;
//   - warm: the old path started a call and forwarded the stale REPLAY, so it still does.
//
// The reference is the same request with ClientCompaction false, which runs the unchanged old code.
func TestCacheAwareClientCompactionKeepsTheForwardedBodyWithAStaleCheckpoint(t *testing.T) {
	const cfg = "keep_last_turns: 2\nmin_tokens: 10\nresummarize_tokens: 50\n" +
		"trigger:\n  min_messages: 4\n  min_request_tokens: 10\n  min_request_frac: 0\n  cache_state: any\n" +
		"instruction_role: user\n"
	for _, tc := range []struct {
		phase      string
		wantReplay bool // the old result: a shorter body (replay) rather than the full transcript
	}{{"cold", false}, {"warm", true}} {
		t.Run(tc.phase, func(t *testing.T) {
			forwarded := func(compaction bool) ([]bschemas.ChatMessage, int64) {
				session := "ca-compaction-stale-" + tc.phase + map[bool]string{true: "-c", false: "-n"}[compaction]
				s := newCacheAware(t, cfg)
				model := &capturingModel{out: "<summary>explored the handler.</summary>"}
				s.modelClient = model
				st := store.NewMemory(store.Options{MaxEntries: 400})

				in := caFixture()
				// Turn 1 (phase unknown) commissions the checkpoint.
				if t1, _ := caTurn(t, s, caGatedCtx(session, st, "unknown", 0, false, 0), in); len(t1.Input) != len(in) {
					t.Fatal("turn 1 must forward untouched")
				}
				if !WaitForSummaryForTest(session, 5*time.Second) {
					t.Fatal("the checkpoint never landed")
				}
				// Turn 2: a big new tool exchange, so the checkpoint is stale.
				in2 := append(append([]bschemas.ChatMessage(nil), in...), caToolPair("running the suite", "bash", `{"c":"go test"}`, "call_9",
					strings.Repeat("go test ./... output line with a failure in pkg/x\n", 60))...)
				in2 = append(in2, caMsg(bschemas.ChatMessageRoleUser, "and now?"))
				c2 := caGatedCtx(session, st, tc.phase, 0, false, 0)
				c2.ClientCompaction = compaction
				callsBefore := model.calls
				t2, _ := caTurn(t, s, c2, in2)
				// Let the host hook and any detached call finish, then count the calls turn 2 caused.
				ResolveDeferredCacheAwareSummary(session, c2.Thread)
				WaitForSummaryForTest(session, 5*time.Second)
				return t2.Input, model.calls - callsBefore
			}
			normal, normalCalls := forwarded(false)
			compaction, compactionCalls := forwarded(true)

			if !reflect.DeepEqual(normal, compaction) {
				t.Errorf("the compaction request forwards %d messages, the old code forwarded %d: the body must not change",
					len(compaction), len(normal))
			}
			if full := len(caFixture()) + 3; (len(compaction) < full) != tc.wantReplay {
				t.Errorf("forwarded %d of %d messages; a stale replay is expected = %v", len(compaction), full, tc.wantReplay)
			}
			if normalCalls != 1 {
				t.Errorf("control: the ordinary request caused %d calls, want 1", normalCalls)
			}
			if compactionCalls != 0 {
				t.Errorf("the compaction request caused %d calls, want 0", compactionCalls)
			}
		})
	}
}
