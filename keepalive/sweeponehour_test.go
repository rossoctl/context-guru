package keepalive

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/store"
)

// #1561: on a 1-hour-on-wait wait, the sweep question is the 1-hour ping.

// oneHourAsker is a host PrefixAsker for the sweep. It reads the 1-hour request the way a host does
// (components.OneHourRequested, NoteOneHour). honor false is a host that does not relabel. usage gives the
// billed usage of each call (call 1, call 2, ...).
type oneHourAsker struct {
	sweepAsker
	honor     bool
	asked     atomic.Int64 // calls that asked for 1-hour markers
	usageOfNo func(n int) components.PrefixUsage
	during    func() // runs inside the call: a slow question
}

func (a *oneHourAsker) Ask(ctx context.Context, session, ask string) (string, components.PrefixUsage, error) {
	if components.OneHourRequested(ctx) {
		a.asked.Add(1)
		components.NoteOneHour(ctx, a.honor)
	}
	if a.during != nil {
		a.during()
	}
	reply, u, err := a.sweepAsker.Ask(ctx, session, ask)
	if a.usageOfNo != nil {
		got := a.usageOfNo(int(a.sweepAsker.calls.Load()))
		got.Fresh, got.Output = u.Fresh, u.Output
		u = got
	}
	return reply, u, err
}

func freeQuestion(int) components.PrefixUsage {
	return components.PrefixUsage{CacheRead: 49700, CacheWrite: 30, CacheWrite1h: 30}
}

// oneHourSweep records a long person wait on body and registers the sweep for it.
func oneHourSweep(t *testing.T, k *Keeper, sink *reportSink, asker components.PrefixAsker, body string, n int, start time.Time) time.Time {
	t.Helper()
	st := store.NewMemory(store.Options{MaxEntries: 400})
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(n))
	for _, d := range []time.Duration{-time.Second, 0} {
		stop, names := "tool_use", []string{"Bash"}
		if d == 0 {
			stop, names = "end_turn", nil
		}
		k.Record(Record{Key: sess1, StartedAt: start.Add(d), Body: []byte(body), Provider: bschemas.Anthropic,
			Route: "/v1/messages", Status: http.StatusOK, UsageOK: true, Policy: onWaitPolicy(), ToolUseNames: names,
			Usage: Usage{CacheRead: 48576, CacheWrite: 1200, StopReason: stop}, Header: kaHeader(), Emitter: sink,
			Hold: fakeOf(k).hold(sess1), Store: storeOf(k)})
	}
	return start
}

func newOneHourSweepKeeper(t *testing.T) (*Keeper, *fakeDispatcher, *reportSink, time.Time) {
	t.Helper()
	k, fd, clock := testKeeper(t)
	fd.setResp(func(DispatchRequest) (Usage, int, error) {
		return Usage{CacheRead: 49000, CacheWrite: 100, Output: 1}, http.StatusOK, nil
	})
	return k, fd, &reportSink{}, clock.now()
}

// The question goes as ONE call, relabelled; no 1-hour ping follows; the wait ends with a 1-hour entry.
func TestSweepQuestionIsTheOneHourPing(t *testing.T) {
	k, fd, sink, t0 := newOneHourSweepKeeper(t)
	proveRoute(k)
	asker := &oneHourAsker{honor: true, usageOfNo: freeQuestion}
	start := oneHourSweep(t, k, sink, asker, kaToolBody, 3, t0)
	if n := k.Sweep(start.Add(240 * time.Second)); n != 1 {
		t.Fatalf("no call at the usual time (%d)", n)
	}
	waitSweepOutcome(t, k, fd)
	if asker.calls.Load() != 1 || asker.asked.Load() != 1 {
		t.Fatalf("question calls %d, with 1-hour markers %d, want 1 and 1", asker.calls.Load(), asker.asked.Load())
	}
	if fd.n() != 0 {
		t.Errorf("%d ordinary pings: the question is the 1-hour ping", fd.n())
	}
	if k.sweepSubstituted.Load() != 1 || k.sweepOneHour.Load() != 1 || k.pings.Load() != 1 {
		t.Errorf("substituted %d, one-hour %d, pings %d, want 1, 1, 1",
			k.sweepSubstituted.Load(), k.sweepOneHour.Load(), k.pings.Load())
	}
	if s := k.Stats(); s.SweepOneHour != 1 {
		t.Errorf("stats SweepOneHour = %d, want 1", s.SweepOneHour)
	}
	reps := sink.all()
	if len(reps) != 1 || !reps[0].OneHour || reps[0].CacheRead != 49700 {
		t.Fatalf("the report must say 1-hour and carry the question's usage: %+v", reps)
	}
	if e, ok := k.Entry(sess1); !ok || !e.TTL1h {
		t.Errorf("the wait did not end with a 1-hour entry: %+v %v", e, ok)
	}
	k.mu.Lock()
	e := k.live[sess1.id()]
	flag, maxPings := e != nil && e.oneHourSubstituted, 0
	if e != nil {
		maxPings = e.pol.MaxPings
	}
	k.mu.Unlock()
	if flag || maxPings != 1 {
		t.Errorf("the 1-hour state moved: oneHourSubstituted %v, MaxPings %d, want false and 1", flag, maxPings)
	}
	for _, at := range []time.Duration{480, 600, 3540, 3600} {
		if n := k.Sweep(start.Add(at * time.Second)); n != 0 {
			t.Fatalf("a second call went at %ds (%d)", at, n)
		}
	}
}

