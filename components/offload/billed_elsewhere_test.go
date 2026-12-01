package offload

import (
	"context"
	"sync"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dispatch"
)

// Tests for the "billed elsewhere" mark (rossoctl/cortex#2199). Two levels:
//   - the asker level: a recording asker sees the mark on the ctx it gets, through each production
//     branch (Ask, AskCovered, AskRead);
//   - the Dispatcher level: a recording dispatch.Dispatcher under the real cheapmodel client sees the
//     mark on the ctx that Do receives. That is the ctx a metered host reads. It covers all branches,
//     because every one ends in send().

// callLog keeps the mark of EVERY call, not only the last.
type callLog struct {
	mu    sync.Mutex
	marks []bool
	via   []string
}

func (l *callLog) note(ctx context.Context, via string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.marks = append(l.marks, components.BilledElsewhere(ctx))
	l.via = append(l.via, via)
}

// check fails when there was no call, or when any call differs from want.
func (l *callLog) check(t *testing.T, label string, want bool) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.marks) == 0 {
		t.Fatalf("%s: no call was made, so the check is vacuous", label)
	}
	for i, m := range l.marks {
		if m != want {
			t.Errorf("%s: call %d (%s) has BilledElsewhere=%v, want %v", label, i, l.via[i], m, want)
		}
	}
}

func (l *callLog) usedBranch(via string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, v := range l.via {
		if v == via {
			return true
		}
	}
	return false
}

// recAsker records the mark on every Ask. It wraps a real fake asker.
type recAsker struct {
	callLog
	inner components.PrefixAsker
}

func (r *recAsker) Ask(ctx context.Context, session, ask string) (string, components.PrefixUsage, error) {
	r.note(ctx, "Ask")
	return r.inner.Ask(ctx, session, ask)
}

// recCoveredAsker adds the AskCovered branch (cache_aware_summarizer.go, extract_sweep.go).
type recCoveredAsker struct{ recAsker }

func (r *recCoveredAsker) AskCovered(ctx context.Context, session string, _ int, _, ask string) (string, components.PrefixUsage, error) {
	r.note(ctx, "AskCovered")
	return r.inner.Ask(ctx, session, ask)
}

// recReadAsker adds the AskRead branch (extract_sweep.go).
type recReadAsker struct{ recCoveredAsker }

func (r *recReadAsker) AskRead(ctx context.Context, session string, _ int, _, ask string) (string, components.PrefixUsage, string, error) {
	r.note(ctx, "AskRead")
	reply, u, err := r.inner.Ask(ctx, session, ask)
	return reply, u, "", err
}

// ---- asker level ----

func sweepPingMarks(t *testing.T, session string, asker components.PrefixAsker) {
	t.Helper()
	e := shippedSweep(t, "")
	key, _ := registered(t, e, session, asker, newMemStore(), deepCandidates(1))
	dispatch, _, reason, ok := SweepPingSubstitute(key)
	if !ok {
		t.Fatalf("no question offered (reason %q)", reason)
	}
	dispatch(time.Second, SweepPingWait{})
}

// The sweep's question at a ping is booked by the keeper: marked, in every asker branch.
func TestSweepQuestionAtAPingIsBilledElsewhere(t *testing.T) {
	plain := &recAsker{inner: pingAsker()}
	read := &recReadAsker{recCoveredAsker{recAsker{inner: pingAsker()}}}
	for name, c := range map[string]struct {
		asker components.PrefixAsker
		log   *callLog
		via   string
	}{
		"Ask":     {plain, &plain.callLog, "Ask"},
		"AskRead": {read, &read.callLog, "AskRead"},
	} {
		t.Run(name, func(t *testing.T) {
			sweepPingMarks(t, "billed-ping-"+name, c.asker)
			c.log.check(t, name, true)
			if !c.log.usedBranch(c.via) {
				t.Fatalf("the %s branch was not used", c.via)
			}
		})
	}
}

// The warm question has no ping row: the meter is its only record, so it is NOT marked.
func TestWarmQuestionIsNotBilledElsewhere(t *testing.T) {
	asker := &recAsker{inner: pingAsker()}
	r := newWarmRig(t, "billed-warm", warmCfg, payingTail(), 1.0)
	r.askerAny = asker
	for i := 0; i < 3; i++ {
		r.request(nil)
	}
	r.forward()
	asker.check(t, "warm question", false)
}

const substituteCfg = "keep_last_turns: 2\nmin_tokens: 10\nresummarize_tokens: 6000\n" +
	"instruction_role: auto\n" +
	"trigger:\n  min_messages: 4\n  min_request_tokens: 10\n  min_request_frac: 0\n  cache_state: pre_expiry\n"

func summarySubstituteMarks(t *testing.T, session string, asker components.PrefixAsker) {
	t.Helper()
	s := newCacheAware(t, substituteCfg)
	ctx := caCtxNoModel(session, asker)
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
		t.Fatalf("the substitute did not commit: %q", res.Reason)
	}
}

