package keepalive

import (
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/context-guru/waitcause"
)

// cachePhaseAt classifies the cache phase of an entry last touched at prevStartedAt, for a
// `cache_state: pre_expiry` keep-alive-substitute candidate to check against (see
// fireSummarySubstitute) — the keeper's own "due for a ping" timing is a DIFFERENT question from
// "is this candidate's configured pre-expiry window live right now", and the two can diverge (a
// manager strategy's K>1 schedule, or a component configured with a narrower pre_expiry_seconds
// than the keeper's own Idle).
//
// prevStartedAt, NOT e.startedAt: by the time fire() runs, sweep has already overwritten
// e.startedAt with this ping's own (not yet sent) start — reading it here would answer "how long
// until THIS ping's refresh expires" (always nearly the full TTL) instead of "how close was the
// ENTRY to expiring before this ping". See pingJob.prevStartedAt.
//
// Deliberately NOT Ctx.CachePhase itself: that function also handles an unknown idle time, which
// does not arise here — a live kaEntry always knows its own idle time exactly (now - prevStartedAt,
// never "unknown"). It also handles CacheTTLMinimum, which DOES reach this function: OpenAI's
// 30 minutes is a minimum. Ctx.CachePhase never reports PreExpiry for a minimum; this function does,
// because the keeper knows when it pings and only asks whether that ping is close to the end.
//
// ttl is the entry's cache lifetime, from cacheLifetime: 30 minutes on an OpenAI thread, which an
// earlier version of this function treated as 5, so at 28 minutes it read Cold and a pre_expiry
// substitute never ran there (#715).
func cachePhaseAt(prevStartedAt, now time.Time, ttl, preExpiry time.Duration) components.CachePhase {
	// Past the lifetime this reads Cold. On OpenAI the 30 minutes is a minimum, so that is not proof
	// of expiry; the only caller compares against PreExpiry, so Cold and Unknown act the same there.
	remaining := ttl - now.Sub(prevStartedAt)
	if remaining <= 0 {
		return components.CachePhaseCold
	}
	if remaining <= preExpiry {
		return components.CachePhasePreExpiry
	}
	return components.CachePhaseWarm
}

// preExpiryFor resolves a candidate's configured pre_expiry_seconds (0 = the component's own
// default), mirroring components.Trigger.PreExpiry without needing a Trigger value here.
func preExpiryFor(seconds int) time.Duration {
	if seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return components.DefaultPreExpiry
}

// substituteWindow is the pre-expiry window the substitute's phase check uses for this entry. An
// operator's own pre_expiry_seconds is kept as set. The DEFAULT is widened to the keeper's own
// slack (the cache lifetime minus its idle period) plus two sweep ticks, because the keeper pings
// exactly that far before expiry: a window narrower than that reads every ping as Warm, and a
// pre_expiry substitute never takes one (#715, #717 review). On Anthropic at the defaults the slack
// is 300 s - 240 s = 60 s, so the window is 60 s + 2 ticks = 64 s. On OpenAI it is
// 30 min - 28 min = 120 s, so the window becomes 124 s.
//
// CAPPED at maxSubstituteWindow. The slack of a SHORT schedule is large — a 60 s idle on a
// 5-minute cache leaves 240 s, a 1-hour ask that was not granted leaves about 55 minutes — and an
// uncapped window would then cover the whole idle span, so the substitute would take every ping
// from the first, minutes before expiry, which is what pre_expiry exists to refuse (#717 review).
func substituteWindow(seconds int, ttl, idle time.Duration) time.Duration {
	w := preExpiryFor(seconds)
	if seconds > 0 {
		return w
	}
	if slack := min(ttl-idle+2*tick, maxSubstituteWindow); slack > w {
		return slack
	}
	return w
}

// extraSummaryWindow is the pre-expiry window for the summary's EXTRA request only (#776): after a text
// turn the summary goes out after the last planned ping, at the extra slot, extraSlotMargin before the
// normal hold deadline (210 s after the last ping at the 5-minute defaults). The cache then has
// ttl - (idle - extraSlotMargin) left (90 s), so the window widens to that plus two sweep ticks (94 s),
// and never narrows. A planned ping and every other summary path keep substituteWindow.
// The extra request runs on the 210 s mark, so the window gets more time.
func extraSummaryWindow(w, ttl, idle time.Duration) time.Duration {
	if extra := ttl - (idle - extraSlotMargin) + 2*tick; extra > w {
		return extra
	}
	return w
}

