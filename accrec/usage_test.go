package accrec

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/components"
)

// Usage.Accountant is the one conversion to the library's type; ReportUsage reads a keeper report.
func TestUsageAccountantMapsEveryField(t *testing.T) {
	got := Usage{FreshInput: 1, CacheRead: 2, CacheWrite: 3, CacheWrite1h: 4}.Accountant()
	if want := (accountant.Usage{Input: 1, CacheRead: 2, CacheWrite: 3, CacheWrite1h: 4}); got != want {
		t.Fatalf("Accountant() = %+v, want %+v", got, want)
	}
	r := components.KeepAliveReport{FreshInput: 5, CacheRead: 6, CacheWrite: 7, CacheWrite1h: 8}
	if got, want := ReportUsage(r).Accountant(), (accountant.Usage{Input: 5, CacheRead: 6, CacheWrite: 7, CacheWrite1h: 8}); got != want {
		t.Fatalf("ReportUsage = %+v, want %+v", got, want)
	}
	if p := PingFromReport(r); p.Usage.Usage != ReportUsage(r).Accountant() {
		t.Fatalf("PingFromReport usage = %+v", p.Usage.Usage)
	}
	if o := PingObservation(r, accountant.Result{}); o.Usage != ReportUsage(r).Accountant() {
		t.Fatalf("PingObservation usage = %+v", o.Usage)
	}
}

// PingFromReportAs with r.Route and r.Thread must equal PingFromReport (it is a thin wrapper), and with a
// different host/thread -- as Cortex supplies, from its own pipeline context rather than the report -- only
// Host and ThreadID change; everything else about the ping stays the same (accountant#85).
func TestPingFromReportAsMatchesPingFromReportAndTakesItsOwnHostAndThread(t *testing.T) {
	r := components.KeepAliveReport{Session: "s", Model: "m", Route: "proxy-host", Thread: "proxy-thread",
		CacheRead: 48_000, CacheWrite: 700, CacheWrite1h: 200, FreshInput: 3, Output: 1,
		Status: 200, DurationMs: 2000, Window: time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)}
	if got, want := PingFromReportAs(r, r.Route, r.Thread), PingFromReport(r); got != want {
		t.Fatalf("PingFromReportAs(r, r.Route, r.Thread) = %+v, want PingFromReport(r) = %+v", got, want)
	}
	as := PingFromReportAs(r, "cortex-host", "cortex-thread")
	if as.Host != "cortex-host" || as.ThreadID != "cortex-thread" {
		t.Fatalf("PingFromReportAs host/thread = %q/%q, want the given cortex-host/cortex-thread", as.Host, as.ThreadID)
	}
	as.Host, as.ThreadID = r.Route, r.Thread
	if want := PingFromReport(r); as != want {
		t.Fatalf("PingFromReportAs with r's own host/thread swapped back in = %+v, want %+v (same ping otherwise)", as, want)
	}
}

// #1561: a sweep question that was the 1-hour ping books its ping part as a 1-hour ping (TTL from OneHour),
// with the question's own usage, and one that went out at 5 minutes leaves the TTL unknown.
func TestPingFromReportOfAOneHourSweepQuestionIsAOneHourPing(t *testing.T) {
	r := components.KeepAliveReport{Session: "s", Model: "m", CacheRead: 49700, CacheWrite: 30, CacheWrite1h: 30,
		FreshInput: 600, Output: 300, SweepAnswerUSD: 0.01, OneHour: true}
	p := PingFromReport(r)
	if p.TTL != OneHourTTL {
		t.Errorf("TTL = %v, want the 1-hour lifetime", p.TTL)
	}
	if p.Usage.Usage != ReportUsage(r).Accountant() || p.Usage.Output != 300 {
		t.Errorf("usage = %+v", p.Usage)
	}
	r.OneHour = false
	if PingFromReport(r).TTL != 0 {
		t.Error("a 5-minute question carried a TTL")
	}
}
