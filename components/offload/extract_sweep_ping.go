package offload

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/internal/extract"
	"github.com/rossoctl/context-guru/internal/logging"
	"github.com/rossoctl/context-guru/metrics"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/thread"
)

// THE QUESTION AT THE KEEP-ALIVE PING (#404, points 1, 2, 11).
//
// proxy/keepalive.go's keeper spends the caller's credential on a ping whose only job is to read the
// cached prefix and reset the provider's TTL. A prefix ask does the same read. So when this component
// has candidates for a thread, the keeper sends the sweep's question INSTEAD of the ping: same
// refresh, and the only extra cost is the answer. There is no timer of its own. No keep-alive means
// no question, and a prompt under the keep-alive floor of its wait (80k tokens, #444; 20k for a tool wait, background work, a teammate or a subagent) gets none, because the
// keeper never pings it.
//
// THE SAME PATTERN AS cache_aware_summarizer's substitute (cache_aware_keepalive.go), deliberately:
// the request pipeline REGISTERS material per thread after it runs, and the keeper LOOKS IT UP when a
// ping falls due. The keeper cannot ask itself, because everything the question needs (the candidate
// rules, the evidence, the verdict checks) lives here.
//
// WHAT IS REGISTERED is a snapshot of the conversation, not a list of candidates. Collecting
// candidates hashes every tool output and runs the co-reference index; doing that on every request
// for a ping that fires once per idle span would put a full pass on the hot path. The snapshot is a
// slice copy, and the pass runs only when a ping is due.
//
// FAIL OPEN. Every "no" leaves the ordinary ping to the keeper: no candidate, a model whose cache the
// question would break, nothing to ask about, an ask already made for this conversation, a full
// concurrency bound, a failed call. The ping is always sent in one form or the other.

// SweepPingReason says why SweepPingSubstitute declined, so the keeper's counters can tell "this
// thread never registered" from "it did and the model is one the question would hurt".
type SweepPingReason string

const (
	SweepReasonNone SweepPingReason = ""
	// SweepReasonNoCandidate: nothing registered. The component is not in this tenant's pipeline, or
	// the thread's last request did not reach the registration point. The ordinary case.
	SweepReasonNoCandidate SweepPingReason = "no_candidate"
	// SweepReasonModelDeclined: sweep_model_declined (#422). On this model the question would strip
	// the thinking blocks from the cached prefix and rewrite the cache at the write rate.
	SweepReasonModelDeclined SweepPingReason = "model_declined"
	// SweepReasonNoInventory: the conversation has no output the sweep may offer.
	SweepReasonNoInventory SweepPingReason = "no_inventory"
	// SweepReasonBelowMin: fewer candidates than min_inventory (1 unless an operator raised it).
	SweepReasonBelowMin SweepPingReason = "below_min_inventory"
	// SweepReasonAlreadyAsked: this conversation was already asked about at an earlier ping.
	SweepReasonAlreadyAsked SweepPingReason = "already_asked"
	// SweepReasonConcurrencyFull: the bound on simultaneous questions is full.
	SweepReasonConcurrencyFull SweepPingReason = "concurrency_full"
	// SweepReasonNoAsker: the route has no prefix asker.
	SweepReasonNoAsker SweepPingReason = "no_asker"
	// SweepReasonV3Rule: sweep v3 with selector rule makes no model call, so the ping is plain.
	SweepReasonV3Rule SweepPingReason = "v3_rule"
	// SweepReasonPanic: the question panicked and was recovered. The ping stays plain, and the
	// conversation is marked asked so the next ping is plain too. A panic inside ONE batch is caught per
	// batch (reason batch_panic): the other batches' answers are kept, and the conversation is still marked
	// asked, because that batch's model call may already have been paid for.
	SweepReasonPanic SweepPingReason = "panic"
)

// SweepPingWait is the thread's wait cause (#453) at the moment of the question, handed in by the
// keeper, which is where the tool names and the open-task counts are. Stored with the held answer.
// Stored, never used to decide, except LastTurnRead below.
type SweepPingWait struct {
	WaitingFor, WaitTool string
	// LastTurnRead is the cache_read of the thread's last real turn, 0 when unknown. It is the one
	// field here that decides something: the cache gate compares the question's read to it (#721).
	LastTurnRead int
	// MaxBatches, when > 0, is the most batches this sweep may ask: the keeper sets it to the number of
	// answers its per-ping cost ceiling admits (#132). The sweep then asks that many and leaves the rest
	// of the candidates unasked, counted as sweep_over_ask_cap. 0 = no limit beyond max_ask_batches.
	MaxBatches int
}

// SweepPingInfo is what a registered candidate looks like before the question is sent, for the
// keeper's cost projection and logs.
type SweepPingInfo struct {
	Model   string
	Offered int
	// Batches is the number of questions this sweep PLANS to ask: ceil(Offered / 12). The keeper prices
	// that many answers against its per-ping cost ceiling and may lower it (SweepPingWait.MaxBatches).
	Batches int
}

