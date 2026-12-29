package accrec

import (
	"reflect"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
)

func splitReport() components.KeepAliveReport {
	return components.KeepAliveReport{Session: "s", Model: "m", Route: "h", Status: 200,
		TS: time.Now().UnixMilli(), Window: time.Now().Add(-4 * time.Minute)}
}

// sum is the ping's usage plus the sweep's, by tier.
func sum(p accountant.Ping, s *accountant.Operation) (u accountant.Usage, out int) {
	u, out = p.Usage.Usage, p.Usage.Output
	if s != nil {
		u.Input += s.Call.Usage.Input
		u.CacheRead += s.Call.Usage.CacheRead
		u.CacheWrite += s.Call.Usage.CacheWrite
		u.CacheWrite1h += s.Call.Usage.CacheWrite1h
		out += s.Call.Usage.Output
	}
	return u, out
}

// #1566: a 5-minute question splits into the keeper's read and the sweep's own bill.
func TestKeepAliveEntriesSplitsAFiveMinuteQuestion(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.CacheWrite, r.FreshInput, r.Output = 50000, 40, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, CacheWrite: 40, Output: 300}
	p, s := KeepAliveEntries(r)
	if s == nil || s.Kind != accountant.KindSpend || s.Operator != accwire.Operator("extract_llm_sweep") || s.ChangeID != "" {
		t.Fatalf("sweep op %+v", s)
	}
	if want := (accountant.CallUsage{Usage: accountant.Usage{CacheRead: 50000}}); p.Usage != want {
		t.Errorf("ping usage %+v, want only the read", p.Usage)
	}
	if want := (accountant.CallUsage{Usage: accountant.Usage{Input: 600, CacheWrite: 40}, Output: 300}); s.Call.Usage != want {
		t.Errorf("sweep usage %+v", s.Call.Usage)
	}
	if u, out := sum(p, s); u != ReportUsage(r).Accountant() || out != 300 {
		t.Errorf("parts add up to %+v out %d, not the call", u, out)
	}
}

// #1565 shape: the 1-hour question keeps the prefix read and the 1-hour write with the keeper.
func TestKeepAliveEntriesSplitsAOneHourQuestion(t *testing.T) {
	r := splitReport()
	r.OneHour = true
	r.CacheRead, r.CacheWrite, r.CacheWrite1h, r.FreshInput, r.Output = 90000, 30, 30, 600, 300
	r.SweepAnswerUSD = 0.02
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, CacheRead: 40000, Output: 300} // a second batch read
	p, s := KeepAliveEntries(r)
	if want := (accountant.CallUsage{Usage: accountant.Usage{CacheRead: 50000, CacheWrite: 30, CacheWrite1h: 30}}); p.Usage != want {
		t.Errorf("ping usage %+v", p.Usage)
	}
	if p.TTL != OneHourTTL {
		t.Errorf("ping TTL %v, want 1 hour", p.TTL)
	}
	if u, out := sum(p, s); u != ReportUsage(r).Accountant() || out != 300 {
		t.Errorf("parts add up to %+v out %d", u, out)
	}
}

// No question: the ping is the whole call, as PingFromReport gives it, and there is no sweep entry.
func TestKeepAliveEntriesWithoutAQuestionIsThePlainPing(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.Output = 5000, 1
	p, s := KeepAliveEntries(r)
	if s != nil || p != PingFromReport(r) {
		t.Fatalf("ping %+v sweep %+v", p, s)
	}
	// A cost with no token parts cannot be split: the whole call stays the ping.
	r.SweepAnswerUSD = 0.01
	if p, s = KeepAliveEntries(r); s != nil || p != PingFromReport(r) {
		t.Fatalf("no token parts: ping %+v sweep %+v", p, s)
	}
	// Token parts larger than the call are refused the same way.
	r.SweepAnswer = components.SweepAnswerTokens{Output: 2}
	if _, s = KeepAliveEntries(r); s != nil {
		t.Fatal("answer larger than the call was split")
	}
}