// maxSubstituteWindow bounds the widened default window: twice the component's 60 s default plus
// two 2 s sweep ticks, 124 s. That still covers every schedule this repo ships, the widest being
// OpenAI's 120 s slack (modelinfo.OpenAIMinimumCacheTTL - OpenAIDefaultKeepAliveIdle) plus the
// same two ticks.
const maxSubstituteWindow = 2*components.DefaultPreExpiry + 2*tick

// fireSummarySubstitute tries to replace this due ping with cache_aware_summarizer's own
// cache-reading call. Returns true when it did — the caller must then not also send an ordinary
// ping. False covers every reason not to, and the caller's existing ping flow is the fallback for
// all of them without needing to know which: no material is registered for this session (the
// component is not in this tenant's pipeline, or no turn has reached the registration point —
// see offload.KeepAliveSubstitute), the registry's own "a checkpoint already exists" refusal, a
// projected cost over the keep-alive $ cap, or the call itself declining, timing out, erroring,
// or coming back empty.
//
// Fail open throughout, by construction: nothing here can leave this ping unset for the idle
// span it was due for, because every "no" falls through to the code fire() already runs.
//
// j is a pointer so the refresh gate's own decision (j.summaryRefresh = "paid" or "not_worth_it",
// #1910 follow-up) survives a decline into the caller's own copy: fireSubstitute passes that
// same pointer through to the ordinary ping path, whose report then carries it. "not_worth_it"
// is set at the gate, because the gate's own refusal IS the ping's outcome. "paid" is set only
// AFTER the dispatch below commits (not at the gate): a gate pass followed by a failed call
// (in-flight, concurrency full, timeout, declined, error — "call failed" happens after the gate,
// not before) still sends the ordinary ping, and that row must not claim a refresh that never
// happened. Every decline before the gate (no candidate, phase mismatch, over budget) leaves
// j.summaryRefresh untouched ("") — none of those is a refresh decision at all.
func (k *Keeper) fireSummarySubstitute(j *pingJob) bool {
	// THIS thread's candidate (#423): the registry is keyed by session + thread, because a
	// candidate's span is one thread's conversation and the ping refreshes one thread's prefix.
	dispatch, info, reason, ok := offload.KeepAliveSubstitute(thread.Key(j.session, j.thread))
	if !ok {
		// WAS silent — "no candidate" (the ordinary case for most sessions) and "a candidate
		// existed but a checkpoint already covers it" (routine, but a DIFFERENT fact) used to be
		// one indistinguishable false. Counted separately so a session that SHOULD have a
		// candidate and does not (cache_aware_summarizer is in the pipeline, turns are declining
		// with a cache_state gate that implies registration — see Offload's own comment on
		// registering unconditionally) is diagnosable instead of looking identical to a session
		// the component never touched at all.
		switch reason {
		case offload.KeepAliveReasonCheckpointExists:
			k.summarySubstituteCheckpointExists.Add(1)
		default:
			k.summarySubstituteNoCandidate.Add(1)
		}
		slog.Debug("context-guru: cache_aware_summarizer keep-alive substitute not offered",
			"tenant", tenantLabel(j.tenant), "session", j.session, "reason", string(reason))
		return false
	}
	e := j.e
	k.mu.Lock()
	model, prefix, ttl1h := e.model, e.prefix, e.ttl1h || e.pol.HeadTTL1h
	miss, capPol := e.missUSD, e.capPolicy()
	route := e.route
	endpoint, ttl, idle := e.endpoint, cacheLifetime(e.provider, model, ttl1h), e.pol.Idle
	k.mu.Unlock()
	window := substituteWindow(info.PreExpirySeconds, ttl, idle)
	if j.extra {
		window = extraSummaryWindow(window, ttl, idle)
	}
	phase := cachePhaseAt(j.prevStartedAt, k.now(), ttl, window)
	// A `pre_expiry` candidate asked to spend only when ITS OWN notion of the pre-expiry window
	// is live, not merely whenever the keeper happens to be sending a ping — the two can diverge
	// (a manager strategy's K>1 schedule, a short idle override, or a component configured with a
	// narrower pre_expiry_seconds than the keeper's own Idle). With pre_expiry_seconds unset the
	// window is widened to the keeper's slack, but only up to maxSubstituteWindow, so a short
	// schedule still reads its early pings as Warm (substituteWindow). `any` has no such condition. Computed by
	// cachePhaseAt from this entry's own clock and cache lifetime, not approximated from timing
	// alone. It differs from Ctx.CachePhase on OpenAI on purpose: that one treats the 30 minutes as
	// a minimum and never reports PreExpiry there, while the keeper knows exactly when it pings.
	if info.CacheState == components.CacheStatePreExpiry && phase != components.CachePhasePreExpiry {
		k.summarySubstitutePhaseMismatch.Add(1)
		return false
	}
	// Respect the keep-alive $ cap on a PROJECTION, before spending anything.
	//
	// THE VALUE RULE (#1439). The summary takes the place of one ping and renews the same entry, so
	// it protects the miss that ping protects. It is allowed when it costs less than that miss
	// (SubstituteVerdict). An explicit operator cap still applies; unset means no flat cap.
	cost := k.projectedSummaryUSD(model, endpoint, prefix)
	if v := capPol.SubstituteVerdict(cost, miss); v != VerdictOK {
		k.summarySubstituteOverBudget.Add(1)
		slog.Debug("context-guru: cache_aware_summarizer keep-alive substitute refused ("+v.Reason()+
			"); pinging normally instead",
			"tenant", tenantLabel(j.tenant), "session", j.session,
			"estimate_usd", cost, "miss_usd", miss, "cap_usd", capPol.PingCap(), "verdict", v.Reason())
		return false
	}
	// REFRESHING an existing reserve (as opposed to creating a session's first one) only earns
	// back its own cost when the material it folds in is worth more than the call adds — see
	// issue #415. Creating the first reserve has no such test: it is compared against "no reserve
	// at all" (the full-rewrite cold return this whole mechanism exists to avoid), not against a
	// slightly smaller one, so info.IsRefresh gates this block to the refresh case alone.
	//
	// WHAT THE REFRESH ADDS, NOT WHAT THE CALL COSTS (#1144). A refresh at a planned ping takes
	// the place of a due ping that reads the same prefix, so that read is paid either way. The cost to weigh is the
	// extra over the ping: the reply. `cost` (the whole call) stays the figure for the spending cap
	// above. refresh_cost: full keeps the old test, against `cost`.
	if info.IsRefresh {
		saving := k.expectedRefreshSavingUSD(model, endpoint, prefix, info.RefreshTailTokens)
		extra := k.projectedRefreshExtraUSD(model, prefix, route, endpoint)
		// The extra cost is the right figure only when the refresh REPLACES a ping that reads the
		// same bytes: a planned ping (not the extra slot, where a decline sends nothing, so the
		// refresh adds the whole call) and a candidate on the prefix_ask path (messages and
		// model.source: config read the prefix at their own price). Anything else weighs the
		// whole call, as before #1144.
		weighed := extra
		if info.RefreshFullCost || j.extra || !info.ReadsPingPrefix {
			weighed = cost
		}
		if saving < weighed {
			k.summarySubstituteRefreshNotWorthIt.Add(1)
			// Written back onto the caller's own job so the ordinary ping that fire() now sends in
			// this substitute's place reports the decision too (#1910 follow-up).
			j.summaryRefresh = "not_worth_it"
			slog.Debug("context-guru: cache_aware_summarizer refresh would cost more than it saves; "+
				"pinging normally instead",
				"tenant", tenantLabel(j.tenant), "session", j.session,
				"tail_tokens", info.RefreshTailTokens, "expected_saving_usd", saving,
				"projected_cost_usd", cost, "extra_cost_usd", extra, "refresh_cost_full", info.RefreshFullCost)
			return false
		}
		k.summarySubstituteRefreshPaid.Add(1)
		slog.Debug("context-guru: cache_aware_summarizer refresh pays for itself; refreshing the reserve",
			"tenant", tenantLabel(j.tenant), "session", j.session,
			"tail_tokens", info.RefreshTailTokens, "expected_saving_usd", saving,
			"projected_cost_usd", cost, "extra_cost_usd", extra, "refresh_cost_full", info.RefreshFullCost)
		// NOT set here: the gate passing is not the same fact as the call actually committing.
		// Setting j.summaryRefresh = "paid" here would survive onto the ordinary ping (via
		// record1/recordTimedOut) if the dispatch below then fails to commit (#1923 round-1
		// review) -- a row with SummarySubstitute == false reporting a refresh that never
		// happened. Set below, only once dispatch has actually committed.
	}
	start := k.now()
	res := dispatch(offload.CacheAwareSummarizerCallTimeout())
	ms := float64(k.now().Sub(start).Microseconds()) / 1000.0
	if !res.Committed {
		k.summarySubstituteFailed.Add(1)
		switch res.Reason {
		case offload.KeepAliveReasonInFlight:
			k.summarySubstituteInFlight.Add(1)
		case offload.KeepAliveReasonConcurrencyFull:
			k.summarySubstituteConcurrencyFull.Add(1)
		}
		slog.Debug("context-guru: cache_aware_summarizer keep-alive substitute produced no "+
			"summary; pinging normally instead",
			"tenant", tenantLabel(j.tenant), "session", j.session, "reason", string(res.Reason))
		return false
	}
	// The gate passed AND the call committed: only now is "paid" true of this ping. Set after
	// dispatch, not at the gate, so a gate pass followed by a failed dispatch (in-flight,
	// concurrency full, timeout, declined, error) leaves the ordinary ping's own
	// j.summaryRefresh at "" instead of carrying a refresh that never happened.
	if info.IsRefresh {
		j.summaryRefresh = "paid"
	}
	spent := k.recordSummarySubstitute(*j, res, ms, start)
	slog.Debug("context-guru: cache keep-alive ping (via cache_aware_summarizer)",
		"tenant", tenantLabel(j.tenant), "session", j.session, "ping", j.ping,
		"cache_read", res.CacheRead, "cache_write", res.CacheWrite, "output", res.Output,
		"cost_usd", spent, "ms", ms)
	return true
}