// SweepPingResult is what one question cost and produced, shaped like KeepAliveSummaryResult so the
// keeper books it exactly as it books a ping.
type SweepPingResult struct {
	Model                                     string
	FreshInput, Output, CacheWrite, CacheRead int
	CacheWrite1h                              int
	// Header is the response headers of the newest question that got an answer, or nil. The keeper
	// puts them on the ping row it books, as for KeepAliveSummaryResult.Header (#1016).
	Header http.Header
	// Substituted is true when the question reached the provider and touched the prefix (read or
	// wrote it). The keeper then counts it as the ping for this idle span. False means the keeper
	// sends the ordinary ping: the call never left, or failed before using the cache.
	Substituted bool
	// Held is true when the model's reply parsed and the answer is now held for this thread.
	Held bool
	// Offered, Proposed and ProposedTokens describe the answer: candidates asked, drops voted for,
	// and what those drops would remove.
	Offered, Proposed, ProposedTokens int
	Reason                            SweepPingReason
	// Gates and Events are the adjudication's own gate and event names for this question
	// (sweep_kept, sweep_unparseable, sweep_dropped, ...), the lists a request's Report would have
	// carried. The process-wide totals are in SweepPingCounters().Gates.
	Gates, Events map[string]int
	// Ctx is the per-call context the question was dispatched under: the one WithBilledElsewhere
	// marks (ask, unless cand.warm) and, through it, whatever BilledElsewhereCallback a host
	// registered upstream with WithBilledElsewhereCallback (context.Value walks up to a parent's
	// value). nil whenever Substituted is false: a priced-but-not-substituted call is already
	// reported from inside ask itself (GAP 1, #1590), so the keeper never needs to report it again.
	// Set only when Substituted is true, which is also the only case where the keeper goes on to
	// call recordSubstitutePing — the keeper reads nothing else from Ctx; it exists so the keeper
	// can call components.ReportBilledElsewhereUnbooked if a panic there skips its own booking of
	// this result. ask's own deferred cancel already ran by the time the keeper reads this field,
	// but a context's values stay reachable after it is cancelled, so the report still works.
	Ctx context.Context
}

// Process-wide counters, read by the keeper for /stats. Named for what they count, not for who
// reads them.
var (
	sweepPingAsked         atomic.Int64
	sweepPingHeld          atomic.Int64
	sweepPingFailed        atomic.Int64
	sweepPingModelDeclined atomic.Int64
	sweepPingNoInventory   atomic.Int64
	sweepPingAlreadyAsked  atomic.Int64
	sweepPingNoCandidate   atomic.Int64
	sweepPingHoldNoToolID  atomic.Int64
	sweepPingPanics        atomic.Int64
	sweepPingConcurrency   atomic.Int64
	sweepPingNotRegistered atomic.Int64

	sweepPingGateMu sync.Mutex
	sweepPingGates  = map[string]int64{}
)

// SweepPingStats is the ledger of the ping-time question.
type SweepPingStats struct {
	// Asked: questions that reached the provider. Held: of those, answers that parsed and are held.
	Asked, Held, Failed int64
	// ModelDeclined is sweep_model_declined: pings sent plain because the question would break the
	// cache on this model.
	ModelDeclined int64
	// NoInventory, AlreadyAsked and NoCandidate are the ordinary reasons a ping stayed a ping.
	NoInventory, AlreadyAsked, NoCandidate int64
	// HoldNoToolID counts judged outputs that could not be held because the agent's request has no
	// tool id for them.
	HoldNoToolID int64
	// ConcurrencyFull is sweep_concurrency_full: questions refused because every slot was busy. The
	// ping stays plain. NotRegistered counts requests that kept no conversation copy because the
	// keep-alive cannot ping their thread.
	ConcurrencyFull, NotRegistered int64
	// SummaryOwnedPing is sweep_summary_owned_ping (#404 point 10): pings where the sweep had a candidate
	// but the summarizer had one too, so the summary owned the ping and the sweep did not ask.
	SummaryOwnedPing int64
	// SummaryInFlight is sweep_summary_in_flight: pings where a summary was already running for the
	// thread, so the sweep did not ask.
	SummaryInFlight int64
	// ThreadBusy is sweep_ping_thread_busy: pings sent plain because an earlier substitute still held the
	// thread's claim.
	ThreadBusy int64
	// RetiredKeys counts retired settings found (and ignored) in configs, by key.
	RetiredKeys map[string]int64
	// Panics counts panics recovered in the ping-time question (collection, the ask, or the hold). Each
	// leaves the ping a plain ping.
	Panics int64
	// Gates counts the adjudication's own gate and event names (sweep_kept, sweep_unparseable, ...)
	// across ping-time questions, the counters a request's Report would have carried.
	Gates map[string]int64
}