// The library prices both entries of a split question: one spend on the keeper, one on the sweep.
func TestPingSavingsBooksTheSweepEntryBesideThePing(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.FreshInput, r.Output = 50000, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}
	res, ok := PingSavings(r, nil, PingCalls{})
	if !ok || len(res.Ops) != 2 {
		t.Fatalf("ok=%v ops=%d", ok, len(res.Ops))
	}
	if res.Ops[0].Operator != accwire.OpKeeper || res.Ops[1].Operator != accwire.Operator("extract_llm_sweep") {
		t.Errorf("operators %q, %q", res.Ops[0].Operator, res.Ops[1].Operator)
	}
	if res.Ops[1].Call == nil || res.Ops[1].Call.Usage.Output != 300 || res.Ops[0].Call.Usage.Output != 0 {
		t.Errorf("calls %+v / %+v", res.Ops[0].Call, res.Ops[1].Call)
	}
}

// A write-only answer (the entry was gone, the question rewrote it) leaves the keeper's part empty only when the
// sweep is given the whole call. That is refused: one ping, the whole call, no sweep entry (an empty keeper spend
// is unpriced in the library).
func TestKeepAliveEntriesRefusesAnEmptyPingPart(t *testing.T) {
	r := splitReport()
	r.CacheWrite, r.FreshInput, r.Output = 50000, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, CacheWrite: 50000, Output: 300}
	p, s := KeepAliveEntries(r)
	if s != nil || p != PingFromReport(r) {
		t.Fatalf("ping %+v sweep %+v", p, s)
	}
	// The keeper's own rule keeps the renewing write with the ping: two entries, both with usage.
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}
	p, s = KeepAliveEntries(r)
	if s == nil || p.Usage.CacheWrite != 50000 {
		t.Fatalf("ping %+v sweep %+v", p, s)
	}
}

// The facts stored for the next request describe the whole call, whatever the ledger split.
func TestPingSavingsFactsDescribeTheWholeCall(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.CacheWrite, r.FreshInput, r.Output = 100, 50000, 600, 300
	plain := record.NewPingStore()
	if _, ok := PingSavings(r, plain, PingCalls{}); !ok {
		t.Fatal("plain ping not converted")
	}
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300, CacheWrite: 49000}
	split := record.NewPingStore()
	res, ok := PingSavings(r, split, PingCalls{})
	if !ok || len(res.Ops) != 2 {
		t.Fatalf("ok %v ops %d", ok, len(res.Ops))
	}
	a, _ := plain.Take(record.PingKey("s", ThreadID("")))
	b, _ := split.Take(record.PingKey("s", ThreadID("")))
	if a.PingUsage.CacheWrite != 50000 || a != b {
		t.Errorf("facts differ: plain %+v split %+v", a, b)
	}
}

func TestSweepOperatorIsTheBookedOperator(t *testing.T) {
	if SweepOperator != accwire.Operator("extract_llm_sweep") {
		t.Fatal(SweepOperator)
	}
}

// With the same host and thread as the report, KeepAliveEntriesAs gives the same entries as KeepAliveEntries
// (#1844): KeepAliveEntries is a thin wrapper, with no change in proxy behavior.
func TestKeepAliveEntriesAsMatchesKeepAliveEntriesWhenIdentityIsTheReports(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.FreshInput, r.Output = 50000, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}

	wantPing, wantSweep := KeepAliveEntries(r)
	gotPing, gotSweep := KeepAliveEntriesAs(r, r.Route, r.Thread)
	if gotPing != wantPing {
		t.Errorf("ping %+v, want %+v", gotPing, wantPing)
	}
	if (gotSweep == nil) != (wantSweep == nil) || (gotSweep != nil && !reflect.DeepEqual(*gotSweep, *wantSweep)) {
		t.Errorf("sweep %+v, want %+v", gotSweep, wantSweep)
	}
}