// recordSummarySubstitute books a substituted ping exactly like record1 books an ordinary one —
// the session's running spend, the process counter, the cache-liveness clock, and the host's
// KeepAliveReport — plus the one difference that justifies a separate function: `pings` is
// incremented here as PINGS.Add(1) the same as record1, so a substituted ping is counted once
// toward the process-wide ping figure (never twice: the ordinary ping path that would have
// counted it never runs, because fireSummarySubstitute returned true). This row is the ONE record
// of a committed substitute call's spend: commissionSync defers only a detail row for it (no
// ledger tokens), so requests.cg_llm_cost_usd does not count it a second time (#455).
func (k *Keeper) recordSummarySubstitute(j pingJob, res offload.KeepAliveSummaryResult, ms float64, startedAt time.Time) float64 {
	u := Usage{FreshInput: int64(res.FreshInput), CacheRead: int64(res.CacheRead),
		CacheWrite: int64(res.CacheWrite), Output: int64(res.Output),
		CacheWrite1h: int64(res.CacheWrite1h)}
	cost := k.recordSubstitutePing(j, res.Model, u, ms, startedAt, 0, components.SweepAnswerTokens{}, res.Header, true, res.CallID)
	k.summarySubstituted.Add(1)
	return cost
}

// recordSubstitutePing is the booking both substitutes share: a call that read the cached prefix in
// place of a ping is booked as the ping it replaced.
//
// answerUSD is what the answer cost beyond the ping's own read (0 for the summary): it is carried on
// the ping row in its own field.
//
// summary is true only from recordSummarySubstitute: it sets the report's SummarySubstitute (#1785),
// since this call's answerUSD/answerTok are always 0/zero and so cannot carry that signal themselves.
//
// hdr is the substitute call's response headers, passed through to the report as record1 does for
// an ordinary ping (#1016). The keeper reads nothing from them; nil when the call had none.
//
// callID is the committed call's id (res.CallID from recordSummarySubstitute, "" from the sweep
// path), carried onto the report's own CallID so a sink can join this ping's event to a later
// rewrite's applied_call (rossoctl/accountant#254).
func (k *Keeper) recordSubstitutePing(j pingJob, model string, u Usage, ms float64, startedAt time.Time, answerUSD float64, answerTok components.SweepAnswerTokens, hdr http.Header, summary bool, callID string) float64 {
	e := j.e
	k.mu.Lock()
	provider, route, preset, agent, userKey := e.provider, e.route, e.preset, e.agentLabel(), e.userKey
	parentThread, project := e.parentThread, e.project
	appliedStrategy, endpoint, prefix := e.tag, e.endpoint, e.prefix
	k.mu.Unlock()
	if model == "" {
		model = e.model
	}
	var price Price
	priced := false
	if model != "" {
		price, priced = k.price(endpoint, model, billedPrompt(u, prefix))
	}
	// Same clock, same gate, same reason as record1: a substitute call reads the SAME cached
	// prefix a ping would (it is built from the byte-identical forwarded body — see
	// offload.registerKeepAliveCandidate), so it refreshes the SAME liveness clock
	// cache_state: pre_expiry reads, and only when it read or wrote something: a write re-created
	// the entry and started a fresh lifetime (#580).
	if u.CacheRead > 0 || u.CacheWrite > 0 {
		// The question is built from the forwarded body, so it carries that body's own markers: a read with
		// plain markers moves a 1-hour entry back to 5 minutes (the same rule as PingNow). The tier is the one
		// those markers state, not the one the entry holds.
		j.touch(provider, startedAt.UnixMilli(), j.sentOneHour || apply.AllBreakpointsAskExtendedTTL(j.raw))
	}
	var cost float64
	var currency string
	if priced && !price.Zero() {
		currency = price.Unit()
		if u.CacheRead > 0 || u.CacheWrite > 0 || u.Output > 0 {
			// u.CacheWrite1h, not 0: see pingCost's own call to billedUSD for why the
			// 1h-tier subset has to be passed through rather than folded into the 5-minute rate.
			cost = billedUSD(price, model, billedPrompt(u, prefix), u)
		}
	}
	var w touchWrite
	k.mu.Lock()
	e.spent += cost
	e.refreshed = u.CacheRead
	if u.CacheRead > 0 || u.CacheWrite > 0 {
		e.refreshedAt = startedAt
		// The substitute renewed the entry at the tier its markers carry (the client's): D must not call the
		// entry gone from the last request alone.
		w = k.noteTouchLocked(j.st, j.key, startedAt, cacheLifetime(j.provider, model, j.sentOneHour || apply.AllBreakpointsAskExtendedTTL(j.raw)), u.CacheRead+u.CacheWrite, false)
	}
	k.mu.Unlock()
	w.put()
	for {
		old := k.spentUSD.Load()
		if k.spentUSD.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+cost)) {
			break
		}
	}
	k.pings.Add(1)
	if ka, ok := j.emitter.(components.KeepAliveEmitter); ok {
		ka.KeepAlivePing(components.KeepAliveReport{
			Tenant: j.tenant, Session: j.session, Thread: j.thread, Model: model, Provider: string(provider),
			Route: route, Pings: j.ping, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite,
			Output: u.Output, CostUSD: cost, Currency: currency, Status: 200, DurationMs: ms,
			TS: k.now().UnixMilli(), Agent: agent, Preset: preset,
			Strategy:          appliedStrategy,
			UserKey:           userKey,
			ParentThread:      parentThread,
			Project:           project,
			FreshInput:        u.FreshInput,
			CacheWrite1h:      u.CacheWrite1h,
			SweepAnswerUSD:    answerUSD,
			SweepAnswer:       answerTok,
			SummarySubstitute: summary,
			// j.summaryRefresh is "paid" on the summary path that reaches here (set once the
			// dispatch above has actually committed). On the sweep-question path (askSweep) it is
			// normally "" (a sweep question is never itself a refresh decision), with ONE
			// exception: fireSubstitute's PingNone case tries
			// `fireSummarySubstitute(j) || fireSweepSubstitute(*j)` on the SAME job, so a
			// "not_worth_it" decline from the summary attempt is still on j when the sweep
			// question is tried next, and lands here if that question commits. Kept, not cleared:
			// the refresh decision was still made for this ping, even though a sweep question
			// (not an ordinary ping) ends up carrying it.
			SummaryRefresh: j.summaryRefresh,
			CallID:         callID,
			// 0, not pingOutputBudget(route): this call asked for a full answer, not the 1-token read
			// an ordinary ping would have, so reporting the ping's own budget here would misdescribe
			// what was actually requested.
			MaxTokens: 0,
			Window:    j.gapStart,
			Header:    hdr,
		})
	}
	return cost
}