// SweepPingCounters snapshots the ledger.
func SweepPingCounters() SweepPingStats {
	sweepPingGateMu.Lock()
	g := make(map[string]int64, len(sweepPingGates))
	for k, v := range sweepPingGates {
		g[k] = v
	}
	sweepPingGateMu.Unlock()
	sweepRetiredMu.Lock()
	rk := make(map[string]int64, len(sweepRetiredIgnored))
	for k, v := range sweepRetiredIgnored {
		rk[k] = v
	}
	sweepRetiredMu.Unlock()
	return SweepPingStats{RetiredKeys: rk, Asked: sweepPingAsked.Load(), Held: sweepPingHeld.Load(),
		Failed: sweepPingFailed.Load(), ModelDeclined: sweepPingModelDeclined.Load(),
		NoInventory: sweepPingNoInventory.Load(), AlreadyAsked: sweepPingAlreadyAsked.Load(),
		NoCandidate: sweepPingNoCandidate.Load(), HoldNoToolID: sweepPingHoldNoToolID.Load(),
		SummaryOwnedPing: sweepSummaryOwnedPing.Load(), SummaryInFlight: sweepSummaryInFlight.Load(), ThreadBusy: sweepPingThreadBusy.Load(),
		ConcurrencyFull: sweepPingConcurrency.Load(), NotRegistered: sweepPingNotRegistered.Load(), Panics: sweepPingPanics.Load(), Gates: g}
}

func bumpSweepPingGates(counts map[string]int) {
	if len(counts) == 0 {
		return
	}
	sweepPingGateMu.Lock()
	for n, c := range counts {
		sweepPingGates[n] += int64(c)
	}
	sweepPingGateMu.Unlock()
}

// countNames turns the adjudication's name lists into counts.
func countNames(into map[string]int, names []string) {
	for _, n := range names {
		into[n]++
	}
}

// sweepSlots bounds simultaneous questions. A question is a long call (a verdict per candidate, up to
// the reply budget), unlike a one-token ping, and the keeper dispatches every due thread at once.
var sweepSlots = make(chan struct{}, 4)

// Registry bounds. Smaller than the summarizer's: a registration holds a whole conversation.
const (
	maxSweepPingCandidates = 256
	// maxSweepPingAge is past the longest idle span the default keep-alive spends on one conversation
	// (K+1 pings of X, about 12 minutes). The keeper clears a registration when it stops tracking the
	// thread; this is the backstop for hosts that run without it.
	maxSweepPingAge = 30 * time.Minute
)

type sweepPingCandidate struct {
	e *ExtractSweep
	// ctx is the minimal request context the question needs, detached from the registering request
	// (see registerPing).
	ctx *components.Ctx
	// input is the pipeline's conversation at this component's position; raw is the agent's own,
	// the one the hash and the stale-prefix guard are measured on. Both are shallow copies.
	input, raw   []bschemas.ChatMessage
	registeredAt time.Time
	// asked is set once a question has been sent for this conversation, so a second ping in the same
	// idle span sends a plain ping instead of paying for the same answer twice.
	asked atomic.Bool
	// warmOnly marks a copy kept for a thread the keep-alive cannot ping (CanSweepAtPing said no at
	// registration). It belongs to the warm question alone: no ping, ping claim or extra request sees it
	// (#1193). The zero value is an ordinary registration.
	warmOnly bool
	// warm marks a question asked on the WARM path (#491). Its answer is held in process memory only
	// and never written to the Store, its counters are the warm path's own, and its cost is deferred
	// onto the next real request (there is no ping row to book it on).
	warm bool
	// minAge, when > 0, is the warm path's age floor: an output with fewer model turns after it is not
	// offered (sweep_warm_too_new). 0 for the ping.
	minAge int
}

var (
	sweepPingMu   sync.Mutex
	sweepPingCand = map[string]*sweepPingCandidate{}
)

// keepsCopy reports whether this thread may keep the registry's conversation copy. The keep-alive asks
// from it at a ping; the warm path asks from it after a forwarded request, so with warm on it needs no
// ping (#1191: IBM Bob's route is never pinged). No host hook means no keep-alive.
func (e *ExtractSweep) keepsCopy(c *components.Ctx) bool {
	return e.warm || pingable(c)
}

func pingable(c *components.Ctx) bool {
	return c.CanSweepAtPing != nil && c.CanSweepAtPing()
}

// dropWarmOnly removes reg when it is the warm question's own copy (warmOnly) and still the thread's
// registration. Such a copy has no other reader, so it goes when its question ends.
func dropWarmOnly(threadKey string, reg *sweepPingCandidate) {
	if reg == nil || !reg.warmOnly {
		return
	}
	sweepPingMu.Lock()
	if sweepPingCand[threadKey] == reg {
		delete(sweepPingCand, threadKey)
	}
	sweepPingMu.Unlock()
}

