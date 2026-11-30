package accrec

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant"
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