// sweepAnswerUSD prices the ANSWER of a question that replaced a ping (#404 point 9): everything the
// question cost beyond the read the plain ping would have made of the same prefix. That is the output
// (thinking tokens are billed as output), any fresh input (the question's own text) and any cache
// write, each at the model's rate. The read is the ping's and is not the answer's cost. 0 when the
// model has no price, which reads as unknown and never as free: the ping row's own cost is unchanged.
func (k *Keeper) sweepAnswerUSD(j pingJob, model string, u Usage) float64 {
	usd, _ := k.sweepAnswer(j, model, u)
	return usd
}

// sweepAnswer is sweepAnswerUSD with the same answer in tokens (#1566). It reads the entry's prefix ONCE, so the
// dollars and the tokens describe one split.
func (k *Keeper) sweepAnswer(j pingJob, model string, u Usage) (float64, components.SweepAnswerTokens) {
	e := j.e
	k.mu.Lock()
	endpoint, prefix, em := e.endpoint, e.prefix, e.model
	k.mu.Unlock()
	if model == "" {
		model = em
	}
	if model == "" {
		return 0, components.SweepAnswerTokens{}
	}
	price, ok := k.price(endpoint, model, billedPrompt(u, prefix))
	if !ok || price.Zero() {
		return 0, components.SweepAnswerTokens{}
	}
	prompt := billedPrompt(u, prefix) // the tier of the whole call, as the price lookup above
	ping := pingShare(j.sentOneHour, prefix, u)
	usd := max(0, billedUSD(price, model, prompt, u)-billedUSD(price, model, prompt, ping))
	if usd <= 0 {
		return 0, components.SweepAnswerTokens{}
	}
	return usd, components.SweepAnswerTokens{FreshInput: u.FreshInput - ping.FreshInput, Output: u.Output,
		CacheRead: u.CacheRead - ping.CacheRead, CacheWrite: u.CacheWrite - ping.CacheWrite,
		CacheWrite1h: u.CacheWrite1h - ping.CacheWrite1h}
}