// registerPing snapshots this request's conversation for the keeper. Deferred from Offload so it sees
// the conversation as the component leaves it, replays included.
func (e *ExtractSweep) registerPing(c *components.Ctx, req *bschemas.BifrostChatRequest) {
	// Sweep v3 with selector rule: the ping question is always refused, so keep no copy of the conversation.
	if e.v3 && e.selector == selectorRule {
		return
	}
	if c == nil || c.Session == "" || c.PrefixAsk == nil || c.Store == nil || c.Bypass ||
		c.Mode == components.ModeObserve || req == nil || len(req.Input) == 0 {
		return
	}
	// A conversation copy is kept only for a thread that can be asked. The copies are content, held in
	// memory for up to maxSweepPingAge; a thread that will never be asked must not pay them. A thread the
	// keep-alive can ping keeps one for the ping. One it cannot ping keeps one only while a warm question
	// is due (#1191): no ping ever reads it, and no keeper would clear it, so it lives only as long as
	// that question (dropWarmOnly).
	key := thread.Key(c.Session, c.Thread)
	canSweepAtPing := pingable(c)
	if !canSweepAtPing && !(e.warm && warmDue(key)) {
		clearSweepPing(key)
		sweepPingNotRegistered.Add(1)
		return
	}
	// BOUND (#508 review D). The registration keeps a copy of the whole conversation for up to
	// maxSweepPingAge, so a thread that cannot have a candidate must not keep one. A tool output is a
	// candidate only at or above the floor, and a text's token count never exceeds its byte count, so
	// a conversation with no tool output of minTokens BYTES holds no candidate. The scan reads
	// lengths only.
	if !e.mayHaveCandidate(req.Input) {
		clearSweepPing(thread.Key(c.Session, c.Thread))
		return
	}
	cand := e.snapshotCandidate(c, req)
	cand.warmOnly = !canSweepAtPing
	sweepPingMu.Lock()
	defer sweepPingMu.Unlock()
	// Pruned on EVERY registration, not only at the cap: an idle thread's copy goes after
	// maxSweepPingAge however few threads there are. The scan is over at most maxSweepPingCandidates
	// entries and takes only a timestamp from each.
	pruneSweepPingLocked(cand.registeredAt)
	if _, exists := sweepPingCand[key]; !exists && len(sweepPingCand) >= maxSweepPingCandidates {
		return // fail toward not remembering a new thread; its pings stay pings
	}
	sweepPingCand[key] = cand
}

// snapshotCandidate copies the conversation and the minimal context a question needs, detached from
// the request that made them. The ping registry and the warm path (extract_sweep_warm.go) both use it.
func (e *ExtractSweep) snapshotCandidate(c *components.Ctx, req *bschemas.BifrostChatRequest) *sweepPingCandidate {
	baseCtx := c.Ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	cc := &components.Ctx{
		// context.WithoutCancel: the registering request is long finished by the time a ping asks, and
		// net/http cancels its context when the handler returns. Same detachment as the summarizer's.
		Ctx: context.WithoutCancel(baseCtx), Session: c.Session, Thread: c.Thread, RequestID: c.RequestID, Store: c.Store,
		PrefixAsk: c.PrefixAsk, ModelName: c.ModelName, SelfRates: c.SelfRates, RatesFor: c.RatesFor,
		CtxWindow: c.CtxWindow, CacheAware: c.CacheAware,
		// At the ping the stash holds THIS request's forwarded body, so every message in the snapshot
		// is inside the cached prefix. The stale-prefix guard then checks the deepest candidate.
		MaxCachedIdx: len(req.Input) - 1,
	}
	if len(c.Restored) > 0 {
		cc.Restored = make(map[string]string, len(c.Restored))
		for k, v := range c.Restored {
			cc.Restored[k] = v
		}
	}
	input := append([]bschemas.ChatMessage(nil), req.Input...)
	raw := input
	if c.RawInput != nil {
		raw = append([]bschemas.ChatMessage(nil), c.RawInput...)
		cc.RawInput = raw
	}
	cand := &sweepPingCandidate{e: e, ctx: cc, input: input, raw: raw, registeredAt: time.Now()}
	return cand
}

// mayHaveCandidate is the cheap test registerPing runs before it copies a conversation: is there any
// tool output of at least the floor in BYTES? Token counts never exceed byte counts, so a conversation
// that fails this holds no candidate and a registration would only pin memory.
func (e *ExtractSweep) mayHaveCandidate(msgs []bschemas.ChatMessage) bool {
	for i := range msgs {
		if msgs[i].Role != bschemas.ChatMessageRoleTool {
			continue
		}
		if len(schema.MessageText(msgs[i])) >= e.minTokens {
			return true
		}
	}
	return false
}

func pruneSweepPingLocked(now time.Time) {
	for k, cand := range sweepPingCand {
		if now.Sub(cand.registeredAt) > maxSweepPingAge {
			delete(sweepPingCand, k)
		}
	}
}

// clearSweepPing drops a thread's registration. Called from ClearKeepAliveCandidate, which the keeper
// already calls on every path that stops tracking a thread.
func clearSweepPing(threadKey string) {
	sweepPingMu.Lock()
	delete(sweepPingCand, threadKey)
	sweepPingMu.Unlock()
}

// clearStaleSweepPing drops a registration made before requestStartedAt: one left by an EARLIER
// request. See ClearStaleKeepAliveCandidate for why this is a timestamp test.
func clearStaleSweepPing(threadKey string, requestStartedAt time.Time) {
	sweepPingMu.Lock()
	if cand, ok := sweepPingCand[threadKey]; ok && cand.registeredAt.Before(requestStartedAt) {
		delete(sweepPingCand, threadKey)
	}
	sweepPingMu.Unlock()
}

