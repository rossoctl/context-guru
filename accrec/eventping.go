package accrec

import (
	"strings"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// PingFields builds the events.PingHostFields of a keeper report: the ping kind, outcome, index,
// status, error_kind, latency and cost (docs/accountant/events-integration-plan.md, Sub-plan C3).
// It sets cg.ping.error_kind (and so call.error_kind on a converted ping) by the same rule as
// resp.error_kind: events.ErrorKind(status, failure). BuildPing
// calls this for the context-guru proxy's own report. A host whose Ping.Ping or Window differs
// from BuildPing's (Cortex's pingEmitter, core/plugins/contextguru/ping.go, builds its own
// accountant.Ping because its thread and upstream come from its own accounting, not the report)
// calls PingFields directly, so the §6.10 fields it fills match the proxy's exactly, with no
// second copy of this mapping to drift from it. Every KeepAliveEmitter.KeepAlivePing call today is
// for an attempted ping — sent (keepalive/keeper.go's record1, keepalive/manual.go), failed by
// timeout (keeper.go's recordTimedOut), a sweep-question substitute, or a cache_aware_summarizer
// substitute (both keepalive/substitute.go). A report with RefuseReason set is a decision NOT to
// send a ping: it gets outcome "refused" and cg.ping.refuse_reason, and no status, latency or cost
// (§6.10). No keeper call site sends such a report yet, so the proxy reports no refusal today.
func PingFields(r components.KeepAliveReport) events.PingHostFields {
	kind := "plain"
	switch {
	case r.Manual:
		kind = "manual"
	case r.SweepAnswerUSD != 0 || r.SweepAnswer != (components.SweepAnswerTokens{}):
		kind = "sweep_question"
	case r.SummarySubstitute:
		kind = "summary"
	}

	outcome := "sent"
	if r.TimedOut || (r.Status != 0 && (r.Status < 200 || r.Status >= 300)) {
		outcome = "failed"
	}

	if r.RefuseReason != "" {
		fields := events.PingHostFields{Kind: kind, Outcome: "refused", RefuseReason: r.RefuseReason}
		if r.Pings > 0 {
			idx := r.Pings
			fields.Index = &idx
		}
		return fields
	}

	fields := events.PingHostFields{Kind: kind, Outcome: outcome}
	// SummaryRefresh: the keeper's own decision (keepalive/substitute.go's fireSummarySubstitute,
	// #1910 follow-up), carried verbatim — "paid", "not_worth_it", or "" when this ping was never a
	// refresh decision at all. The keeper writes only "paid" or "not_worth_it" today; the
	// accountant's own closed list (pingSummaryRefreshValues) maps anything else to "other" as a
	// backstop, not a value this code ever sends. Nothing here enforces the keeper's own two-value
	// claim — a future third value would reach the accountant's "other" mapping, not get caught here.
	fields.SummaryRefresh = r.SummaryRefresh
	if r.Pings > 0 { // 0 is manual.go's zero value (Pings not set there): not a window sequence number.
		idx := r.Pings
		fields.Index = &idx
	}
	if r.Status != 0 {
		status := r.Status
		fields.Status = &status
	}
	if outcome == "failed" {
		f := events.FailureNone
		if r.TimedOut {
			f = events.FailureUpstreamTimeout
		}
		fields.ErrorKind = events.ErrorKind(r.Status, f)
	}
	if r.DurationMs != 0 {
		latency := int(r.DurationMs)
		fields.LatencyMs = &latency
	}
	// CostUSD (components.KeepAliveReport's own doc) is not always US dollars, and 0 is
	// ambiguous between "priced at zero" and "not priced" (KeepAliveReport carries no priced
	// flag) — E4 treats that as unknown, so leave Cost/Currency absent rather than claim "free".
	//
	// currency follows r.Currency, the answering Price's own unit, the same rule
	// BuildCostFacts uses for cost.currency (#1751): "usd" only when it is actually USD, any
	// other named unit maps to "other" (events.md §6.7's own enum), never mislabeled "usd".
	if r.CostUSD != 0 {
		cost := r.CostUSD
		fields.Cost = &cost
		currency := "other"
		if strings.EqualFold(r.Currency, modelinfo.USD) {
			currency = "usd"
		}
		fields.Currency = currency
	}
	return fields
}

// BuildPing fills events.Ping from a components.KeepAliveReport
// (docs/accountant/events-integration-plan.md, Sub-plan C3).
func BuildPing(r components.KeepAliveReport) events.Ping {
	// 0 unless OneHour, the same rule accrec's own pingOf uses: the ping renews the entry at
	// whatever tier its markers set, not a fixed 5m, and the events module does not encode
	// Ping.TTL today (Emitter.Ping never reads it), so this value is otherwise inert.
	var ttl time.Duration
	if r.OneHour {
		ttl = time.Hour
	}

	return events.Ping{
		Ping: accountant.Ping{
			Session: r.Session, ThreadID: r.Thread, Model: r.Model,
			Usage: accountant.CallUsage{
				Usage: accountant.Usage{
					Input: int(r.FreshInput), CacheRead: int(r.CacheRead),
					CacheWrite: int(r.CacheWrite), CacheWrite1h: int(r.CacheWrite1h),
				},
				Output: int(r.Output), CostUSD: r.CostUSD,
			},
			At: time.UnixMilli(r.TS), Window: r.Window, TTL: ttl,
		},
		Window: accountant.PingWindowID(r.Thread, r.Window),
		// CallID carries the committed cache_aware_summarizer call's id (set only when
		// r.SummarySubstitute), so the converted accountant.call event's call.id matches the one
		// a later rewrite's applied_call names (events.md §6.15.3, rossoctl/accountant#254).
		CallID: r.CallID,
		// ParentThreadID is r.ParentThread verbatim: the SAME raw value the request that
		// established this entry passed as its own thread.parent (proxy/eventsemit.go's
		// emitEvent: capture.inherits when capture.hasInherit), so the module hashes this ping's
		// thread.parent to the same id_hash as that request's (context-guru#1915).
		ParentThreadID: r.ParentThread,
		Host: events.PingHostFacts{
			Identity: events.IdentityFacts{TenantHash: r.Tenant, UserHash: r.UserKey, ProjectHash: r.Project},
			Fields:   PingFields(r),
		},
		// x.thread_kind (context-guru#1916) is NOT set here: see the doc comment on CallEvent
		// (accrec/callevent.go) for why accrec cannot import cgevents. The caller
		// (proxyapp/eventskeepalive.go's KeepAlivePing, the one em.Ping(accrec.BuildPing(r)) call
		// site) sets Extra on the result instead, from the SAME r.Thread id Ping.ThreadID above
		// is built from.
	}
}