// pingShare is the part of a question's usage that the keeper owns: what the plain ping it replaced would have
// billed. The sweep owns the rest, so SweepAnswerUSD + the ping's share = the call's cost, and the accountant
// needs no rule of its own (#1566).
//
//   - A 1-hour question (#1561) is the 1-hour ping: ONE read of the prefix, and the write of the new tokens at
//     the 1-hour switch (the bridge copy, about 10 tokens, is counted there too). The sweep owns the question's
//     own text, the output, and the reads of any later batch.
//   - A 5-minute question: the ping owns the read, and the write that RENEWED the entry. A plain ping that
//     found the entry gone would have written the prefix too, so the write up to what the read left of the
//     prefix (prefix - read) is the ping's. On a hit (read >= prefix) that is 0, and the write is the
//     question's own text, which the sweep owns. A write beyond the prefix is also the question's.
func pingShare(oneHour bool, prefix int64, u Usage) Usage {
	if oneHour {
		return Usage{CacheRead: min(u.CacheRead, prefix), CacheWrite: u.CacheWrite, CacheWrite1h: u.CacheWrite1h}
	}
	w := min(u.CacheWrite, max(0, prefix-u.CacheRead))
	return Usage{CacheRead: u.CacheRead, CacheWrite: w, CacheWrite1h: min(u.CacheWrite1h, w)}
}