// sweepModelDeclines is point 11 (#422): on a model that keeps only the LAST turn's thinking, the
// question (a user message that is not a tool result) strips every earlier thinking block from the
// cached prefix, and the provider rewrites the cache from the first assistant turn at the write rate.
// Haiku 4.5 and the older Sonnet and Opus models are in the registry's list; the question is skipped
// only when the conversation actually carries a thinking block before its last message, because that
// is the case that was measured to break the cache. A model the registry does not name is "keeps all"
// and is never skipped on a guess.
//
// The rule is the shared one (askStripsThinkingShipped, ask_role.go), the same check the summarizer
// applies, so the two cannot disagree about which models the question breaks.
func sweepModelDeclines(modelID string, msgs []bschemas.ChatMessage) bool {
	return askStripsThinkingShipped(modelID, msgs)
}

// SweepPingSubstitute reports whether a thread has a sweep question the keep-alive may send instead
// of a bare ping, and a dispatch to send it. threadKey is thread.Key(session, thread).
//
// ok=false means send the ordinary ping; reason says why. dispatch BLOCKS for the whole call and the
// keeper runs it off its own goroutine, as it does for any ping.
func SweepPingSubstitute(threadKey string) (dispatch func(timeout time.Duration, wait SweepPingWait) SweepPingResult,
	info SweepPingInfo, reason SweepPingReason, ok bool) {

	sweepPingMu.Lock()
	cand := sweepPingCand[threadKey]
	sweepPingMu.Unlock()
	if cand != nil && cand.warmOnly {
		cand = nil // the warm question's own copy: a ping never asks from it
	}
	// FAIL OPEN. This runs on the keeper's own goroutine, which no pipeline recover covers, and it now
	// carries candidate collection, the co-reference index and the hold. A panic must leave the ping a
	// plain ping and the process up. The conversation is marked asked, so the next ping is plain too.
	defer func() {
		if r := recover(); r != nil {
			notePingPanic("collect", threadKey, r)
			if cand != nil {
				cand.asked.Store(true)
			}
			dispatch, info, reason, ok = nil, SweepPingInfo{}, SweepReasonPanic, false
		}
	}()
	if cand == nil {
		sweepPingNoCandidate.Add(1)
		return nil, SweepPingInfo{}, SweepReasonNoCandidate, false
	}
	// SWEEP V3: with selector rule there is no model call at all, so the ping stays a plain ping.
	if cand.e.v3 && cand.e.selector == selectorRule {
		noteV3Refuse("ping_refused_rule")
		return nil, SweepPingInfo{}, SweepReasonV3Rule, false
	}
	if cand.asked.Load() {
		sweepPingAlreadyAsked.Add(1)
		return nil, SweepPingInfo{}, SweepReasonAlreadyAsked, false
	}
	// THE COLLECTION SLOT IS TAKEN BEFORE THE WORK: a non-blocking send, not a look. Collection hashes
	// every output and runs the co-reference index over a whole conversation, and the keeper starts one
	// goroutine per due thread, so a look-then-take check lets all N through. The slot is held for the
	// collection only and released on EVERY exit of this function (a decline, an error, a panic, or the
	// hand-off to the dispatch closure), because the keeper may refuse after this returns ok (the cost
	// ceiling) and never call dispatch: a slot held across that gap would leak. The model call takes its
	// own slot in ask.
	select {
	case sweepSlots <- struct{}{}:
	default:
		sweepPingConcurrency.Add(1)
		return nil, SweepPingInfo{}, SweepReasonConcurrencyFull, false
	}
	defer func() { <-sweepSlots }()
	c := cand.ctx
	if sweepModelDeclines(c.ModelName, cand.input) {
		sweepPingModelDeclined.Add(1)
		logging.From(c.Ctx).Debug("cg.sweep.model_declined", "session", c.Session, "thread", c.Thread,
			"model", c.ModelName, "gate", "sweep_model_declined")
		return nil, SweepPingInfo{}, SweepReasonModelDeclined, false
	}
	rep := &components.Report{Component: "extract_llm_sweep", Kind: "offload"}
	cands := cand.collect(rep)
	if len(cands) == 0 {
		// The collection's gates say WHY nothing was offered (sweep_keep_still_held, below_output_floor,
		// ...), and no question will carry them out.
		bumpSweepPingGates(rep.Gates)
		sweepPingNoInventory.Add(1)
		return nil, SweepPingInfo{}, SweepReasonNoInventory, false
	}
	if len(cands) < cand.e.minInventory {
		sweepPingNoInventory.Add(1)
		return nil, SweepPingInfo{}, SweepReasonBelowMin, false
	}
	info = SweepPingInfo{Model: c.ModelName, Offered: len(cands), Batches: plannedAskBatches(len(cands))}
	return func(timeout time.Duration, wait SweepPingWait) (res SweepPingResult) {
		// The same recover for the ask itself: the asker, the verdict checks, buildHeld and the Store
		// all run here. cand.asked was set before the call and stays set.
		defer func() {
			if r := recover(); r != nil {
				notePingPanic("ask", threadKey, r)
				res = SweepPingResult{Reason: SweepReasonPanic}
			}
		}()
		return cand.ask(cands, rep, timeout, wait)
	}, info, SweepReasonNone, true
}