// With nothing to ask the plain 1-hour ping goes, as before.
func TestNoQuestionLeavesThePlainOneHourPing(t *testing.T) {
	k, fd, sink, t0 := newOneHourSweepKeeper(t)
	proveRoute(k)
	start := t0
	for _, d := range []time.Duration{-time.Second, 0} {
		stop, names := "tool_use", []string{"Bash"}
		if d == 0 {
			stop, names = "end_turn", nil
		}
		k.Record(Record{Key: sess1, StartedAt: start.Add(d), Body: []byte(kaToolBody), Provider: bschemas.Anthropic,
			Route: "/v1/messages", Status: http.StatusOK, UsageOK: true, Policy: onWaitPolicy(), ToolUseNames: names,
			Usage: Usage{CacheRead: 48576, CacheWrite: 1200, StopReason: stop}, Header: kaHeader(), Emitter: sink,
			Hold: fd.hold(sess1)})
	}
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	if fd.n() != 1 || !apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) {
		t.Fatalf("the plain 1-hour ping did not go (%d sent)", fd.n())
	}
	if n := k.Sweep(start.Add(480 * time.Second)); n != 0 {
		t.Errorf("a second ping followed (%d)", n)
	}
}

// A question the cost cap refuses leaves the plain 1-hour ping, and the question is not asked at 5 minutes.
func TestOverBudgetQuestionLeavesThePlainOneHourPing(t *testing.T) {
	k, fd, sink, t0 := newOneHourSweepKeeper(t)
	fd.setPrices(proxyPricer{fixedPrice{modelinfo.Price{CacheRead: 3.8e-7, Output: 19e-6}}})
	proveRoute(k)
	asker := &oneHourAsker{honor: true, usageOfNo: freeQuestion}
	pol := onWaitPolicy()
	pol.MaxUSDPerPing = 0.05 // the ping reads about $0.019; the question adds a $0.076 answer
	st := store.NewMemory(store.Options{MaxEntries: 400})
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))
	start := t0
	for _, d := range []time.Duration{-time.Second, 0} {
		stop, names := "tool_use", []string{"Bash"}
		if d == 0 {
			stop, names = "end_turn", nil
		}
		k.Record(Record{Key: sess1, StartedAt: start.Add(d), Body: []byte(kaToolBody), Provider: bschemas.Anthropic,
			Route: "/v1/messages", Status: http.StatusOK, UsageOK: true, Policy: pol, ToolUseNames: names,
			Usage: Usage{CacheRead: 48576, CacheWrite: 1200, StopReason: stop}, Header: kaHeader(), Emitter: sink,
			Hold: fd.hold(sess1)})
	}
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	if asker.calls.Load() != 0 || k.sweepOverBudget.Load() != 1 {
		t.Errorf("asks %d, over-budget %d, want 0 and 1", asker.calls.Load(), k.sweepOverBudget.Load())
	}
	if fd.n() != 1 || !apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) {
		t.Fatalf("the plain 1-hour ping did not go (%d sent)", fd.n())
	}
}

