package accrec

import (
	"context"
	"log/slog"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"
	acmetrics "github.com/rossoctl/accountant/metrics"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// PingSink keeps the facts of a priced ping for the thread's next real request, and counts the pings priced. The
// host owns the store. A nil sink is allowed.
type PingSink interface {
	Put(key string, f accountant.PingFacts, at time.Time)
	NotePriced()
}

// PingCalls are the two library calls PingSavings makes. A host passes its own to wrap or replace them, as a
// test does to make them panic. A zero value uses the library's.
type PingCalls struct {
	Ops        func(accountant.Ping, accountant.Billing) (accountant.RequestOps, accountant.PingFacts)
	Standalone func(accountant.RequestOps) accountant.Result
}

// ReportUsage is the billed usage of a keeper report.
func ReportUsage(r components.KeepAliveReport) Usage {
	return Usage{FreshInput: r.FreshInput, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite, CacheWrite1h: r.CacheWrite1h}
}

// SweepOperator is the operator a sweep question's own spend is booked on: accwire.Operator("extract_llm_sweep").
// extract_llm_sweep is a registered component, so it is not in accwire's list of operators outside the registry.
const SweepOperator = accwire.OperatorPrefix + "extract_llm_sweep"

// PingFromReport maps a keeper report to the library's Ping, with the WHOLE call as the ping. A host that books a
// keep-alive report calls KeepAliveEntries instead: it takes the sweep's answer out of the ping. r.CostUSD is
// deliberately not carried: the host prices the ping with its own rates. It is a thin wrapper over
// PingFromReportAs, with r.Route and r.Thread as the ping's Host and ThreadID (this proxy's own identity).
func PingFromReport(r components.KeepAliveReport) accountant.Ping {
	return PingFromReportAs(r, r.Route, r.Thread)
}

// PingFromReportAs maps a keeper report to the library's Ping, with the WHOLE call as the ping, as PingFromReport
// does, but with host and threadID in place of r.Route and r.Thread. A host whose own host and thread identity for
// the ping differs from the report's -- for example Cortex, whose upstream host and accountant thread come from its
// own pipeline context, not from the keeper's report (accountant#85) -- calls this instead of PingFromReport. A
// host that books a keep-alive report with its own identity calls KeepAliveEntriesAs instead: it takes the sweep's
// answer out of the ping.
func PingFromReportAs(r components.KeepAliveReport, host, threadID string) accountant.Ping {
	return pingOf(r, host, threadID, ReportUsage(r), int(r.Output))
}

// KeepAliveEntries is the one call a host makes to book a keep-alive report (#1566), with r.Route and r.Thread as
// the ping's own host and thread identity, as PingFromReport does. It is a thin wrapper over KeepAliveEntriesAs. A
// host whose own host and thread identity differs from the report's -- for example Cortex (accountant#85,
// context-guru#1844) -- calls KeepAliveEntriesAs instead.
func KeepAliveEntries(r components.KeepAliveReport) (ping accountant.Ping, sweep *accountant.Operation) {
	return KeepAliveEntriesAs(r, r.Route, r.Thread)
}

// KeepAliveEntriesAs is KeepAliveEntries with host and threadID in place of r.Route and r.Thread, as PingFromReportAs
// is to PingFromReport. It returns the ledger entries:
//
//   - ping: the keeper's ping, with the usage the replaced ping would have had, host and threadID as its Host and
//     ThreadID;
//   - sweep: the sweep's own spend (operator context-guru.extract_llm_sweep), with host as its ModelCall.Host, or nil.
//
// Without a sweep answer (SweepAnswerUSD 0, or no token parts on the report) there is only the ping, the whole call,
// as PingFromReportAs gives it. With one, the answer's tokens (r.SweepAnswer, set by the keeper from the split it
// priced SweepAnswerUSD with) move from the ping to the sweep, tier by tier, so the two add up to the call. The
// sweep's operation carries no ChangeID: a spend is booked once, on the entry that paid it. No price is read.
// A host prices both with its own rates.
func KeepAliveEntriesAs(r components.KeepAliveReport, host, threadID string) (ping accountant.Ping, sweep *accountant.Operation) {
	a := r.SweepAnswer
	// The ping part must hold something: the library marks a spend with no usage as unpriced (ping_result_unknown).
	if r.SweepAnswerUSD <= 0 || a.IsZero() || a == (components.SweepAnswerTokens{FreshInput: r.FreshInput, CacheRead: r.CacheRead,
		CacheWrite: r.CacheWrite, CacheWrite1h: r.CacheWrite1h, Output: r.Output}) || a.FreshInput > r.FreshInput || a.CacheRead > r.CacheRead ||
		a.CacheWrite > r.CacheWrite || a.CacheWrite1h > r.CacheWrite1h || a.Output > r.Output {
		return PingFromReportAs(r, host, threadID), nil
	}
	rest := Usage{FreshInput: r.FreshInput - a.FreshInput, CacheRead: r.CacheRead - a.CacheRead,
		CacheWrite: r.CacheWrite - a.CacheWrite, CacheWrite1h: r.CacheWrite1h - a.CacheWrite1h}
	// wholePromptTokens is the WHOLE provider call's prompt size (CacheWrite already counts CacheWrite1h once, as
	// components.SweepAnswerTokens' comment says), the rate tier both split parts must be priced at so they add up
	// to the call priced once (cortex#2622 review comment). modelinfo.PromptTokens is the one place that says what
	// counts as prompt size (cortex#2618 review comment).
	wholePromptTokens := modelinfo.PromptTokens(r.FreshInput, r.CacheRead, r.CacheWrite)
	ping = pingOf(r, host, threadID, rest, int(r.Output-a.Output))
	ping.PromptTokens = wholePromptTokens
	sweep = &accountant.Operation{
		ID: "sweep-answer", Kind: accountant.KindSpend, Operator: SweepOperator,
		Call: &accountant.ModelCall{Host: host, Model: r.Model, PromptTokens: wholePromptTokens, Usage: accountant.CallUsage{
			Usage:  Usage{FreshInput: a.FreshInput, CacheRead: a.CacheRead, CacheWrite: a.CacheWrite, CacheWrite1h: a.CacheWrite1h}.Accountant(),
			Output: int(a.Output)}},
	}
	return ping, sweep
}

// KeepAlivePluginSplit is the dollar and token split KeepAlivePluginSpend returns: the sweep's own share of
// a split keep-alive, and the ping's own share derived from it, so a host only assigns fields and does no
// cost math of its own (#1888 / cortex#2629 review).
type KeepAlivePluginSplit struct {
	// CostUSD is the sweep's price, accountant.CallCost at the whole call's prompt tier (via CallCostOf, the
	// same call CallOps uses for a run's own calls).
	CostUSD float64
	// EstimatedCostUSD is the part of CostUSD a fallback rate priced, at the SAME prompt tier as CostUSD
	// (modelinfo.Price.At(PromptTokens).FallbackCost on the sweep's own cache-read tokens), the same rule
	// llm.inference.estimated_cost.usd uses (#1248). Never more than CostUSD.
	EstimatedCostUSD float64
	// Usage is the sweep's own tokens, by tier, for llm.plugin.tokens.
	Usage accountant.CallUsage
	// PingCostUSD is the ping's own share: r.CostUSD minus CostUSD, clamped to 0. r.CostUSD is the keeper's
	// own whole-call price at request time; CostUSD above is priced again here, at emit time, from
	// whatever rate map the host holds then. The two should never disagree (both read the one price
	// source), but if a later rate change ever makes CostUSD exceed r.CostUSD, PingCostUSD floors at 0
	// rather than go negative. The two shares then no longer add up to the whole call for that one ping;
	// neither series goes negative, and the next ping, priced consistently again, is unaffected.
	PingCostUSD float64
}

// KeepAlivePluginSpend is the sweep's own share of a split keep-alive (KeepAliveEntriesAs), for a host's
// llm.plugin.* metrics (context-guru#1888, cortex#2629, #1844): both hosts push the same split, so it lives
// here rather than in each host's own metrics code. ok is false for a plain keep-alive (no sweep answer on
// the report) or when the sweep's model has no rate: a host then pushes nothing new, and its keep-alive
// metric keeps reporting the whole call, as before #1888. at is the time that picks the rate (W6.10); the
// zero time prices at now.
func KeepAlivePluginSpend(r components.KeepAliveReport, pricer modelinfo.Pricer, at time.Time) (split KeepAlivePluginSplit, ok bool) {
	_, sweep := KeepAliveEntriesAs(r, "", "")
	if sweep == nil || sweep.Call == nil {
		return KeepAlivePluginSplit{}, false
	}
	cost, _ := CallCostOf(pricer, *sweep.Call, at)
	if cost == nil {
		return KeepAlivePluginSplit{}, false
	}
	split.Usage = sweep.Call.Usage
	split.CostUSD = *cost
	if price, _, found := modelinfo.PriceSourced(pricer, context.Background(), sweep.Call.Model); found {
		// The fallback part prices at the SAME tier as CostUSD (CallCostOf picks its rate at
		// sweep.Call.PromptTokens, the whole call's prompt): a tiered model's cache-read rate above its
		// line can differ from the base rate FallbackCost would otherwise use (#1888 round-1 review).
		split.EstimatedCostUSD = price.At(sweep.Call.PromptTokens).FallbackCost(int64(sweep.Call.Usage.CacheRead))
		if split.EstimatedCostUSD > split.CostUSD {
			split.EstimatedCostUSD = split.CostUSD // a part of the sweep's own cost, never more
		}
	}
	split.PingCostUSD = r.CostUSD - split.CostUSD
	if split.PingCostUSD < 0 {
		split.PingCostUSD = 0 // see PingCostUSD's own comment
	}
	return split, true
}

func pingOf(r components.KeepAliveReport, host, threadID string, u Usage, output int) accountant.Ping {
	return accountant.Ping{
		Session: r.Session, ThreadID: threadID, Model: r.Model, Host: host,
		Usage: accountant.CallUsage{Usage: u.Accountant(), Output: output},
		At:    pingStart(r), Window: r.Window,
		// The TTL the ping asked: 1 hour for a ping that carried 1-hour markers (none since v0.7.12). A plain ping
		// leaves it 0 (not known): the library then judges the entry by the previous request's markers.
		TTL: oneHourIf(r.OneHour),
	}
}

// pingStart is when the ping began. The report's TS is when it was recorded, after the response, and the library
// measures the entry gap from the START of a request or ping, as the provider measures the TTL (accountant design
// §5.2; PingFacts.At is "when the ping started"). A ping that streams for minutes would otherwise shorten the gap.
func pingStart(r components.KeepAliveReport) time.Time {
	return time.UnixMilli(r.TS).Add(-time.Duration(r.DurationMs * float64(time.Millisecond)))
}

// PingSavings prices one keep-alive ping as a spend operation and stores its facts in st for the
// thread's next real request. ok is false, and nothing is stored, for a ping that is not
// converted: no Window (its ChangeID would be shared by every such ping), a status outside
// 200-299, or no usage (it billed nothing). Manual and sweep-substitute pings are converted.
//
// A MANUAL ping works like a scheduled one: its facts are stored, and the accountant credits the rescue on the
// thread's next real request (#1460). Its row books no estimate (ManualSavedUSD), so the write it avoided is
// counted once, as that rescue. Before #1460 the row booked the user's estimate and the facts were not stored,
// because both together counted the write twice (context-guru#768 B3: $0.0200 booked, about $0.0096 true).
//
// A panic in the library is recovered and logged, and the ping is reported as not converted. The keeper
// runs this in its own goroutine, so an unrecovered panic would end the process (issue #918).
func PingSavings(r components.KeepAliveReport, st PingSink, calls PingCalls) (res accountant.Result, ok bool) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("accountant: ping pricing panicked; the ping is recorded with no saving", "panic", p)
			res, ok = accountant.Result{}, false
		}
	}()
	if calls.Ops == nil {
		calls.Ops = accountant.PingOps
	}
	if calls.Standalone == nil {
		calls.Standalone = accountant.ComputeStandalone
	}
	if r.Window.IsZero() || r.Status < 200 || r.Status > 299 ||
		r.FreshInput+r.CacheRead+r.CacheWrite+r.CacheWrite1h+r.Output == 0 {
		return accountant.Result{}, false
	}
	ping, sweep := KeepAliveEntries(r)
	billing := accountant.Billing{Mode: accountant.BillingAPI}
	ops, facts := calls.Ops(ping, billing)
	if sweep != nil {
		ops.Ops = append(ops.Ops, *sweep) // the sweep's own spend, beside the keeper's ping (#1566)
		// The facts describe the WHOLE call, as before the split: the thread's next request reads them to find
		// what the ping kept warm, and a write that renewed the entry counts. The split changes the ledger
		// entries only.
		_, facts = calls.Ops(PingFromReport(r), billing)
	}
	res = calls.Standalone(ops)
	if st != nil {
		st.NotePriced()
	}
	if st != nil {
		st.Put(record.PingKey(r.Session, ThreadID(r.Thread)), facts, time.UnixMilli(r.TS))
	}
	return res, true
}