// collectInFlight and collectPeak count how many candidate collections run at once and the most that
// ever did, so a test can check the slot really bounds them. Two atomic adds per collection.
var collectInFlight, collectPeak atomic.Int64

func noteCollect() {
	n := collectInFlight.Add(1)
	for {
		p := collectPeak.Load()
		if n <= p || collectPeak.CompareAndSwap(p, n) {
			return
		}
	}
}

func collectDone() { collectInFlight.Add(-1) }

// notePingPanic counts and logs a recovered panic.
func notePingPanic(where, threadKey string, r any) {
	sweepPingPanics.Add(1)
	slog.Error("cg.sweep.ping_panic: recovered; the ping stays a plain ping", "where", where,
		"thread", threadKey, "panic", fmt.Sprint(r), "gate", "sweep_ping_panic")
}

// collect finds the candidates for the question: the same rules as the in-request loop, on the
// snapshot. The largest 12 x max_ask_batches, by the same cap; askInBatches splits them into batches.
func (cand *sweepPingCandidate) collect(rep *components.Report) []sweepCand {
	noteCollect()
	defer collectDone()
	e, c := cand.e, cand.ctx
	req := &bschemas.BifrostChatRequest{Input: cand.input}
	var cands []sweepCand
	var fe *fileEvidence
	if cand.warm {
		fe = newFileEvidence(req)
	}
	// Sweep v3: the judge is not asked about a protected output, nor (hybrid) about one a rule decided.
	var v3p v3Plan
	if e.v3 {
		v3p = e.v3Plan(c, req)
	}
	for _, i := range toolIndices(req) {
		msg := &req.Input[i]
		if !schema.Rewritable(*msg) {
			rep.Gate("non_text_blocks")
			continue
		}
		content := schema.MessageText(*msg)
		if content == "" || carriesRealMarker(c, content) {
			rep.Gate("empty_or_marker_present")
			continue
		}
		if v3p.protected[i] {
			rep.Gate("sweep_v3_protected")
			continue
		}
		if e.selector == selectorHybrid && v3p.ruleIdx[i] {
			rep.Gate("sweep_v3_rule_decided")
			continue
		}
		id := extract.ContentKey(content)
		if isKeptVerbatim(c, id) {
			rep.Gate(GateKeptVerbatim)
			continue
		}
		// A drop already applied to these bytes is replayed by the request path, and the output is then
		// a marker in this snapshot. A record here means a drop made after the snapshot was taken.
		// (The sweep's own namespace; only extract_llm writes cg:res: now.)
		if _, hit := getDrop(c.Store, thread.Key(c.Session, c.Thread), id); hit {
			continue
		}
		// A lookup that missed: the result cache's hit rate is hits over all lookups, and this
		// component records both sides (the replay in Offload records the hits).
		metrics.RecordExtractionCacheLookup(rep.Component, false)
		if cand.minAge > 0 && laterModelTurns(req, i) < cand.minAge {
			rep.Gate("sweep_warm_too_new")
			continue
		}
		cd, ok := e.admit(c, rep, req, i, content, id)
		if !ok {
			continue
		}
		if cand.warm {
			cd.extra = fe.clause(i)
		}
		cands = append(cands, cd)
	}
	if max := e.askCandidateLimit(); len(cands) > max {
		sort.SliceStable(cands, func(a, b int) bool {
			return schema.TextTokens(cands[a].content) > schema.TextTokens(cands[b].content)
		})
		rep.GateN("sweep_over_ask_cap", len(cands)-max)
		// The same candidates feed the batching ledger, so sweep_batch_over_cap counts EVERY candidate left
		// unasked by any limit: max_ask_batches here, or the keeper's cost ceiling in askInBatches.
		sweepOverAskCapBatch.Add(int64(len(cands) - max))
		cands = cands[:max]
	}
	rep.EventN("sweep_offered", len(cands))
	return cands
}