// sweepOutputBudgetGuess is the assumed output size of the sweep's question, used ONLY to project its
// cost against the keep-alive $ cap before dispatching it, never a cap on the real call. A measured
// 12-candidate answer was 7,191 tokens including the model's reasoning; this is deliberately below
// that, because it only has to keep the question from being sent where even a small answer exceeds
// the per-ping ceiling.
const sweepOutputBudgetGuess = 4000

// projectedSweepUSD mirrors projectedSummaryUSD for the sweep's question: ONE question, which reads the
// cached prefix once and pays one answer.
func (k *Keeper) projectedSweepUSD(model, endpoint string, prefix int64) float64 {
	return k.projectedSweepBatchesUSD(model, endpoint, prefix, 1)
}

// projectedSweepBatchesUSD is the projected cost of a sweep of n questions (#132). A long list is asked in
// batches (extract_sweep_batch.go), and EACH batch reads the whole cached prefix again and pays its own
// answer, so n questions cost n x (prefix read + answer guess). Pricing one answer for a sweep of four
// would let it spend four times the per-ping ceiling the operator approved.
func (k *Keeper) projectedSweepBatchesUSD(model, endpoint string, prefix int64, n int) float64 {
	if model == "" || prefix <= 0 || n < 1 {
		return 0
	}
	price, ok := k.price(endpoint, model, pingPrompt(prefix))
	if !ok || price.Zero() {
		return 0
	}
	return float64(n) * (float64(prefix)*price.CacheRead + float64(sweepOutputBudgetGuess)*price.Output)
}

