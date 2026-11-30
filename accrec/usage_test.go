package accrec

import (
	"testing"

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
