package offload

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
)

// recordingAsker is a fake dispatcher: it records, per call, whether the call's context carried the
// "billed elsewhere" mark (rossoctl/cortex#2199).
type recordingAsker struct {
	inner  components.PrefixAsker
	marked atomic.Value // bool: the mark seen by the last call
	n      int64
}

func (r *recordingAsker) Ask(ctx context.Context, session, ask string) (string, components.PrefixUsage, error) {
	atomic.AddInt64(&r.n, 1)
	r.marked.Store(components.BilledElsewhere(ctx))
	return r.inner.Ask(ctx, session, ask)
}

func (r *recordingAsker) wasMarked(t *testing.T) bool {
	t.Helper()
	if atomic.LoadInt64(&r.n) == 0 {
		t.Fatal("the asker was never called, so the mark check is vacuous")
	}
	return r.marked.Load().(bool)
}

// The sweep's question at a ping is booked by the keeper: marked.
func TestSweepQuestionAtAPingIsBilledElsewhere(t *testing.T) {
	asker := &recordingAsker{inner: pingAsker()}
	e := shippedSweep(t, "")
	key, _ := registered(t, e, "billed-ping", asker, newMemStore(), deepCandidates(1))
	dispatch, _, reason, ok := SweepPingSubstitute(key)
	if !ok {
		t.Fatalf("no question offered (reason %q)", reason)
	}
	dispatch(time.Second, SweepPingWait{})
	if !asker.wasMarked(t) {
		t.Fatal("the sweep question at a ping was not marked as billed elsewhere")
	}
}

// The warm question has no ping row: the meter is its only record, so it is NOT marked.
func TestWarmQuestionIsNotBilledElsewhere(t *testing.T) {
	asker := &recordingAsker{inner: pingAsker()}
	r := newWarmRig(t, "billed-warm", warmCfg, payingTail(), 1.0)
	r.askerAny = asker
	for i := 0; i < 3; i++ {
		r.request(nil)
	}
	r.forward()
	if asker.wasMarked(t) {
		t.Fatal("the warm question was marked as billed elsewhere")
	}
}

// The keeper's summary substitute is booked on the ping row: marked.
func TestSummarySubstituteIsBilledElsewhere(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 2\nmin_tokens: 10\nresummarize_tokens: 6000\n"+
		"instruction_role: auto\n"+
		"trigger:\n  min_messages: 4\n  min_request_tokens: 10\n  min_request_frac: 0\n  cache_state: pre_expiry\n")
	asker := &recordingAsker{inner: &fakePrefixAsker{out: "<summary>ok</summary>"}}
	ctx := caCtxNoModel("billed-summary-ka", asker)
	const ttl = 5 * 60 * 1000
	ctx.CacheTTLMs, ctx.IdleMs = ttl, 30*1000
	t.Cleanup(func() { ClearKeepAliveCandidate(ctx.Session) })
	req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), caFixture()...)}
	var rep components.Report
	if _, err := s.Offload(req, &rep, ctx); err != nil {
		t.Fatal(err)
	}
	dispatch, _, _, ok := KeepAliveSubstitute(ctx.Session)
	if !ok {
		t.Fatal("no keep-alive candidate registered")
	}
	if res := dispatch(5 * time.Second); !res.Committed {
		t.Fatal("the substitute did not commit")
	}
	if !asker.wasMarked(t) {
		t.Fatal("the summary substitute was not marked as billed elsewhere")
	}
}

// The summary a turn commissions is carried by no ping row: NOT marked.
func TestTurnTriggeredSummaryIsNotBilledElsewhere(t *testing.T) {
	s := newCacheAware(t, caBaseCfg+"instruction_role: user\n")
	asker := &recordingAsker{inner: &fakePrefixAsker{out: "<summary>ok</summary>"}}
	ctx := caCtxNoModel("billed-summary-turn", asker)
	req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), caFixture()...)}
	var rep components.Report
	if _, err := s.Offload(req, &rep, ctx); err != nil {
		t.Fatal(err)
	}
	ResolveDeferredCacheAwareSummary(ctx.Session, ctx.Thread)
	if !WaitForSummaryForTest(ctx.Session, 5*time.Second) {
		t.Fatalf("no summary was commissioned (gates: %v)", rep.Gates)
	}
	if asker.wasMarked(t) {
		t.Fatal("the turn-triggered summary was marked as billed elsewhere")
	}
}