// affordableSweepBatches is how many of the planned batches the operator's cap (Policy.PingCap(), +Inf when
// unset) and the value rule admit: the largest n <= planned with n x (one question's projected cost) <=
// ceiling and below miss (SubstituteVerdict). 0 means not even one fits, and the
// caller sends the ordinary ping. A ceiling that admits fewer than planned LOWERS the batch count, so a
// ping still sweeps what it can afford (the smallest candidates are left unasked).
func (k *Keeper) affordableSweepBatches(model, endpoint string, prefix int64, planned int, ceiling, miss float64) int {
	if planned < 1 {
		planned = 1
	}
	one := k.projectedSweepBatchesUSD(model, endpoint, prefix, 1)
	if one <= 0 { // unpriced: the old behaviour, nothing to compare, nothing to lower
		return planned
	}
	// NO CAP admits every planned batch. Policy.PingCap() returns +Inf for an unset or negative MaxUSDPerPing ("no
	// ceiling", which somebody has to type on purpose). Dividing +Inf by a cost and converting it to int is
	// implementation-defined (MinInt64 on gc); the clamp below would turn that into "zero batches", so the
	// one policy that asks for no cap would get no sweep at all.
	//
	// A ceiling of zero or less (or NaN) keeps the meaning the old check had: every positive cost exceeds
	// it, so nothing is admitted. Policy.PingCap() never returns one (zero and below give +Inf), so
	// this is only a guard for a direct caller. It is EXPLICIT because int(NaN) and int(-Inf) are
	// implementation-defined: on gc they happen to be negative, which the clamp below also turns into zero,
	// so a test on this platform cannot tell this guard from that accident. The guard keeps the answer
	// right on a platform where the conversion differs.
	n := planned
	if !math.IsInf(ceiling, 1) {
		if !(ceiling > 0) {
			return 0
		}
		// A huge finite cap is unlimited: int() of a float past the int range is implementation-defined
		// (MinInt64 on gc/amd64), which the clamp would turn into zero batches.
		if q := ceiling / one; q >= float64(planned) {
			n = planned
		} else {
			n = max(0, int(q))
		}
	}
	// THE VALUE RULE (#1439): the questions of one ping slot protect ONE miss, so n of them are
	// weighed together against it, as K pings are. Lower n until the batch costs less than the miss.
	for n > 0 && (Policy{}).SubstituteVerdict(float64(n)*one, miss) != VerdictOK {
		n--
	}
	return n
}

// sweepWaitCause is the thread's wait cause (#453) for the question to store: what the response that
// established this entry was about to wait on, from its own tool_use names and stop reason and the
// thread's open-task counts. Recorded with the held answer; nothing decides on it.
func (k *Keeper) sweepWaitCause(j pingJob) offload.SweepPingWait {
	e := j.e
	k.mu.Lock()
	names, stop, usageOK, turnRead, terminal := e.toolUseNames, e.stopReason, e.usageOK, e.turnRead, e.terminal
	k.mu.Unlock()
	bg, tm := 0, 0
	if k.o.OpenTasks != nil {
		bg, tm = k.o.OpenTasks(j.tenant, j.session, j.thread)
	}
	waitingFor, tool := waitcause.ClassifyWaitingForClient(e.identity, terminal, names, stop, false, usageOK, bg, tm)
	return offload.SweepPingWait{WaitingFor: waitingFor, WaitTool: tool, LastTurnRead: int(turnRead)}
}

// fireSweepSubstitute sends extract_llm_sweep's question instead of this due ping (#404), or as the extra
// request after the last planned ping when the turn ended at a text turn (fireExtraSweep, #776). Returns true
// when the question stood in for the ping; the caller then sends no ordinary ping. Every other
// outcome returns false and the ordinary ping goes out, so a ping is never lost to this.
//
// The question is the same read of the cached prefix a ping is, plus an answer. It is sent only when
// the sweep registered candidates for THIS thread (offload.SweepPingSubstitute), the model is one the
// question does not hurt (#422, counted as sweep_model_declined), and its projected cost fits the
// per-ping ceiling.
func (k *Keeper) fireSweepSubstitute(j pingJob) (substituted bool) {
	return k.askSweep(&j)
}