// PingObservation is the savings-counter observation of a priced ping. Output stays unset on purpose: a ping
// books only a spend operation, and its output is priced through the spend call.
func PingObservation(r components.KeepAliveReport, res accountant.Result) acmetrics.Observation {
	return acmetrics.Observation{
		Meta: accountant.RequestMeta{RequestID: "", Session: r.Session, Model: r.Model, ModelKey: ModelKey(r.Model),
			At: time.UnixMilli(r.TS), Billing: accountant.Billing{Mode: accountant.BillingAPI}},
		Usage:  ReportUsage(r).Accountant(),
		Result: res,
	}
}

// BookPing is the always-on path of a ping (#1457). It prices the ping (PingSavings), stores its facts for the
// thread's next real request, and books the result into the savings counters. It needs no dashboard. ok is false
// when the ping is not converted, and then nothing is booked. A panic in the sink costs the metric only: the
// result is returned either way. obs may be nil.
func BookPing(r components.KeepAliveReport, st PingSink, calls PingCalls, obs acmetrics.Observer) (accountant.Result, bool) {
	res, ok := PingSavings(r, st, calls)
	if !ok || obs == nil {
		return res, ok
	}
	func() {
		defer func() {
			if p := recover(); p != nil {
				slog.Error("metrics: ping Observe panicked; this ping books no savings metric", "panic", p)
			}
		}()
		obs.Observe(PingObservation(r, res))
	}()
	return res, ok
}

// oneHourIf is time.Hour when on, else 0.
func oneHourIf(on bool) time.Duration {
	if on {
		return OneHourTTL
	}
	return 0
}