// The cost cap prices a 1-hour question as it prices a 5-minute one: the relabel changes the tier of a few
// bridge tokens only, so the projection (the prefix read plus the answer) is the same. Several batches are
// priced as several reads.
func TestOneHourQuestionCostIsTheReadPlusTheAnswer(t *testing.T) {
	k, fd, _, _ := newOneHourSweepKeeper(t)
	fd.setPrices(proxyPricer{fixedPrice{modelinfo.Price{Input: 3e-6, CacheRead: 3e-7, CacheWrite: 3.75e-6, Output: 15e-6}}})
	one := k.projectedSweepBatchesUSD("claude-sonnet-5", "", 50000, 1)
	want := 50000*3e-7 + float64(sweepOutputBudgetGuess)*15e-6
	if d := one - want; d > 1e-12 || d < -1e-12 {
		t.Errorf("one question projected at %.6f, want read + answer = %.6f", one, want)
	}
	if got := k.projectedSweepBatchesUSD("claude-sonnet-5", "", 50000, 3); got < 2.99*one || got > 3.01*one {
		t.Errorf("3 questions projected at %.6f, want 3 x %.6f", got, one)
	}
}

// A text turn gets no question: a request that appends one does not renew an entry that ends at a text turn,
// so the plain 1-hour ping (the exact request) goes, as before.
func TestTextTurnWaitKeepsThePlainOneHourPing(t *testing.T) {
	k, fd, sink, t0 := newOneHourSweepKeeper(t)
	proveRoute(k)
	asker := &oneHourAsker{honor: true, usageOfNo: freeQuestion}
	start := oneHourSweep(t, k, sink, asker, kaBody, 3, t0)
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	if asker.calls.Load() != 0 {
		t.Errorf("a question went after a text turn (%d)", asker.calls.Load())
	}
	if fd.n() != 1 || !apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) {
		t.Fatalf("the plain 1-hour ping did not go (%d sent)", fd.n())
	}
	for _, at := range []time.Duration{450, 470, 480, 3540} {
		k.Sweep(start.Add(at * time.Second))
	}
	if asker.calls.Load() != 0 || k.sweepExtraAsked.Load() != 0 {
		t.Errorf("a question went in the extra slot of a 1-hour wait (%d, %d)", asker.calls.Load(), k.sweepExtraAsked.Load())
	}
}

// A host that does not relabel: the question went out at 5 minutes. It is booked as a 5-minute call, and the
// 1-hour ping follows it, so the strategy is not shortened (the old shape).
func TestQuestionThatWasNotRelabelledIsFollowedByTheOneHourPing(t *testing.T) {
	k, fd, sink, t0 := newOneHourSweepKeeper(t)
	proveRoute(k)
	asker := &oneHourAsker{honor: false, usageOfNo: freeQuestion}
	start := oneHourSweep(t, k, sink, asker, kaToolBody, 3, t0)
	k.Sweep(start.Add(240 * time.Second))
	waitSweepOutcome(t, k, fd)
	if k.sweepSubstituted.Load() != 1 || k.sweepOneHour.Load() != 0 {
		t.Fatalf("substituted %d, one-hour %d, want 1 and 0", k.sweepSubstituted.Load(), k.sweepOneHour.Load())
	}
	if reps := sink.all(); len(reps) != 1 || reps[0].OneHour {
		t.Errorf("a 5-minute question was reported as 1-hour: %+v", reps)
	}
	if n := k.Sweep(start.Add(480 * time.Second)); n != 1 {
		t.Fatalf("the 1-hour ping did not follow (%d)", n)
	}
	waitPings(t, k, 2)
	if fd.n() != 1 || !apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) {
		t.Fatalf("the ping after the question is not a 1-hour ping (%d sent)", fd.n())
	}
	if asker.calls.Load() != 1 {
		t.Errorf("the question ran %d times, want 1", asker.calls.Load())
	}
}