// A host with its own host and thread identity -- Cortex, whose upstream host and accountant thread come from its
// own pipeline context, not from the keeper's report (accountant#85, context-guru#1844) -- sees that identity on
// both the ping and the sweep's ModelCall.Host.
func TestKeepAliveEntriesAsCarriesItsOwnHostAndThread(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.FreshInput, r.Output = 50000, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}

	const ownHost, ownThread = "cortex-upstream", "cortex-thread-1"
	p, s := KeepAliveEntriesAs(r, ownHost, ownThread)
	if p.Host != ownHost || p.ThreadID != ownThread {
		t.Errorf("ping host/thread %q/%q, want %q/%q", p.Host, p.ThreadID, ownHost, ownThread)
	}
	if s == nil || s.Call.Host != ownHost {
		t.Fatalf("sweep %+v, want Call.Host %q", s, ownHost)
	}
	// r.Route and r.Thread, the report's own identity, must not leak in.
	if p.Host == r.Route || s.Call.Host == r.Route || p.ThreadID == r.Thread {
		t.Error("ping or sweep carries the report's own host or thread, not the given one")
	}
}

// The fallback cases (no answer, answer equals the whole call, answer larger than the call in any tier) return the
// whole-call ping with the given host and thread, and no sweep, exactly as PingFromReportAs would.
func TestKeepAliveEntriesAsFallsBackToTheWholeCallPing(t *testing.T) {
	const ownHost, ownThread = "cortex-upstream", "cortex-thread-1"
	r := splitReport()
	r.CacheRead, r.Output = 5000, 1

	// No answer at all.
	p, s := KeepAliveEntriesAs(r, ownHost, ownThread)
	if s != nil || p != PingFromReportAs(r, ownHost, ownThread) {
		t.Fatalf("no answer: ping %+v sweep %+v", p, s)
	}

	// Answer equals the whole call.
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{CacheRead: 5000, Output: 1}
	if p, s = KeepAliveEntriesAs(r, ownHost, ownThread); s != nil || p != PingFromReportAs(r, ownHost, ownThread) {
		t.Fatalf("answer equals call: ping %+v sweep %+v", p, s)
	}

	// Answer larger than the call, in one tier (Output).
	r.SweepAnswer = components.SweepAnswerTokens{Output: 2}
	if p, s = KeepAliveEntriesAs(r, ownHost, ownThread); s != nil || p != PingFromReportAs(r, ownHost, ownThread) {
		t.Fatalf("answer larger than call: ping %+v sweep %+v", p, s)
	}
}

// Whatever host and thread identity is given, the ping's usage and the sweep's usage add up to the call, tier by
// tier -- the split changes WHO the tokens are booked on, never HOW MANY there are.
func TestKeepAliveEntriesAsPartsAddUpToTheCall(t *testing.T) {
	r := splitReport()
	r.OneHour = true
	r.CacheRead, r.CacheWrite, r.CacheWrite1h, r.FreshInput, r.Output = 90000, 30, 30, 600, 300
	r.SweepAnswerUSD = 0.02
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, CacheRead: 40000, Output: 300}

	p, s := KeepAliveEntriesAs(r, "cortex-upstream", "cortex-thread-1")
	if u, out := sum(p, s); u != ReportUsage(r).Accountant() || out != 300 {
		t.Errorf("parts add up to %+v out %d, not the call", u, out)
	}
}

// Option A (#1844, #2618): the accountant.ping event keeps the WHOLE call even for a sweep_question report, while
// PingSavings books the split into the keeper's ping and the sweep's own spend. BuildPing and the event path do
// not change.
func TestBuildPingKeepsTheWholeCallWhilePingSavingsBooksTheSplit(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.FreshInput, r.Output = 50000, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}

	event := BuildPing(r)
	if want := ReportUsage(r).Accountant(); event.Ping.Usage.Usage != want || event.Ping.Usage.Output != int(r.Output) {
		t.Errorf("BuildPing usage %+v, want the whole call %+v / output %d", event.Ping.Usage, want, r.Output)
	}

	res, ok := PingSavings(r, nil, PingCalls{})
	if !ok || len(res.Ops) != 2 {
		t.Fatalf("PingSavings ok=%v ops=%d, want the split", ok, len(res.Ops))
	}
}
