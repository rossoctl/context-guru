package accrec

import (
	"testing"

	"github.com/rossoctl/context-guru/components"
)

func TestBuildPingManual(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{
		Tenant: "acme", UserKey: "d:dev-1", ParentThread: "root-thread", Project: "proj-1",
		Session: "s1", Thread: "main", Model: "claude-3",
		CostUSD: 0.01, Currency: "USD", Status: 200, DurationMs: 120, TS: 1_000_000, Manual: true,
	})
	if p.Host.Fields.Kind != "manual" {
		t.Errorf("Kind = %q, want manual", p.Host.Fields.Kind)
	}
	if p.Host.Fields.Outcome != "sent" {
		t.Errorf("Outcome = %q, want sent", p.Host.Fields.Outcome)
	}
	if p.Host.Fields.Index != nil {
		t.Errorf("Index = %v, want nil (manual.go never sets Pings)", p.Host.Fields.Index)
	}
	if p.Host.Fields.Currency != "usd" {
		t.Errorf("Currency = %q, want usd", p.Host.Fields.Currency)
	}
	if p.Host.Identity.TenantHash != "acme" {
		t.Errorf("TenantHash = %q, want acme (raw; the events module hashes it)", p.Host.Identity.TenantHash)
	}
	// context-guru#1908: the ping's identity carries the entry's raw user key too, from the same
	// request that established the entry (kaEntry.userKey).
	if p.Host.Identity.UserHash != "d:dev-1" {
		t.Errorf("UserHash = %q, want d:dev-1 (raw)", p.Host.Identity.UserHash)
	}
	// context-guru#1915: the ping's own thread.parent and project_hash carry the SAME raw values
	// the request that established the entry carried (kaEntry.parentThread, kaEntry.project).
	if p.ParentThreadID != "root-thread" {
		t.Errorf("ParentThreadID = %q, want root-thread (raw)", p.ParentThreadID)
	}
	if p.Host.Identity.ProjectHash != "proj-1" {
		t.Errorf("ProjectHash = %q, want proj-1 (raw)", p.Host.Identity.ProjectHash)
	}
}

// TestBuildPingNoParentOrProject pins the absent case: a ping whose report carries no parent
// thread or project sets neither field (context-guru#1915).
func TestBuildPingNoParentOrProject(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{
		Tenant: "acme", Session: "s1", Thread: "main", Model: "claude-3", Status: 200, TS: 1_000_000,
	})
	if p.ParentThreadID != "" {
		t.Errorf("ParentThreadID = %q, want \"\"", p.ParentThreadID)
	}
	if p.Host.Identity.ProjectHash != "" {
		t.Errorf("ProjectHash = %q, want \"\"", p.Host.Identity.ProjectHash)
	}
}

func TestBuildPingPlainSent(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{
		Pings: 2, Status: 200, DurationMs: 80,
	})
	if p.Host.Fields.Kind != "plain" {
		t.Errorf("Kind = %q, want plain", p.Host.Fields.Kind)
	}
	if p.Host.Fields.Outcome != "sent" {
		t.Errorf("Outcome = %q, want sent", p.Host.Fields.Outcome)
	}
	if p.Host.Fields.Index == nil || *p.Host.Fields.Index != 2 {
		t.Errorf("Index = %v, want 2", p.Host.Fields.Index)
	}
}

func TestBuildPingPlainFailedStatus(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{Pings: 1, Status: 500})
	if p.Host.Fields.Outcome != "failed" {
		t.Errorf("Outcome = %q, want failed (5xx)", p.Host.Fields.Outcome)
	}
}

func TestBuildPingTimedOut(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{Pings: 1, TimedOut: true})
	if p.Host.Fields.Outcome != "failed" {
		t.Errorf("Outcome = %q, want failed (timed out)", p.Host.Fields.Outcome)
	}
	if p.Host.Fields.Status != nil {
		t.Errorf("Status = %v, want nil (recordTimedOut never sets Status)", p.Host.Fields.Status)
	}
}

func TestBuildPingSweepQuestion(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{Pings: 1, Status: 200, SweepAnswerUSD: 0.002})
	if p.Host.Fields.Kind != "sweep_question" {
		t.Errorf("Kind = %q, want sweep_question", p.Host.Fields.Kind)
	}
}

func TestBuildPingSummarySubstitute(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{Pings: 1, Status: 200, SummarySubstitute: true})
	if p.Host.Fields.Kind != "summary" {
		t.Errorf("Kind = %q, want summary", p.Host.Fields.Kind)
	}
}

// TestBuildPingSummaryRefreshPaid and its two siblings pin accrec's own mapping of the keeper's
// refresh decision (keepalive/substitute.go's fireSummarySubstitute, #1910 follow-up) onto
// events.PingHostFields.SummaryRefresh, carried verbatim.
func TestBuildPingSummaryRefreshPaid(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{Pings: 1, Status: 200, SummarySubstitute: true, SummaryRefresh: "paid"})
	if p.Host.Fields.SummaryRefresh != "paid" {
		t.Errorf("SummaryRefresh = %q, want paid", p.Host.Fields.SummaryRefresh)
	}
}

func TestBuildPingSummaryRefreshNotWorthIt(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{Pings: 1, Status: 200, SummaryRefresh: "not_worth_it"})
	if p.Host.Fields.SummaryRefresh != "not_worth_it" {
		t.Errorf("SummaryRefresh = %q, want not_worth_it", p.Host.Fields.SummaryRefresh)
	}
	if p.Host.Fields.Kind != "plain" {
		t.Errorf("Kind = %q, want plain (a declined refresh is an ordinary ping)", p.Host.Fields.Kind)
	}
}