// A question that fails sends the plain 1-hour ping, and the question does not run again at 5 minutes.
func TestFailedOneHourQuestionLeavesOneOneHourPing(t *testing.T) {
	k, fd, sink, t0 := newOneHourSweepKeeper(t)
	proveRoute(k)
	asker := &oneHourAsker{honor: true}
	asker.err = context.DeadlineExceeded
	start := oneHourSweep(t, k, sink, asker, kaToolBody, 3, t0)
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	if asker.calls.Load() != 1 {
		t.Errorf("the question ran %d times, want 1", asker.calls.Load())
	}
	if fd.n() != 1 || !apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) {
		t.Fatalf("the fallback is not the 1-hour ping (%d sent)", fd.n())
	}
	if n := k.Sweep(start.Add(480 * time.Second)); n != 0 {
		t.Errorf("a second ping followed a failed question (%d)", n)
	}
}

// On an unproven route the question is the probe: a free switch waits for the return, and the route is
// neither proven nor off.
func TestQuestionIsTheProbeOnAnUnprovenRoute(t *testing.T) {
	k, fd, sink, t0 := newOneHourSweepKeeper(t)
	asker := &oneHourAsker{honor: true, usageOfNo: freeQuestion}
	start := oneHourSweep(t, k, sink, asker, kaToolBody, 3, t0)
	k.Sweep(start.Add(240 * time.Second))
	waitSweepOutcome(t, k, fd)
	if k.sweepOneHour.Load() != 1 || fd.n() != 0 {
		t.Fatalf("one-hour %d, ordinary pings %d, want 1 and 0", k.sweepOneHour.Load(), fd.n())
	}
	st := routeState(k)
	if st.proven || st.off || st.costly || st.probeUntil.IsZero() {
		t.Errorf("the probe state is wrong after a free question: %+v", st)
	}
	k.mu.Lock()
	n := len(k.oneHourProbes)
	k.mu.Unlock()
	if n != 1 {
		t.Errorf("the thread's return is not waiting to judge the probe (%d)", n)
	}
	if e, ok := k.Entry(sess1); ok && e.TTL1h {
		t.Error("an unproven route's entry was believed to be 1-hour")
	}
}

// A costly switch is seen on a question too, also with several batches: the first batch rewrites the prefix and
// the next read it, so the total read is large and only the write shows the rewrite.
func TestCostlyQuestionTurnsTheRouteCostly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		n       int // candidates: 13 or more make two batches
		batches int64
	}{{"one batch", 3, 1}, {"two batches", 13, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			k, fd, sink, t0 := newOneHourSweepKeeper(t)
			asker := &oneHourAsker{honor: true, usageOfNo: func(n int) components.PrefixUsage {
				if n == 1 {
					return components.PrefixUsage{CacheRead: 100, CacheWrite: 49600, CacheWrite1h: 49600}
				}
				return components.PrefixUsage{CacheRead: 49700, CacheWrite: 30, CacheWrite1h: 30}
			}}
			start := oneHourSweep(t, k, sink, asker, kaToolBody, tc.n, t0)
			k.Sweep(start.Add(240 * time.Second))
			waitSweepOutcome(t, k, fd)
			if asker.calls.Load() != tc.batches {
				t.Fatalf("asked %d times, want %d", asker.calls.Load(), tc.batches)
			}
			if st := routeState(k); !st.costly {
				t.Errorf("a rewriting question did not mark the route costly: %+v", st)
			}
		})
	}
}

// A free switch of several batches is judged free (the reads add up to a multiple of the prefix).
func TestFreeQuestionOfSeveralBatchesIsFree(t *testing.T) {
	k, fd, sink, t0 := newOneHourSweepKeeper(t)
	proveRoute(k)
	asker := &oneHourAsker{honor: true, usageOfNo: freeQuestion}
	start := oneHourSweep(t, k, sink, asker, kaToolBody, 13, t0)
	k.Sweep(start.Add(240 * time.Second))
	waitSweepOutcome(t, k, fd)
	if asker.calls.Load() != 2 {
		t.Fatalf("asked %d times, want 2 batches", asker.calls.Load())
	}
	if st := routeState(k); st.off || st.costly || !st.proven {
		t.Errorf("a free question changed the route: %+v", st)
	}
	if e, ok := k.Entry(sess1); !ok || !e.TTL1h {
		t.Errorf("the entry is not marked 1-hour: %+v %v", e, ok)
	}
}