// ask sends the question and holds the answer.
func (cand *sweepPingCandidate) ask(cands []sweepCand, collected *components.Report, timeout time.Duration, wait SweepPingWait) SweepPingResult {
	select {
	case sweepSlots <- struct{}{}:
		defer func() { <-sweepSlots }()
	default:
		sweepPingConcurrency.Add(1) // sweep_concurrency_full, not sweep_ask_failed
		return SweepPingResult{Reason: SweepReasonConcurrencyFull}
	}
	if !cand.asked.CompareAndSwap(false, true) {
		return SweepPingResult{Reason: SweepReasonAlreadyAsked}
	}
	e := cand.e
	c := *cand.ctx
	key := thread.Key(c.Session, c.Thread)
	// TWO DEADLINES MEET HERE. The keeper passes CacheAwareSummarizerCallTimeout() (300 s by default) as
	// the OUTER bound for the whole sweep, which can be several questions (extract_sweep_batch.go);
	// adjudicateWith bounds EACH model call by llmCallTimeout (the in-request extract bound, 90 s). So one
	// slow question ends at llmCallTimeout and counts as a failed batch, but k slow ones could add up past
	// the outer bound: askInBatches therefore stops before starting a batch once this context has ended,
	// and a later batch never starts after the deadline. Fail open either way; the ordinary ping goes out.
	// If either constant moves, check the other.
	if timeout <= 0 {
		timeout = llmCallTimeout
	}
	ctx, cancel := context.WithTimeout(c.Ctx, timeout)
	defer cancel()
	// A DETACHED sink: this call belongs to no request. A chained one would double-charge the request
	// whose context this inherited. Same as the summarizer's keep-alive substitute.
	ctx, sink := cheapmodel.WithDetachedSink(ctx)
	// The keeper books the question at a ping on the ping row (accrec.KeepAliveEntries). A host that meters its
	// dispatcher skips its own booking of a marked call (rossoctl/cortex#2199). The mark is set before the call:
	// if the question does not replace the ping, no ping row books it (#1590). The warm question has no keeper
	// ping row, so it stays unmarked.
	if !cand.warm {
		ctx = components.WithBilledElsewhere(ctx)
	}
	c.Ctx = ctx
	req := &bschemas.BifrostChatRequest{Input: cand.input}
	// THE QUESTIONS, in sequence, over the same cached prefix, under the one slot and claim this function and
	// its caller already hold (extract_sweep_batch.go). A list of 12 or fewer is one question, as before.
	// The warm path (#491) asks through this SAME function: only the label and the counters differ.
	opt := askOpts{trigger: "ping", gateReason: "asked at the keep-alive ping, in place of the ping",
		lastTurnRead: wait.LastTurnRead}
	if cand.warm {
		opt = askOpts{trigger: "warm", gateReason: "asked after a warm request was forwarded (#491)",
			lastTurnRead: wait.LastTurnRead}
	}
	br := e.askInBatches(req, &c, cands, opt, wait.MaxBatches)
	ms := br.ms
	gates, events := map[string]int{}, map[string]int{}
	for k, v := range collected.Gates {
		gates[k] += v
	}
	for k, v := range collected.Events {
		events[k] += v
	}
	for k, v := range br.gates {
		gates[k] += v
	}
	for k, v := range br.events {
		events[k] += v
	}
	if cand.warm {
		bumpSweepWarmGates(gates)
		bumpSweepWarmGates(events)
	} else {
		bumpSweepPingGates(gates)
		bumpSweepPingGates(events)
	}

	in, out := br.prompt, br.completion
	res := SweepPingResult{Model: sink.Model(), FreshInput: int(in), Output: int(out),
		CacheWrite: int(br.cacheWrite), CacheRead: int(br.cacheRead),
		// br.cacheWrite1h, not sink.CacheWrite1h(): the sink's own running total still includes a
		// panicked batch's 1-hour write, which askOneBatch already reported straight to the host
		// callback — reading it here too would double-count that write (#1590 review finding).
		CacheWrite1h: int(br.cacheWrite1h), Header: sink.Header(), Offered: len(cands), Gates: gates, Events: events}
	if res.Model == "" {
		res.Model = c.ModelName
	}
	// The provider touched the prefix if it read or wrote any of it. That refreshed the TTL, which is
	// all a ping is for, so the keeper counts this as the ping.
	res.Substituted = res.CacheRead > 0 || res.CacheWrite > 0
	// GAP 1 and GAP 2 (#1590). The ctx carries WithBilledElsewhere for a non-warm question (set above),
	// so a host that meters its dispatcher already skipped booking this call, trusting some library
	// record to book it instead. Two paths end up booking it nowhere:
	//   - GAP 1: the call was priced but never touched the cache. askSweep (keepalive/substitute.go)
	//     then discards this result and sends a plain ping, so no ping row ever claims it either.
	//   - GAP 2: a panic below (buildHeld, the Store put) stops this function from ever returning to
	//     the keeper, so the ping row never gets the chance to claim it, and deferBilling never runs.
	// usage is what the completed batch loop actually spent, fixed now so a later panic cannot lose it.
	// reported is set the moment either path above is reported. completedNormally is set just before
	// each successful return, once deferBilling has already run for it (the ordinary case: a ping row
	// or the library's own deferred-usage ledger ends up the record). The deferred report below fires
	// only when neither of those already covers this call.
	usage := components.PrefixUsage{CacheRead: res.CacheRead, CacheWrite: res.CacheWrite,
		CacheWrite1h: res.CacheWrite1h, Fresh: res.FreshInput, Output: res.Output}
	reported, completedNormally := false, false
	// A PANIC after the batch loop (buildHeld, the Store put) returns no result to the keeper, so no ping row
	// books the question, and deferBilling below never runs. The question's tokens are still in the sink:
	// write them to the deferred record as a call that no other record books (not billed elsewhere), so a
	// host that books from Report.Calls (and its record hook) still books the question once (#2600). A host
	// with a BilledElsewhereCallback also gets the callback below; that callback is deprecated, and such a
	// host does not book from the deferred record.
	defer func() {
		if !completedNormally {
			cand.deferBilling(sink, ms, false)
		}
	}()
	if !cand.warm {
		defer func() {
			if completedNormally || reported {
				return
			}
			if usage.Fresh > 0 || usage.Output > 0 || usage.CacheRead > 0 || usage.CacheWrite > 0 {
				components.ReportBilledElsewhereUnbooked(ctx, usage)
			}
		}()
	}
	if res.Substituted {
		// Only when real usage was incurred: see Ctx's own comment.
		res.Ctx = ctx
	}
	if res.Substituted || in > 0 || out > 0 || br.panicked > 0 {
		if cand.warm {
			sweepWarmAsked.Add(1)
		} else {
			sweepPingAsked.Add(1)
			if !res.Substituted && (in > 0 || out > 0) {
				components.ReportBilledElsewhereUnbooked(ctx, usage)
				reported = true
			}
		}
	} else {
		// Nothing left the process (no stashed prefix, a stale one): not an ask. Allow the next ping
		// to try again.
		//
		// A PANIC IS NOT THIS CASE. A batch can panic after its model call returned and was paid for; the
		// recover zeroes that batch's result, so the sums read zero. Releasing the latch then would pay for
		// the same question on every ping while the panic repeats. A panicked batch keeps the thread marked
		// asked, so the next ping is plain.
		cand.asked.Store(false)
	}
	if br.answered == 0 {
		if cand.warm {
			sweepWarmFailed.Add(1)
		} else {
			sweepPingFailed.Add(1)
		}
		cand.deferBilling(sink, ms, res.Substituted)
		completedNormally = true
		logging.From(c.Ctx).Debug("cg.sweep.ping_no_answer", "session", c.Session, "thread", c.Thread,
			"gates", br.gateList)
		return res
	}
	// Only the batches that ANSWERED are held. The outputs of a failed batch were never judged, so they are
	// left out of the held answer (unasked, not "kept") and the next question may offer them again.
	cands, drop := br.judged, br.drop
	h, unholdable := buildHeld(key, c.ModelName, cand.raw, cands, drop, time.Now().UnixMilli(), wait, br.costUSD)
	if unholdable > 0 {
		sweepPingHoldNoToolID.Add(int64(unholdable))
	}
	if len(h.Outputs) > 0 {
		if cand.warm {
			// THE WARM ANSWER NEVER REACHES THE STORE (#491, the owner's rule): it waits in process
			// memory for the thread's next warm request. A restart loses it, which fails open.
			warmHold(key, h)
			sweepWarmHeld.Add(1)
		} else {
			putHeld(c.Store, h)
			sweepPingHeld.Add(1)
		}
		res.Held = true
	}
	res.Proposed, res.ProposedTokens = h.proposed()
	cand.deferBilling(sink, ms, res.Substituted)
	completedNormally = true
	logging.From(c.Ctx).Info("cg.sweep.held", "session", c.Session, "thread", c.Thread,
		"offered", res.Offered, "judged", len(cands), "proposed", res.Proposed, "proposed_tokens", res.ProposedTokens,
		"cache_read", res.CacheRead, "cache_write", res.CacheWrite, "output", res.Output,
		"waiting_for", wait.WaitingFor, "wait_tool", wait.WaitTool, "held", res.Held)
	return res
}