// The keeper's summary substitute is booked on the ping row: marked, in the Ask and AskCovered branches.
func TestSummarySubstituteIsBilledElsewhere(t *testing.T) {
	plain := &recAsker{inner: &fakePrefixAsker{out: "<summary>ok</summary>"}}
	covered := &recCoveredAsker{recAsker{inner: &fakePrefixAsker{out: "<summary>ok</summary>"}}}
	for name, c := range map[string]struct {
		asker components.PrefixAsker
		log   *callLog
	}{"Ask": {plain, &plain.callLog}, "AskCovered": {covered, &covered.callLog}} {
		t.Run(name, func(t *testing.T) {
			summarySubstituteMarks(t, "billed-summary-ka-"+name, c.asker)
			c.log.check(t, name, true)
			if !c.log.usedBranch(name) {
				t.Fatalf("the %s branch was not used", name)
			}
		})
	}
}

func turnSummaryMarks(t *testing.T, session string, asker components.PrefixAsker) {
	t.Helper()
	s := newCacheAware(t, caBaseCfg+"instruction_role: user\n")
	ctx := caCtxNoModel(session, asker)
	req := &bschemas.BifrostChatRequest{Input: append([]bschemas.ChatMessage(nil), caFixture()...)}
	var rep components.Report
	if _, err := s.Offload(req, &rep, ctx); err != nil {
		t.Fatal(err)
	}
	ResolveDeferredCacheAwareSummary(ctx.Session, ctx.Thread)
	if !WaitForSummaryForTest(ctx.Session, 5*time.Second) {
		t.Fatalf("no summary was commissioned (gates: %v)", rep.Gates)
	}
}

// The summary a turn commissions is carried by no ping row: NOT marked.
func TestTurnTriggeredSummaryIsNotBilledElsewhere(t *testing.T) {
	asker := &recAsker{inner: &fakePrefixAsker{out: "<summary>ok</summary>"}}
	turnSummaryMarks(t, "billed-summary-turn", asker)
	asker.check(t, "turn-triggered summary", false)
}

// ---- Dispatcher level ----

// recDispatcher is the host's dispatcher: it records the mark on the ctx Do receives, for every call.
type recDispatcher struct {
	callLog
	status int
	body   []byte
}

func (d *recDispatcher) Do(ctx context.Context, _ dispatch.Request) (dispatch.Response, error) {
	d.note(ctx, "Do")
	return dispatch.Response{Status: d.status, Body: d.body}, nil
}
func (d *recDispatcher) Release(dispatch.Ref) {}
func (d *recDispatcher) Price(context.Context, string, string, int64) (dispatch.Price, bool) {
	return dispatch.Price{}, false
}

// doAsker answers through the real cheapmodel.Anthropic, as the proxy's prefix asker does.
type doAsker struct {
	cli  cheapmodel.Anthropic
	body []byte
}

func (a doAsker) Ask(ctx context.Context, _, ask string) (string, components.PrefixUsage, error) {
	reply, u, err := a.cli.CompletePrefixed(ctx, a.body, ask)
	return reply, components.PrefixUsage(u), err
}

const doSummaryReply = `{"content":[{"type":"text","text":"<summary>ok</summary>"}],"usage":{"input_tokens":10,"output_tokens":5}}`

func newDoRig(status int, body string) (*recDispatcher, doAsker) {
	d := &recDispatcher{status: status, body: []byte(body)}
	return d, doAsker{cli: cheapmodel.Anthropic{D: d, Ref: "billed", Model: "claude-haiku-5-5"},
		body: []byte(`{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"hello"}]}`)}
}

// ⭐ AT Dispatcher.Do, the ctx a metered host reads. Marked: the sweep question at a ping and the
// summary substitute. Unmarked: the warm question and the turn-triggered summary. A 500 answer is enough
// for the sweep: the question is sent either way.
func TestTheMarkReachesDispatcherDo(t *testing.T) {
	// A real cheapmodel client adds to the process totals that the extract economics tests read.
	t.Cleanup(cheapmodel.SnapshotUsageForTest())
	t.Run("sweep question at a ping", func(t *testing.T) {
		d, asker := newDoRig(500, `{"error":"x"}`)
		sweepPingMarks(t, "billed-do-ping", asker)
		d.check(t, "sweep question at a ping", true)
	})
	t.Run("summary substitute", func(t *testing.T) {
		d, asker := newDoRig(200, doSummaryReply)
		summarySubstituteMarks(t, "billed-do-ka", asker)
		d.check(t, "summary substitute", true)
	})
	t.Run("warm question", func(t *testing.T) {
		d, asker := newDoRig(500, `{"error":"x"}`)
		r := newWarmRig(t, "billed-do-warm", warmCfg, payingTail(), 1.0)
		r.askerAny = asker
		for i := 0; i < 3; i++ {
			r.request(nil)
		}
		r.forward()
		d.check(t, "warm question", false)
	})
	t.Run("turn-triggered summary", func(t *testing.T) {
		d, asker := newDoRig(200, doSummaryReply)
		turnSummaryMarks(t, "billed-do-turn", asker)
		d.check(t, "turn-triggered summary", false)
	})
}