// A wait that may not probe, on an unproven route, is plain auto: the question goes with 5-minute markers in
// the ping's place, as before, and never asks for 1-hour markers.
func TestQuestionOnAWaitThatMayNotProbeIsNotRelabelled(t *testing.T) {
	k, fd, clock := waitKeeper(t, 1, 0) // a background task is open
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &oneHourAsker{honor: true, usageOfNo: freeQuestion}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))
	start := clock.now()
	for _, d := range []time.Duration{-time.Second, 0} {
		stop, names := "tool_use", []string{"Bash"}
		if d == 0 {
			stop, names = "end_turn", nil
		}
		k.Record(Record{Key: sess1, StartedAt: start.Add(d), Body: []byte(kaToolBody), Provider: bschemas.Anthropic,
			Route: "/v1/messages", Status: http.StatusOK, UsageOK: true, Policy: onWaitPolicy(), ToolUseNames: names,
			Usage: Usage{CacheRead: 48576, CacheWrite: 1200, StopReason: stop}, Header: kaHeader(), Hold: fd.hold(sess1)})
	}
	k.Sweep(start.Add(240 * time.Second))
	waitSweepOutcome(t, k, fd)
	if asker.asked.Load() != 0 {
		t.Errorf("a wait that may not probe asked for 1-hour markers (%d)", asker.asked.Load())
	}
	if st := routeState(k); st.proven || !st.probeUntil.IsZero() {
		t.Errorf("the route state changed: %+v", st)
	}
}

// A 5-minute wait (no 1-hour-on-wait) is unchanged: the question never asks for 1-hour markers.
func TestFiveMinuteWaitQuestionIsUnchanged(t *testing.T) {
	k, fd, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &oneHourAsker{honor: true, usageOfNo: freeQuestion}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))
	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitSweepOutcome(t, k, fd)
	if asker.calls.Load() != 1 || asker.asked.Load() != 0 || k.sweepOneHour.Load() != 0 || fd.n() != 0 {
		t.Errorf("calls %d, 1-hour asks %d, one-hour %d, pings %d, want 1, 0, 0, 0",
			asker.calls.Load(), asker.asked.Load(), k.sweepOneHour.Load(), fd.n())
	}
}

// The sweep's share of a 1-hour question is only what the plain 1-hour ping would not have paid: the keeper
// keeps ONE read of the prefix and the switch's write. SweepAnswerUSD + that ping cost = the call's cost (#1561).
func TestOneHourQuestionSplitsItsCostBetweenKeeperAndSweep(t *testing.T) {
	price := modelinfo.Price{Input: 3e-6, CacheRead: 3e-7, CacheWrite: 3.75e-6, Output: 15e-6}
	for _, n := range []int{3, 13} { // one batch, two batches
		k, fd, sink, t0 := newOneHourSweepKeeper(t)
		fd.setPrices(proxyPricer{fixedPrice{price}})
		proveRoute(k)
		asker := &oneHourAsker{honor: true, usageOfNo: freeQuestion}
		start := oneHourSweep(t, k, sink, asker, kaToolBody, n, t0)
		k.Sweep(start.Add(240 * time.Second))
		waitSweepOutcome(t, k, fd)
		reps := sink.all()
		if len(reps) != 1 || !reps[0].OneHour {
			t.Fatalf("n=%d: reports %+v", n, reps)
		}
		r := reps[0]
		k.mu.Lock()
		prefix := k.live[sess1.id()].prefix
		k.mu.Unlock()
		ping := billedUSD(Price(price), r.Model, int64(r.FreshInput+r.CacheRead+r.CacheWrite),
			Usage{CacheRead: min(r.CacheRead, prefix), CacheWrite: r.CacheWrite, CacheWrite1h: r.CacheWrite1h})
		if r.SweepAnswerUSD <= 0 {
			t.Fatalf("n=%d: no answer cost on the report", n)
		}
		if d := r.SweepAnswerUSD + ping - r.CostUSD; d > 1e-9 || d < -1e-9 {
			t.Errorf("n=%d: answer %.8f + ping %.8f != cost %.8f", n, r.SweepAnswerUSD, ping, r.CostUSD)
		}
		// The token parts add up to the call in every tier, and they price to the same dollars (#1566).
		a := r.SweepAnswer
		restTok := Usage{FreshInput: r.FreshInput - a.FreshInput, CacheRead: r.CacheRead - a.CacheRead,
			CacheWrite: r.CacheWrite - a.CacheWrite, CacheWrite1h: r.CacheWrite1h - a.CacheWrite1h, Output: r.Output - a.Output}
		if restTok.CacheRead != min(r.CacheRead, prefix) || restTok.CacheWrite != r.CacheWrite || a.CacheWrite != 0 || a.Output != r.Output {
			t.Errorf("n=%d: token split ping %+v answer %+v of read %d write %d prefix %d", n, restTok, a, r.CacheRead, r.CacheWrite, prefix)
		}
		prompt := int64(r.FreshInput + r.CacheRead + r.CacheWrite)
		ansUSD := billedUSD(Price(price), r.Model, prompt, Usage{FreshInput: a.FreshInput, CacheRead: a.CacheRead, Output: a.Output})
		if d := ansUSD - r.SweepAnswerUSD; d > 1e-9 || d < -1e-9 {
			t.Errorf("n=%d: answer tokens price to %.8f, report says %.8f", n, ansUSD, r.SweepAnswerUSD)
		}
		// The answer holds the output and the fresh input, and not the first read.
		floor := float64(r.Output)*price.Output + float64(r.FreshInput)*price.Input
		if r.SweepAnswerUSD < floor-1e-9 {
			t.Errorf("n=%d: answer %.8f is below its own output and input %.8f", n, r.SweepAnswerUSD, floor)
		}
		if n == 3 && r.SweepAnswerUSD > floor+1e-9 {
			t.Errorf("n=%d: one batch: the answer %.8f holds more than its output and input %.8f (the read is the keeper's)", n, r.SweepAnswerUSD, floor)
		}
	}
}