// askSweep is the question behind fireSweepSubstitute.
func (k *Keeper) askSweep(j *pingJob) (substituted bool) {
	// Last line of defence: a panic anywhere in the question's bookkeeping leaves the ordinary ping.
	defer func() {
		if r := recover(); r != nil {
			k.sweepAskFailed.Add(1)
			slog.Error("context-guru: sweep keep-alive question panicked; pinging normally instead",
				"tenant", tenantLabel(j.tenant), "session", j.session, "thread", j.thread, "panic", r)
			substituted = false
		}
	}()
	// No sweep question while the thread waits for its own tool (#858): that span stays warm until the
	// result comes back, so a cut can never follow. The ordinary ping goes out.
	if j.e.toolWait() {
		slog.Debug("context-guru: sweep keep-alive question not offered: the thread waits for its own tool",
			"tenant", tenantLabel(j.tenant), "session", j.session, "thread", j.thread)
		return false
	}
	dispatch, info, reason, ok := offload.SweepPingSubstitute(thread.Key(j.session, j.thread))
	if !ok {
		slog.Debug("context-guru: sweep keep-alive question not offered",
			"tenant", tenantLabel(j.tenant), "session", j.session, "thread", j.thread, "reason", string(reason))
		return false
	}
	e := j.e
	k.mu.Lock()
	model, prefix, endpoint := e.model, e.prefix, e.endpoint
	miss, capPol := e.missUSD, e.capPolicy()
	ceiling := capPol.PingCap()
	k.mu.Unlock()
	// THE CEILING PRICES EVERY QUESTION THE SWEEP WILL ASK, not one (#132). The sweep plans info.Batches
	// questions, each reading the prefix again and paying its own answer. If the ceiling admits fewer than
	// planned, ask fewer (the smallest candidates stay unasked, counted as sweep_over_ask_cap); if it
	// admits none, send the ordinary ping.
	planned := info.Batches
	if planned < 1 {
		planned = 1
	}
	allowed := k.affordableSweepBatches(model, endpoint, prefix, planned, ceiling, miss)
	if allowed < 1 {
		cost := k.projectedSweepUSD(model, endpoint, prefix)
		k.sweepOverBudget.Add(1)
		slog.Debug("context-guru: sweep keep-alive question refused by the cost cap or the value rule; "+
			"pinging normally instead",
			"tenant", tenantLabel(j.tenant), "session", j.session, "estimate_usd", cost, "miss_usd", miss, "cap_usd", ceiling)
		return false
	}
	wait := k.sweepWaitCause(*j)
	if allowed < planned {
		k.sweepBatchesLowered.Add(1)
		wait.MaxBatches = allowed
		slog.Debug("context-guru: sweep keep-alive: the cost cap or the value rule admits fewer questions than planned; "+
			"asking fewer",
			"tenant", tenantLabel(j.tenant), "session", j.session, "planned", planned, "allowed", allowed,
			"ceiling_usd", ceiling)
	}
	start := k.now()
	res := dispatch(offload.CacheAwareSummarizerCallTimeout(), wait)
	ms := float64(k.now().Sub(start).Microseconds()) / 1000.0
	if !res.Substituted {
		// A full slot is counted by the offload side as sweep_concurrency_full. It is not a failed ask.
		if res.Reason != offload.SweepReasonConcurrencyFull {
			k.sweepAskFailed.Add(1)
		}
		slog.Debug("context-guru: sweep keep-alive question did not use the cache; pinging normally instead",
			"tenant", tenantLabel(j.tenant), "session", j.session, "thread", j.thread, "reason", string(res.Reason))
		return false
	}
	u := Usage{FreshInput: int64(res.FreshInput), CacheRead: int64(res.CacheRead),
		CacheWrite: int64(res.CacheWrite), Output: int64(res.Output), CacheWrite1h: int64(res.CacheWrite1h)}
	// The question already spent this usage: res.Ctx carries whatever BilledElsewhereCallback a host
	// registered upstream (components.WithBilledElsewhereCallback). If anything from here through a
	// successful recordSubstitutePing panics, the outer recover above still turns this ping into an
	// ordinary one — but nobody then books THIS usage anywhere (#1590). booked stays false until
	// recordSubstitutePing returns, so a panic in sweepAnswer, recordSubstitutePing itself, or the
	// KeepAlivePing it emits, all report here. Nothing to report when it finishes normally (booked
	// becomes true first), so this is a no-op then, and a no-op throughout for a host with no
	// registered callback.
	booked := false
	defer func() {
		if !booked && res.Ctx != nil {
			components.ReportBilledElsewhereUnbooked(res.Ctx, components.PrefixUsage{
				CacheRead: int(u.CacheRead), CacheWrite: int(u.CacheWrite), CacheWrite1h: int(u.CacheWrite1h),
				Fresh: int(u.FreshInput), Output: int(u.Output),
			})
		}
	}()
	answerUSD, answerTok := k.sweepAnswer(*j, res.Model, u)
	spent := k.recordSubstitutePing(*j, res.Model, u, ms, start, answerUSD, answerTok, res.Header, false, "")
	booked = true
	k.sweepSubstituted.Add(1)
	// THE guard, as in fire(): a question that wrote more than it read did not match the prefix. The
	// cache is refreshed by the write, but a repeat would pay the same mismatch, so stop.
	if u.CacheWrite > u.CacheRead {
		k.wrote.Add(1)
		k.markStopped(j.e)
		slog.Error("context-guru: sweep keep-alive question CREATED a cache entry instead of reading one; "+
			"not pinging this session again",
			"tenant", tenantLabel(j.tenant), "session", j.session, "thread", j.thread,
			"cache_write", u.CacheWrite, "cache_read", u.CacheRead)
	}
	slog.Debug("context-guru: cache keep-alive ping (via extract_llm_sweep)",
		"tenant", tenantLabel(j.tenant), "session", j.session, "thread", j.thread, "ping", j.ping,
		"offered", info.Offered, "proposed", res.Proposed, "held", res.Held,
		"cache_read", res.CacheRead, "cache_write", res.CacheWrite, "output", res.Output,
		"cost_usd", spent, "ms", ms)
	return true
}
