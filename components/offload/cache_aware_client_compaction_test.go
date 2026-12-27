package offload

import (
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