// A question that runs past Idle must not lose the 1-hour ping: the sweep must not retire the entry while it
// runs. If the host relabelled, the question was the 1-hour ping and nothing follows. If not, the 1-hour ping
// follows. The clock is fake: the question "runs" by moving it.
func TestSlowOneHourQuestionKeepsTheEntryForTheFollowUp(t *testing.T) {
	for _, honor := range []bool{true, false} {
		name := "host did not relabel"
		if honor {
			name = "host relabelled"
		}
		t.Run(name, func(t *testing.T) {
			k, fd, clock := testKeeper(t)
			fd.setResp(func(DispatchRequest) (Usage, int, error) {
				return Usage{CacheRead: 49000, CacheWrite: 100, Output: 1}, http.StatusOK, nil
			})
			proveRoute(k)
			t0 := clock.now()
			var retiredDuring bool
			var midCalls, midPings int
			asker := &oneHourAsker{honor: honor, usageOfNo: freeQuestion}
			asker.during = func() {
				// The question was dispatched at t0+240 s, so the retire line and the follow-up's due time are
				// t0+480 s. Cross it.
				clock.advance(500 * time.Second)
				midCalls = k.Sweep(clock.now())
				midPings = fd.n()
				k.mu.Lock()
				retiredDuring = k.live[sess1.id()] == nil
				k.mu.Unlock()
			}
			start := oneHourSweep(t, k, &reportSink{}, asker, kaToolBody, 3, t0)
			k.Sweep(start.Add(240 * time.Second))
			waitSweepOutcome(t, k, fd)
			if retiredDuring {
				t.Fatal("the entry was retired while the question ran")
			}
			if midCalls != 0 || midPings != 0 {
				t.Fatalf("a second call went while the question ran (%d dispatched, %d pings)", midCalls, midPings)
			}
			n := k.Sweep(clock.now())
			if honor {
				if n != 0 || fd.n() != 0 {
					t.Errorf("a ping followed a question that was the 1-hour ping (%d, %d)", n, fd.n())
				}
				// This check is skipped when the entry is already retired, as it is here. The give-back of the
				// count is covered by TestSweepQuestionIsTheOneHourPing.
				if e, ok := k.Entry(sess1); ok && e.Policy.MaxPings > 1 {
					t.Errorf("the count was not put back: %+v", e.Policy)
				}
				return
			}
			waitPings(t, k, 2)
			if fd.n() != 1 || !apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) {
				t.Fatalf("the 1-hour ping did not follow the 5-minute question (%d sent)", fd.n())
			}
		})
	}
}