// deferBilling books the call the way the summarizer's substitute does (#455). When the call stood in
// for the ping, the keeper books its cost on the ping row and only a detail row is deferred to the
// next real request, so extraction_calls lists it without cg_llm_cost_usd counting it a second time.
// When it did not (the keeper sends an ordinary ping), the call's own usage is deferred whole, or it
// would be booked nowhere.
func (cand *sweepPingCandidate) deferBilling(sink *cheapmodel.Sink, ms float64, substituted bool) {
	c := cand.ctx
	if cand.warm {
		// No ping row stands in for this call, so its whole usage goes onto the next real request.
		deferUsage(originOf(c), c.Store, c.Session, "extract_llm_sweep", "prefix_ask", "warm_question", ms, sink)
		return
	}
	if substituted {
		deferDetailOnly(originOf(c), c.Store, c.Session, "extract_llm_sweep", "prefix_ask", "keepalive_substitute_billed", ms, sink)
		return
	}
	deferUsage(originOf(c), c.Store, c.Session, "extract_llm_sweep", "prefix_ask", "keepalive_ping", ms, sink)
}

// carriesRealMarker is the ONE rule for "this output already carries one of our markers", used by the
// ping's candidate scan and by the cold apply, so an output offered at the ping is applied later.
// It reports whether content holds a marker one of our components made: a summary
// sentinel, or a `<<cg:HASH>>` whose HASH is in the store. Text that merely QUOTES marker syntax,
// such as a grep of this repo's own source, is not one, and skipping it would take a tool output
// out of the sweep for nothing (#721, the same fault #705 fixed in the summarizer).
func carriesRealMarker(c *components.Ctx, content string) bool {
	if !expand.HasPlaceholder(content) {
		return false
	}
	if strings.Contains(content, expand.SummaryMarker) {
		return true
	}
	if c.Store == nil {
		return true // cannot tell, so keep the old, safe answer
	}
	for _, id := range expand.ParseMarkers(content) {
		if _, ok := c.Store.Get(id); ok {
			return true
		}
	}
	return false
}