func TestBuildPingSummaryRefreshAbsentWhenNotARefreshDecision(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{Pings: 1, Status: 200})
	if p.Host.Fields.SummaryRefresh != "" {
		t.Errorf("SummaryRefresh = %q, want \"\" (this ping was never a refresh decision)", p.Host.Fields.SummaryRefresh)
	}
}

// TestBuildPingCallIDFromCommittedSubstitute pins that a committed cache_aware_summarizer
// substitute's call id (KeepAliveReport.CallID) lands on events.Ping.CallID, so the
// accountant.call event the converted ping becomes carries the same call.id a later rewrite's
// applied_call names (rossoctl/accountant#254, context-guru#1878).
func TestBuildPingCallIDFromCommittedSubstitute(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{
		Pings: 1, Status: 200, SummarySubstitute: true, CallID: "cg:applied:abc123",
	})
	if p.CallID != "cg:applied:abc123" {
		t.Errorf("CallID = %q, want cg:applied:abc123", p.CallID)
	}
}

// TestBuildPingPlainHasNoCallID pins that a plain keep-alive (no committed substitute) carries
// no call id: events.Ping.CallID stays "", so pingAsCall gives it no call.id (events.md §6.15).
func TestBuildPingPlainHasNoCallID(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{Pings: 1, Status: 200})
	if p.CallID != "" {
		t.Errorf("CallID = %q, want \"\" for a plain keep-alive", p.CallID)
	}
}

func TestBuildPingTTLFromOneHour(t *testing.T) {
	if got := BuildPing(components.KeepAliveReport{}).Ping.TTL; got != 0 {
		t.Errorf("TTL = %v, want 0 (not known) by default", got)
	}
	if got := BuildPing(components.KeepAliveReport{OneHour: true}).Ping.TTL; got.String() != "1h0m0s" {
		t.Errorf("TTL = %v, want 1h0m0s", got)
	}
}

func TestBuildPingCostAbsentWhenZero(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{CostUSD: 0})
	if p.Host.Fields.Cost != nil || p.Host.Fields.Currency != "" {
		t.Errorf("Cost = %v, Currency = %q, want both absent when CostUSD is 0 (unknown, not free)", p.Host.Fields.Cost, p.Host.Fields.Currency)
	}
}

// TestBuildPingCurrencyFollowsTheTablesOwnUnit is #1751's fix: a ping priced from a non-USD
// MODEL_PRICES table must not be mislabeled "usd", the same rule
// TestBuildCostFactsCurrencyFollowsTheTablesOwnUnit (eventcost_test.go) applies to
// accountant.request's cost.currency.
func TestBuildPingCurrencyFollowsTheTablesOwnUnit(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{CostUSD: 1.23, Currency: "EUR"})
	if p.Host.Fields.Currency != "other" {
		t.Errorf("Currency = %q, want \"other\" for a EUR-priced table, not a false \"usd\"", p.Host.Fields.Currency)
	}
}

// TestBuildPingErrorKind pins cg.ping.error_kind: PingFields sets it by the same rule
// events.ErrorKind(status, failure) gives resp.error_kind (context-guru#1891). A timed-out ping
// has no Status, so it maps from events.FailureUpstreamTimeout alone; a failed ping with a status
// maps from that status; a sent or refused ping carries no error_kind.
func TestBuildPingErrorKind(t *testing.T) {
	cases := []struct {
		name string
		r    components.KeepAliveReport
		want string
	}{
		{"timed out", components.KeepAliveReport{Pings: 1, TimedOut: true}, "upstream_timeout"},
		{"429 rate limited", components.KeepAliveReport{Pings: 1, Status: 429}, "rate_limited"},
		{"529 overloaded", components.KeepAliveReport{Pings: 1, Status: 529}, "overloaded"},
		{"503 upstream error", components.KeepAliveReport{Pings: 1, Status: 503}, "upstream_error"},
		{"3xx failed, no error_kind", components.KeepAliveReport{Pings: 1, Status: 304}, ""},
		{"200 sent", components.KeepAliveReport{Pings: 1, Status: 200}, ""},
		{"refused", components.KeepAliveReport{Pings: 1, RefuseReason: "cost_ceiling", Status: 200}, ""},
		{"timed out with a status: timeout wins", components.KeepAliveReport{Pings: 1, TimedOut: true, Status: 429}, "upstream_timeout"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := PingFields(c.r).ErrorKind
			if got != c.want {
				t.Errorf("ErrorKind = %q, want %q", got, c.want)
			}
		})
	}
}

// A decision not to send a ping is outcome "refused" with its reason, and no status, latency or cost (§6.10).
func TestBuildPingRefused(t *testing.T) {
	p := BuildPing(components.KeepAliveReport{Pings: 3, RefuseReason: "cost_ceiling", Status: 200, DurationMs: 5, CostUSD: 0.2, Currency: "USD"})
	f := p.Host.Fields
	if f.Outcome != "refused" || f.RefuseReason != "cost_ceiling" || f.Kind != "plain" {
		t.Errorf("fields = %+v", f)
	}
	if f.Index == nil || *f.Index != 3 {
		t.Errorf("index = %v, want 3", f.Index)
	}
	if f.Status != nil || f.LatencyMs != nil || f.Cost != nil || f.Currency != "" {
		t.Errorf("a refused ping has no status, latency or cost: %+v", f)
	}
	if got := PingFields(components.KeepAliveReport{Pings: 1, Status: 200}); got.RefuseReason != "" || got.Outcome != "sent" {
		t.Errorf("a sent ping = %+v", got)
	}
}
