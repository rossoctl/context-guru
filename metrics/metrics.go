// Package metrics turns component/run reports into telemetry. It provides
// concrete components.Emitter implementations; the pipeline depends only on the
// Emitter interface, so this package imports components and not vice versa.
//
// v1 ships: Nop (in components), Slog (structured logs, context_engineering.*
// keys), and Aggregator (in-process rollups behind /stats). An OTel-SDK
// emitter and honest-metrics extras (bounce-adjusted savings, waste signals)
// land in P5. Each host surfaces these natively (proxy -> bifrost Prometheus/
// OTel + /metrics; sidecar plugin -> StatsSource).
package metrics

import (
	"log/slog"
	"sort"
	"sync"

	"github.com/rossoctl/context-guru/components"
)

// Tee fans a report out to several emitters.
type Tee []components.Emitter

func (t Tee) Component(r components.Report) {
	for _, e := range t {
		e.Component(r)
	}
}
func (t Tee) Run(r components.RunReport) {
	for _, e := range t {
		e.Run(r)
	}
}

// FilterAct / FilterMiss forward cmdfilter's ledger to whichever tee'd emitters
// record it (so a Tee still satisfies components.FilterStatsSink).
func (t Tee) FilterAct(family, filter, contentKey string, saved int) {
	for _, e := range t {
		if s, ok := e.(components.FilterStatsSink); ok {
			s.FilterAct(family, filter, contentKey, saved)
		}
	}
}

func (t Tee) FilterMiss(selector string) {
	for _, e := range t {
		if s, ok := e.(components.FilterStatsSink); ok {
			s.FilterMiss(selector)
		}
	}
}

// KeepAlivePing forwards to whichever tee'd emitters implement components.KeepAliveEmitter.
// Mirrors FilterAct/FilterMiss's optional-capability forwarding above: not every Emitter
// cares about keep-alive specifically, so Tee itself satisfies KeepAliveEmitter only in the
// sense of relaying to the members that do.
func (t Tee) KeepAlivePing(r components.KeepAliveReport) {
	for _, e := range t {
		if ka, ok := e.(components.KeepAliveEmitter); ok {
			ka.KeepAlivePing(r)
		}
	}
}

// KeepAliveRefused forwards to whichever tee'd emitters implement components.KeepAliveRefusalEmitter, as
// KeepAlivePing does for pings.
func (t Tee) KeepAliveRefused(r components.KeepAliveReport) {
	for _, e := range t {
		if ka, ok := e.(components.KeepAliveRefusalEmitter); ok {
			ka.KeepAliveRefused(r)
		}
	}
}

// Slog logs each component and run with context_engineering.* keys.
//
// At DEBUG, not INFO. These are per-component records — several per request — so at
// INFO they buried the one line per request that describes the request, which is that
// level's whole job. The proxy no longer wires this emitter at all: apply logs the same
// decisions with the tenant, the session and the gate histogram attached (see
// apply.logDecisions). It stays exported for a library host that wants this vocabulary.
type Slog struct{ L *slog.Logger }

func (s Slog) logger() *slog.Logger {
	if s.L != nil {
		return s.L
	}
	return slog.Default()
}

func (s Slog) Component(r components.Report) {
	s.logger().Debug("context_engineering.component",
		"context_engineering.component", r.Component,
		"context_engineering.kind", r.Kind,
		"context_engineering.tokens.before", r.TokensBefore,
		"context_engineering.tokens.after", r.TokensAfter,
		"context_engineering.tokens.saved", r.Saved(),
		"context_engineering.reverted", r.Reverted,
		"context_engineering.discarded_changes", r.Discarded,
		"context_engineering.duration_ms", r.DurationMs,
	)
}

func (s Slog) Run(r components.RunReport) {
	s.logger().Debug("context_engineering.run",
		"context_engineering.session", r.Session,
		"context_engineering.tokens.before", r.TokensBefore,
		"context_engineering.tokens.after", r.TokensAfter,
		"context_engineering.tokens.saved", r.Saved(),
		"context_engineering.duration_ms", r.DurationMs,
	)
}

// Aggregator keeps process-wide and per-component rollups for /stats. Savings
// are token-weighted (SUM saved / SUM before), the honest aggregate — not a
// mean of per-request percentages (rtk's lesson).
type Aggregator struct {
	mu       sync.Mutex
	requests int64
	before   int64
	after    int64
	wasted   int64 // tokens re-served via expand (offloaded then needed back)
	bounces  int64
	perComp  map[string]*compStat
	// End-to-end latency accounting (W7). addedMs is the wall time context-guru itself
	// adds per request (normalize + pipeline + writeback); upstreamMs is the provider
	// round-trip (incl. the expand loop). Split by bypass so a run can compare the
	// with-CG path against a transparent (x-context-guru-bypass) baseline.
	addedMs       float64
	addedSamples  int64
	upstreamMs    float64
	upstreamMsByp float64 // upstream latency on bypassed (baseline) requests
	upstreamN     int64
	upstreamNByp  int64
	// SSE time-to-first-byte accounting: how long after the upstream call started the
	// client got its first response byte, split by whether we had to buffer the whole
	// stream to inspect it for an expand call. Buffering is the only thing that stops a
	// stream being a stream, so counting it makes that cost visible instead of inferred
	// (it used to be unconditional and unmeasured — issue #26).
	sseTTFBMs         float64
	sseTTFBMsBuf      float64
	sseStreamed       int64
	sseBuffered       int64
	sseExpandLate     int64
	sseAdjudicateLate int64
	// Mode dimension (#31). Enforced requests are counted per mode; observe-mode results
	// are kept in PHYSICALLY separate fields with their own serialized names, so no query
	// over the enforced rollups can accidentally include a hypothetical.
	mode            components.Mode // the configured mode, for the /stats banner
	syncRequests    int64
	potentialRuns   int64
	potentialBefore int64
	potentialAfter  int64
	potentialMs     float64
	potentialComp   map[string]*compStat
	// cmdfilter's per-family / per-filter ledger, plus the selector-miss ledger that
	// makes the next filter to write data instead of guesswork.
	filterFam  map[string]*filterStat
	filterName map[string]*filterStat
	filterMiss map[string]int64
	// Provider-billed usage, summed from response bodies (W8). These are the tiers
	// that actually cost money — on a prompt-caching backend a cache write bills
	// ~11.5x a read, so content-token savings alone cannot express the economics.
	freshInput int64
	cacheRead  int64
	cacheWrite int64
	outputTok  int64
	// attempted is the tokens compaction was ALLOWED to touch (the uncached tail
	// when cache-aware); frozen is what cache safety made us leave alone. Together
	// they give /stats an honest denominator and the cost of its own safety.
	attempted int64
	frozen    int64
}

// filterStat is one cmdfilter family's or filter's ledger. SavedUnique dedups by
// content key exactly as compStat does — the agent re-sends history verbatim every
// turn, so the cumulative figure double-counts the same compaction.
type filterStat struct {
	Acts        int64 `json:"acts"`
	Saved       int64 `json:"saved_tokens"`
	SavedUnique int64 `json:"saved_tokens_unique"`

	seenKeys map[string]struct{} // content keys already counted (not serialized)
}

// maxMissKeys bounds the selector-miss ledger; output shapes are unbounded in
// principle. Once full we only keep counting selectors already tracked.
// ponytail: fixed cap, no eviction — first-seen wins. Swap for a count-min sketch if
// the ledger ever gets dominated by whatever arrived first.
const maxMissKeys = 200

// FilterAct implements components.FilterStatsSink: one applied cmdfilter filter.
func (a *Aggregator) FilterAct(family, filter, contentKey string, saved int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.filterFam == nil {
		a.filterFam, a.filterName = map[string]*filterStat{}, map[string]*filterStat{}
	}
	bump(a.filterFam, family, contentKey, saved)
	bump(a.filterName, filter, contentKey, saved)
}

func bump(m map[string]*filterStat, key, contentKey string, saved int) {
	fs := m[key]
	if fs == nil {
		fs = &filterStat{seenKeys: map[string]struct{}{}}
		m[key] = fs
	}
	fs.Acts++
	fs.Saved += int64(saved)
	if _, seen := fs.seenKeys[contentKey]; !seen {
		fs.seenKeys[contentKey] = struct{}{}
		fs.SavedUnique += int64(saved)
	}
}

// FilterMiss implements components.FilterStatsSink: a selector that matched nothing.
func (a *Aggregator) FilterMiss(selector string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.filterMiss == nil {
		a.filterMiss = map[string]int64{}
	}
	if _, known := a.filterMiss[selector]; !known && len(a.filterMiss) >= maxMissKeys {
		return
	}
	a.filterMiss[selector]++
}

// SetMode records the configured operating mode so /stats can label itself — the
// observe-mode banner has to be unmistakable, and a consumer needs to know from the
// payload alone whether the numbers were enforced.
func (a *Aggregator) SetMode(m components.Mode) {
	a.mu.Lock()
	a.mode = m
	a.mu.Unlock()
}

type compStat struct {
	Runs  int64 `json:"runs"`
	Acted int64 `json:"acted"` // runs that actually saved tokens
	// ActedFresh and ActedReplay partition Acted by whether the saving cost anything (#176).
	//
	// `acted` alone cannot answer the only question an operator asks about an expensive
	// component — "is it still spending?" — because a frozen decision replayed on every
	// subsequent turn saves tokens for free and lands in the same counter as the call that
	// derived it. MEASURED (iteration 023, arm B): `acted: 239` beside `reapplied_same_session:
	// 2,291` on a component whose own debug record showed no candidate surviving its gates on
	// any of 374 requests. The reading taken from `acted` was "this component made 239 paid
	// extractions"; the truth was zero.
	//
	// A run is ActedReplay when it saved tokens, made NO model call, and replayed at least one
	// frozen decision — free work. Everything else that saved tokens is ActedFresh, which is
	// therefore also what every deterministic component reports (it does fresh work every time
	// it runs, it just does not pay a model for it).
	ActedFresh  int64 `json:"acted_fresh"`
	ActedReplay int64 `json:"acted_replay"`
	Mutated     int64 `json:"mutated"` // runs that changed the request at all (may save 0 content tokens, e.g. cacheinject)
	Reverted    int64 `json:"reverted"`
	Saved       int64 `json:"saved_tokens"`        // CUMULATIVE: summed every turn the compaction re-appears
	SavedUnique int64 `json:"saved_tokens_unique"` // UNIQUE: each distinct compaction counted once (deduped by content key)
	// OvercountRatio = Saved / SavedUnique — how many times, on average, each distinct
	// compaction was re-counted (the agent re-sends history verbatim every turn). ~1.0
	// is honest; large values mean the cumulative figure is inflated by re-sends.
	OvercountRatio float64 `json:"overcount_ratio"`
	DurationMs     float64 `json:"duration_ms"` // cumulative wall time this component spent (its own latency cost on the hot path)
	// Discarded counts changes this component made that the WRITEBACK layer then threw
	// away (bifrost could not round-trip the message, so splicing would have dropped
	// provider fields). Nonzero means the component ran, mutated, and had no effect on
	// the wire — which for two whole benchmark studies looked exactly like a working
	// Reformat (issue #32).
	Discarded int64 `json:"discarded_changes"`
	// Gates is the rejection histogram: gate name -> candidates declined by it, summed
	// over every run. It is what turns "acted: 0" into a diagnosis — whether the
	// component saw no candidates, or saw them and a specific guard refused.
	// Verdict is the one-word reading of the three counters above, because two of them read
	// as a contradiction to anyone who has not read the source. A component can MUTATE a
	// request without SAVING a content token — cacheinject adds cache_control, toolschema rewrites annotations — and for
	// those `acted: 0` beside `mutated: 755` has been read as a broken component and filed
	// as a bug twice, most recently against a mechanism that was working exactly as
	// designed. So the rollup states the reading rather than leaving it to be inferred:
	//
	//	acted    saved content tokens on at least one request
	//	moved    changed requests but removed no content tokens — by design for cache
	//	         components, whose value is which billing TIER a token lands in
	//	skipped  ran and never changed anything (see the passthrough list)
	//	idle     never ran
	Verdict string           `json:"verdict"`
	Gates   map[string]int64 `json:"gates,omitempty"`
	// Events is the counterpart histogram: things the component DID, as against candidates it
	// turned away. Separate because Gates is exported as `cg_component_gate_declines_total`, and a
	// success recorded there — a replay served, an output removed — made the series rise as the
	// component worked better. See components.Report.Events.
	Events   map[string]int64    `json:"events,omitempty"`
	seenKeys map[string]struct{} // content keys already counted toward SavedUnique (not serialized)
	// pending* hold the saving credited by this component's most recent fresh report,
	// so a discard follow-up can REVERSE it (see reverseDiscarded). Not serialized.
	pendingSaved   int64
	pendingUnique  int64
	pendingChanged int64 // messages that report changed, for a proportional reversal
}

// forSnapshot returns a copy of this rollup that is safe to hand outside the
// aggregator's lock: the derived ratio filled in, the working set dropped, and the gate
// histogram DEEP-copied.
//
// It exists as one method rather than inline in each snapshot loop because it previously
// was inline, in two loops, and only one of them copied Gates — so `/stats` handed out
// the live observe histogram and raced the observe worker pool writing into it. The
// enforced rollup was correct and the hypothetical one was not, which is the failure mode
// duplicated copy logic always produces: the second copy drifts from the first, silently.
func (cs compStat) forSnapshot() compStat {
	if cs.SavedUnique > 0 {
		cs.OvercountRatio = float64(cs.Saved) / float64(cs.SavedUnique)
	}
	cs.Verdict = cs.verdict()
	cs.seenKeys = nil // never serialize the working set
	if len(cs.Gates) > 0 {
		g := make(map[string]int64, len(cs.Gates))
		for k, v := range cs.Gates {
			g[k] = v
		}
		cs.Gates = g
	}
	// Deep-copied for the same reason Gates is, and in the same place: a shallow copy handed the
	// live map to /stats, which raced the observe worker pool writing into it. Two copies in two
	// loops is how the first one drifted, so both live here.
	if len(cs.Events) > 0 {
		ev := make(map[string]int64, len(cs.Events))
		for k, v := range cs.Events {
			ev[k] = v
		}
		cs.Events = ev
	}
	return cs
}

// act credits one run that saved tokens, and classifies it as FRESH work or a free REPLAY.
//
// One method called from both the enforced and the observe loop, rather than the same three
// lines written twice: the two loops in this file already drifted once over copying Gates, and
// the whole point of this counter is that a wrong reading of it is not visible in the output.
// A replay is a run that saved tokens without making a model call, off a decision the
// component had already frozen — see components.Report.Replays.
func (cs *compStat) act(r components.Report) {
	cs.Acted++
	if !madeBilledCall(r.Calls) && r.Replays > 0 {
		cs.ActedReplay++
		return
	}
	cs.ActedFresh++
}

// madeBilledCall says whether any call of a run billed something. A failed call that billed nothing
// (components.ModelCall.FailedUnbilled) did no work, so a run with only such calls can still be a replay.
func madeBilledCall(calls []components.ModelCall) bool {
	for _, c := range calls {
		if !c.FailedUnbilled() {
			return true
		}
	}
	return false
}

// verdict reads the counters. See compStat.Verdict for why this exists rather than leaving
// a consumer to compare acted against mutated.
func (cs compStat) verdict() string {
	switch {
	case cs.Runs == 0:
		return "idle"
	case cs.Acted > 0:
		return "acted"
	case cs.Mutated > 0:
		return "moved"
	default:
		return "skipped"
	}
}

// addGates merges one report's gate histogram into the rollup.
func (cs *compStat) addGates(g map[string]int) {
	if len(g) == 0 {
		return
	}
	if cs.Gates == nil {
		cs.Gates = make(map[string]int64, len(g))
	}
	for k, v := range g {
		cs.Gates[k] += int64(v)
	}
}

// addEvents merges one report's event histogram into the rollup. Deliberately a separate method
// rather than a second call to addGates with a different target: the two histograms answer opposite
// questions, and one function writing to whichever map it is handed is how they would come back
// together.
func (cs *compStat) addEvents(e map[string]int) {
	if len(e) == 0 {
		return
	}
	if cs.Events == nil {
		cs.Events = make(map[string]int64, len(e))
	}
	for k, v := range e {
		cs.Events[k] += int64(v)
	}
}

// NewAggregator returns an empty aggregator.
func NewAggregator() *Aggregator { return &Aggregator{perComp: map[string]*compStat{}} }

func (a *Aggregator) Component(r components.Report) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Observe mode is a HYPOTHETICAL: nothing was applied to any request. Its numbers live
	// in a physically separate map with its own vocabulary, so no aggregate over the
	// enforced rollups can reach them. Mixing them would silently inflate the product's
	// headline savings claim, which is why this is a correctness boundary rather than a
	// presentation choice (#31).
	if r.Mode == components.ModeObserve {
		a.observeComp(r)
		return
	}
	cs := a.perComp[r.Component]
	if cs == nil {
		cs = &compStat{}
		a.perComp[r.Component] = cs
	}
	// A Discarded report is a follow-up from the writeback layer attributing thrown-away
	// changes to the component that made them — not a fresh run. Count it and stop, or
	// Runs would double per request.
	if r.Discarded > 0 {
		cs.Discarded += int64(r.Discarded)
		a.reverseDiscarded(cs, int64(r.Discarded))
		return
	}
	cs.Runs++
	cs.addGates(r.Gates)
	cs.addEvents(r.Events)
	cs.Saved += int64(r.Saved())
	cs.pendingSaved, cs.pendingChanged = int64(r.Saved()), int64(len(r.ChangedIdx))
	uniqueBefore := cs.SavedUnique
	cs.DurationMs += r.DurationMs // per-component latency cost on the hot path
	// Unique savings: dedup by the content-derived CacheKeys so the same compaction,
	// re-sent verbatim on later turns, is not re-counted. Attribute this run's saved
	// tokens proportionally to how many of its keys are NEW. Components that stash no
	// key (rare) fall back to counting the run as unique.
	if saved := int64(r.Saved()); saved > 0 && !r.Reverted && !r.Skipped {
		if len(r.CacheKeys) == 0 {
			cs.SavedUnique += saved
		} else {
			if cs.seenKeys == nil {
				cs.seenKeys = map[string]struct{}{}
			}
			newKeys := 0
			for _, k := range r.CacheKeys {
				if _, seen := cs.seenKeys[k]; !seen {
					cs.seenKeys[k] = struct{}{}
					newKeys++
				}
			}
			if newKeys > 0 {
				cs.SavedUnique += saved * int64(newKeys) / int64(len(r.CacheKeys))
			}
		}
	}
	cs.pendingUnique = cs.SavedUnique - uniqueBefore
	if r.Reverted {
		cs.Reverted++
	}
	if !r.Reverted && !r.Skipped {
		cs.Mutated++ // did something, even if it saved no content tokens
	}
	if r.Saved() > 0 && !r.Reverted && !r.Skipped {
		cs.act(r)
	}
}

// observeComp accumulates one observe-mode component report into the hypothetical
// namespace. Caller holds the lock.
// reverseDiscarded un-credits the saving of a change the WRITEBACK layer threw away.
// The discard is only known after the component has already reported, so the fresh
// report's saving is on the books by now; without this, a component whose rewrite never
// reached the wire still published its tokens as saved (issue #32 — the Discarded
// counter was wired for visibility only, so the number it existed to question stayed
// uncorrected). The wire is byte-identical to the input in that case, so the honest
// figure is zero.
//
// n is the number of DISCARDED messages charged to this component; pendingChanged is how
// many it changed. Reverse proportionally when only some were discarded. The pending
// amounts are then zeroed, so several messages discarded in one request (RecordDiscards
// sums them into ONE report per component, but a second report cannot be ruled out)
// never subtract twice.
//
// ponytail: the reversal uses the component's LAST fresh report, because the discard
// report carries only a count. Under concurrent requests that can be a different
// request's report of the same size — the rollup is a sum, so the total stays honest.
// Carrying the discarded token count on the Report (components/) would make it exact.
func (a *Aggregator) reverseDiscarded(cs *compStat, n int64) {
	share := func(v int64) int64 {
		if cs.pendingChanged > n && n > 0 {
			return v * n / cs.pendingChanged
		}
		return v
	}
	saved, unique := share(cs.pendingSaved), share(cs.pendingUnique)
	cs.Saved -= saved
	cs.SavedUnique -= unique
	// The headline saving is before−after over run reports, and it counted this rewrite
	// too. Add the discarded tokens back to `after`: they are still on the wire.
	a.after += saved
	cs.pendingSaved, cs.pendingUnique, cs.pendingChanged = 0, 0, 0
}

func (a *Aggregator) observeComp(r components.Report) {
	if a.potentialComp == nil {
		a.potentialComp = map[string]*compStat{}
	}
	cs := a.potentialComp[r.Component]
	if cs == nil {
		cs = &compStat{}
		a.potentialComp[r.Component] = cs
	}
	cs.Runs++
	cs.addGates(r.Gates)
	cs.addEvents(r.Events)
	cs.Saved += int64(r.Saved())
	cs.DurationMs += r.DurationMs
	if saved := int64(r.Saved()); saved > 0 && !r.Reverted && !r.Skipped {
		if cs.seenKeys == nil {
			cs.seenKeys = map[string]struct{}{}
		}
		if len(r.CacheKeys) == 0 {
			cs.SavedUnique += saved
		} else {
			newKeys := 0
			for _, k := range r.CacheKeys {
				if _, seen := cs.seenKeys[k]; !seen {
					cs.seenKeys[k] = struct{}{}
					newKeys++
				}
			}
			if newKeys > 0 {
				cs.SavedUnique += saved * int64(newKeys) / int64(len(r.CacheKeys))
			}
		}
	}
	if r.Reverted {
		cs.Reverted++
	}
	if !r.Reverted && !r.Skipped {
		cs.Mutated++
	}
	if r.Saved() > 0 && !r.Reverted && !r.Skipped {
		cs.act(r)
	}
}

// RecordExpand notes that `tokens` of previously-offloaded content had to be
// re-served (the model called expand). This is the bounce signal: it means an
// offload was premature, so the honest savings figure subtracts it (lean-ctx's
// adjusted savings).
func (a *Aggregator) RecordExpand(tokens int) {
	a.mu.Lock()
	a.wasted += int64(tokens)
	a.bounces++
	a.mu.Unlock()
}

// RecordUsage adds one response's provider-billed token tiers. Called with what
// the provider reported; a response that reports nothing contributes nothing
// (never a zero-filled row that would read as "free").
func (a *Aggregator) RecordUsage(fresh, cacheRead, cacheWrite, output int64) {
	a.mu.Lock()
	a.freshInput += fresh
	a.cacheRead += cacheRead
	a.cacheWrite += cacheWrite
	a.outputTok += output
	a.mu.Unlock()
}

// RecordEligibility notes how many tokens this request's offloaders were allowed
// to touch, and how many cache-awareness froze — the numerator's honest
// denominator, and the cost of our own safety mechanism.
func (a *Aggregator) RecordEligibility(attempted, frozen int) {
	a.mu.Lock()
	a.attempted += int64(attempted)
	a.frozen += int64(frozen)
	a.mu.Unlock()
}

// RecordAddedLatency notes the wall time (ms) context-guru added to one request
// (normalize + pipeline + writeback). Only meaningful on the active path.
func (a *Aggregator) RecordAddedLatency(ms float64) {
	a.mu.Lock()
	a.addedMs += ms
	a.addedSamples++
	a.mu.Unlock()
}

// RecordUpstreamLatency notes one provider round-trip (ms), split by whether the
// request bypassed context-guru — so a run can compare with-CG vs baseline latency.
func (a *Aggregator) RecordUpstreamLatency(ms float64, bypassed bool) {
	a.mu.Lock()
	if bypassed {
		a.upstreamMsByp += ms
		a.upstreamNByp++
	} else {
		a.upstreamMs += ms
		a.upstreamN++
	}
	a.mu.Unlock()
}

// RecordSSE notes one streaming response: ms from issuing the upstream request to
// the first byte handed to the client, and whether the stream had to be fully
// buffered first (which turns TTFB into total-response time).
func (a *Aggregator) RecordSSE(ttfbMs float64, buffered bool) {
	a.mu.Lock()
	if buffered {
		a.sseTTFBMsBuf += ttfbMs
		a.sseBuffered++
	} else {
		a.sseTTFBMs += ttfbMs
		a.sseStreamed++
	}
	a.mu.Unlock()
}

// RecordSSEExpandAfterStream notes a response the bounded SSE peek streamed through that
// nevertheless named the expand tool — a call the continuation loop would have intercepted
// had the whole stream been buffered, so the client got the model's raw tool_use instead.
//
// This is the peek's price, and it is measured rather than argued: the peek trades away
// interception of an expand call that arrives after the response's first content block, in
// exchange for not delaying ~33% of responses by ~21 seconds. If this counter is a
// meaningful fraction of sse_streamed, the trade is wrong and the fix is the SSE splice
// described in inband/sse.go. It is an UPPER bound: a model that writes the tool's name
// in prose is counted too.
func (a *Aggregator) RecordSSEExpandAfterStream() {
	a.mu.Lock()
	a.sseExpandLate++
	a.mu.Unlock()
}

// RecordSSEAdjudicateAfterStream notes a response whose adjudication tool_use reached the
// client — the adjudication half of what RecordSSEExpandAfterStream used to count alone (#174).
// The split matters at the moment this pair is promoted to the alert candidate
// notExportedWhy names it as: "the peek leaked" must also say WHICH tool, because the two
// leaks read differently — an expand leak is the splice giving up on a turn it could have
// answered, an adjudicate leak is a co-called stray the loop deliberately deferred to the
// next request's repair.
func (a *Aggregator) RecordSSEAdjudicateAfterStream() {
	a.mu.Lock()
	a.sseAdjudicateLate++
	a.mu.Unlock()
}

func (a *Aggregator) Run(r components.RunReport) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Observe: hypothetical. Separate counters, separate JSON keys (potential_* /
	// projected_*), never added to requests/before/after.
	if r.Mode == components.ModeObserve {
		a.potentialRuns++
		a.potentialBefore += int64(r.TokensBefore)
		a.potentialAfter += int64(r.TokensAfter)
		a.potentialMs += r.DurationMs
		return
	}
	a.requests++
	a.before += int64(r.TokensBefore)
	a.after += int64(r.TokensAfter)
	a.syncRequests++
}

// Snapshot is the JSON served at /stats. It reports both gross savings and the
// honest, bounce-adjusted figure, plus quality signals naming components that
// never earned their place (rtk's top_passthrough idea).
type Snapshot struct {
	Requests      int64   `json:"requests"`
	TokensBefore  int64   `json:"tokens_before"`
	TokensAfter   int64   `json:"tokens_after"`
	SavedTokens   int64   `json:"saved_tokens"`
	SavingsPct    float64 `json:"savings_pct"`
	WastedTokens  int64   `json:"wasted_tokens"`  // re-served via expand
	Bounces       int64   `json:"bounces"`        // expand events
	AdjustedSaved int64   `json:"adjusted_saved"` // saved - wasted (may be negative)
	// Reversibility's two failure causes, split because they call for opposite responses.
	// Malformed = the model invented a marker id; nothing to do. Missing = an id this proxy could
	// have minted resolved to nothing, i.e. a cut advertised as reversible was not — a defect, and
	// the ALERTABLE one. Neither can be inferred from WastedTokens, which counts successful
	// re-serves and therefore reads identically whether a stash broke or expand was never called.
	ExpandUnresolvedMalformed int64 `json:"expand_unresolved_malformed"`
	ExpandUnresolvedMissing   int64 `json:"expand_unresolved_missing"`
	// AdjudicateStray counts tool_results rewritten because the AGENT called the proxy-injected
	// adjudication tool. The proxy advertises that tool on every request and tells the model not to
	// call it; this is the number that says whether the telling works (measured 0 across ~4,900
	// requests). Non-zero is a lost agent turn per count, not a correctness failure.
	AdjudicateStray int64 `json:"adjudicate_stray"`
	// ModelInfoUnresolved counts failed attempts to load the operator's model-window document, and
	// ModelInfoLastError says why the most recent one failed. Empty/zero is the healthy case.
	//
	// PUBLISHED HERE BECAUSE THIS IS THE ARTIFACT A RUN KEEPS. When the window cannot be resolved,
	// every fraction-based threshold in the pipeline is silently evaluated against a built-in default
	// instead: iteration 024 ran ten benchmark passes that way, resolved 1,000,000 on all 2,207
	// requests against a configured 64,000, and produced a complete set of healthy counters describing
	// a configuration that was never in effect — summarize's 0.78 trigger became 780,000 and never
	// fired once, and the econ trigger's turn horizon came out 16x too long. Nothing else in this
	// snapshot can go non-zero for that. A warning in a debug log was not enough, because nobody reads
	// a debug log for a run that looks fine.
	ModelInfoUnresolved int64  `json:"model_info_unresolved"`
	ModelInfoLastError  string `json:"model_info_last_error,omitempty"`

	Components map[string]compStat `json:"components"`
	// Pipeline is the CONFIGURED component order, and PipelineLen its length, so a reader can tell
	// "no components are configured" from "components ran and did nothing". Components alone cannot:
	// both are an empty map. That distinction stopped being academic when `off` became the plugin's
	// default preset - the common case is now an empty pipeline, and a dashboard that renders it as
	// a blank panel says "broken" about something working exactly as configured.
	//
	// NEITHER carries omitempty, and Pipeline's absence of it is the load-bearing part. With
	// `omitempty` an EMPTY slice is omitted exactly like a nil one - so single-tenant `off`, which is
	// now the plugin's default and the whole case these fields exist to describe, emitted no
	// `pipeline` key at all and was indistinguishable from the multi-tenant case that both comments
	// said absence meant. Without it the two are distinct on the wire: `[]` is "configured with no
	// components", `null` is "no single pipeline describes this endpoint". Caught in review.
	Pipeline    []string `json:"pipeline"`
	PipelineLen int      `json:"pipeline_len"`
	// Preset is the preset this proxy was started with ("" when none is named, or in hosted mode
	// where no single preset describes the endpoint). The plugin compares it with the preset the
	// user saved, to say that a saved change waits for a restart. Always emitted, like Pipeline.
	Preset string `json:"preset"`
	// TopPassthrough names components that ran but never saved a token — dead
	// weight in the pipeline, candidates to drop from the config.
	TopPassthrough []string `json:"top_passthrough"`
	// TopDiscarded names components whose changes the writeback layer threw away at
	// least once — they mutated the request but (for those changes) never reached the
	// wire. Any entry here needs investigating; see the per-component
	// `discarded_changes` for the count.
	TopDiscarded []string `json:"top_discarded"`
	// LLM* report the cheap (config-source) model usage the CONTEXT-GURU components
	// themselves incurred (e.g. extract:code's Starlark-writer calls) — the CG
	// components' OWN cost, separate from the agent. Priced externally.
	LLMCalls        int64 `json:"llm_calls"`
	LLMInputTokens  int64 `json:"llm_input_tokens"`
	LLMOutputTokens int64 `json:"llm_output_tokens"`
	// LLMTimeouts/LLMErrors make the FAIL-OPEN PATH VISIBLE. A component that
	// abandons its model call leaves the output verbatim (correct — compaction must
	// never break the agent's request) but reports nothing, so an arm that quietly
	// stops compacting under load looks like an arm that got faster. MEASURED on a
	// KV-pressured on-prem server: llm_calls fell 2,093 -> 255 at equal request
	// volume while per-request overhead ROSE 55%, and the resulting "42-point
	// improvement" was the treatment partially switching itself off.
	//
	// Read them together with LLMCallTimeoutMs: a non-zero timeout count means the
	// budget is too small for the server's current load, and this arm's savings are
	// an UNDERCOUNT rather than a measurement. Filled by the host at serve time
	// (offload owns the deadline and lives below metrics), same as the Frozen* fields.
	LLMTimeouts      int64 `json:"llm_timeouts"`
	LLMErrors        int64 `json:"llm_errors"`
	LLMCallTimeoutMs int64 `json:"llm_call_timeout_ms"`
	// LLMTruncated counts replies that stopped at the model's output cap. Its own figure
	// because it is the failure whose fix is a config change rather than a decision to stop
	// calling, and because it was previously invisible: a truncated program parses as
	// nothing, which is indistinguishable from a model that declined to compact. It is the
	// worst outcome available — full price, zero result — and it was happening.
	LLMTruncated int64 `json:"llm_truncated"`
	// Summarize* are the same three figures for `summarize`, which owns a SEPARATE
	// budget (its call is one big span, not one tool output, so the two cannot share a
	// ceiling). Reported separately rather than folded into LLM* above because the
	// components run in different arms: a summarize-only pipeline would otherwise
	// report llm_timeouts 0 with its own deadline expiring on every request.
	//
	// summarize's failure is already visible as a per-component `reverted`, but that
	// cannot distinguish "budget too small for this load" (savings are an undercount)
	// from "the model call is failing" (the arm is not measuring summarization at all).
	SummarizeTimeouts      int64 `json:"summarize_timeouts"`
	SummarizeErrors        int64 `json:"summarize_errors"`
	SummarizeCallTimeoutMs int64 `json:"summarize_call_timeout_ms"`
	// SummarizeAsync* are the health of the DETACHED summarizer path, and they exist because that
	// path removed every other way to see it. When the call was inline, a slow or failing summarizer
	// showed up as request latency, as a `reverted` component, and in that request's own row. Off
	// the hot path it shows up nowhere: the request has already been answered, and no row carries
	// the work until the session's next turn.
	//
	// The pair that matters is Started vs Committed. A growing gap means calls are being paid for
	// and lost — the only signal that exists for it. Refused counts what the GLOBAL bound turned
	// away (the deployment shedding compaction under load, distinct from the ordinary per-session
	// single-flight refusal, which is a gate). Unresolved is how many are outstanding right now.
	//
	// WaitedMs and WaitTimeouts are the other half: whether the wait cap is set anywhere near
	// right. A climbing timeout count means turns are paying the full cap and getting nothing,
	// which is the case for lowering it or for looking at the summarizer.
	SummarizeAsyncStarted    int64 `json:"summarize_async_started"`
	SummarizeAsyncCommitted  int64 `json:"summarize_async_committed"`
	SummarizeAsyncRefused    int64 `json:"summarize_async_refused"`
	SummarizeAsyncUnresolved int64 `json:"summarize_async_unresolved"`
	// SummarizeAsyncPanics counts recovered panics in the detached goroutine. Fail-open is right
	// there — a panic in a detached goroutine would otherwise take the process down — but the
	// recover() was silent, so a panicking summarizer showed up only as a growing started/committed
	// gap and nothing named the cause.
	SummarizeAsyncPanics      int64 `json:"summarize_async_panics"`
	SummarizeAwaitedMs        int64 `json:"summarize_awaited_ms"`
	SummarizeAwaitTimeouts    int64 `json:"summarize_await_timeouts"`
	SummarizeAsyncConcurrency int64 `json:"summarize_async_concurrency"`
	// AgentDiet* are the same three figures for the `agentdiet` baseline, which owns a
	// third budget: its prompt is a window of b+1+a serialized steps, so it sits
	// between extract_llm's single tool output and summarize's whole span. Reported
	// separately for the same reason as summarize — it runs in its own arm, so folding
	// it into LLM* would show llm_timeouts 0 while every reflection call expired.
	AgentDietTimeouts      int64 `json:"agentdiet_timeouts"`
	AgentDietErrors        int64 `json:"agentdiet_errors"`
	AgentDietCallTimeoutMs int64 `json:"agentdiet_call_timeout_ms"`
	// CacheAwareSummarizer* are cache_aware_summarizer's. That method's whole claim is WHERE the
	// summarization request is built — the conversation plus an appended instruction, so the
	// backend recognises a prefix it already has — which makes its cost profile different in
	// kind from the summarizers it is compared against. Folding it into theirs would report the
	// baseline's numbers for the treatment.
	//
	// ⭐ CacheAwareSummarizerDeclined IS THE LOAD-BEARING ONE. The component refuses to run when
	// no components.MessagesModel is available, because the alternative — flattening the
	// conversation into one prompt string — is precisely the prefix-destroying shape it exists to
	// avoid. A declining arm therefore compacts NOTHING and is byte-identical to `off` on every
	// other field in this struct. Non-zero means that arm measured nothing.
	CacheAwareSummarizerCalls         int64 `json:"cache_aware_summarizer_calls"`
	CacheAwareSummarizerTimeouts      int64 `json:"cache_aware_summarizer_timeouts"`
	CacheAwareSummarizerErrors        int64 `json:"cache_aware_summarizer_errors"`
	CacheAwareSummarizerDeclined      int64 `json:"cache_aware_summarizer_declined"`
	CacheAwareSummarizerCallTimeoutMs int64 `json:"cache_aware_summarizer_call_timeout_ms"`
	// a call was PAID FOR and returned nothing usable — the signature of an instruction the chat template dropped or hoisted, which is the silent failure the model registry exists to prevent
	CacheAwareSummarizerEmpty int64 `json:"cache_aware_summarizer_empty"`
	// declined because instruction_role was pinned to `system` for a model no registry profile verifies; the arm is configured for a silent failure and is refusing to take it
	CacheAwareSummarizerUnverifiedSystem int64 `json:"cache_aware_summarizer_unverified_system"`
	// a summary was abandoned because the store would not accept the span; a marker with no stash behind it would be a lossy Offload advertising reversibility it does not have
	CacheAwareSummarizerRefusedStash int64 `json:"cache_aware_summarizer_refused_stash"`
	// declined because the outbound request would exceed max_request_tokens; the session outgrew the method rather than anything failing
	CacheAwareSummarizerTooLarge int64 `json:"cache_aware_summarizer_too_large"`
	// the profiles_path override could not be read, so the EMBEDDED registry was used instead; the
	// instruction roles this arm resolved are not the ones the deployment pinned
	CacheAwareSummarizerProfileFallbacks int64 `json:"cache_aware_summarizer_profile_fallbacks"`
	// detached summaries commissioned
	CacheAwareSummarizerAsyncStarted int64 `json:"cache_aware_summarizer_async_started"`
	// detached summaries that reached a checkpoint. The PAIR is the signal: started without committed is a summary paid for and lost
	CacheAwareSummarizerAsyncCommitted int64 `json:"cache_aware_summarizer_async_committed"`
	// a session's FIRST turn through components.PrefixAsker (components.ErrNoPrefix) — not a
	// failure, counted apart from CacheAwareSummarizerErrors for the same reason extract_llm_sweep
	// separates sweep_no_prefix from sweep_ask_failed
	CacheAwareSummarizerNoPrefix int64 `json:"cache_aware_summarizer_no_prefix"`
	// request bodies the host's prefix stash refused because they were over its per-body cap. Each
	// one leaves that thread with nothing to ask over, so a later no_prefix there is the cap, not a
	// first turn
	PrefixStashOversized int64 `json:"prefix_stash_oversized"`
	// CompactionLearnedDisagree counts requests where the point learned from the client's own compactions
	// differed from its setting by more than 10%. The setting was used (#1629).
	CompactionLearnedDisagree int64 `json:"compaction_learned_disagree"`
	// cache_aware_summarizer splice anchors (#723): a breakpoint written on the last kept tool_result
	// after a splice, one skipped because the request already had 4 breakpoints, and one whose
	// tool_result the rebuilt body did not contain
	CacheAnchorWritten  int64 `json:"cache_anchor_written"`
	CacheAnchorNoSlot   int64 `json:"cache_anchor_no_slot"`
	CacheAnchorNotFound int64 `json:"cache_anchor_not_found"`
	// in-band follow-up breakpoints (#784): the client's last message breakpoint moved to the end
	// of a follow-up the proxy sent after answering an expand, a follow-up whose client request had
	// no message breakpoint to move, one whose last block cannot take a breakpoint, and one whose
	// new content is longer than the provider's 20-block lookback. All zero unless
	// expand.inband_breakpoint is on
	CacheInBandBPMoved    int64 `json:"cache_inband_bp_moved"`
	CacheInBandBPNoMark   int64 `json:"cache_inband_bp_no_mark"`
	CacheInBandBPNotFound int64 `json:"cache_inband_bp_not_found"`
	CacheInBandBPTooFar   int64 `json:"cache_inband_bp_too_far"`
	// tail breakpoints (#795): a breakpoint added at the end of a request whose client put its
	// last one far from the end, a request with no free slot for it, one whose client mark already
	// sits near the end (not_needed, the sum of at_end and short_tail: the mark is at the very end
	// or the last block already holds a mark, or only 4 KiB or less follow it), one whose client
	// put no mark in messages, and one
	// whose last block cannot take a mark. All zero when cache.tail_breakpoint is false
	CacheTailBPAdded     int64 `json:"cache_tail_bp_added"`
	CacheTailBPNoSlot    int64 `json:"cache_tail_bp_no_slot"`
	CacheTailBPNotNeeded int64 `json:"cache_tail_bp_not_needed"`
	CacheTailBPAtEnd     int64 `json:"cache_tail_bp_at_end"`
	CacheTailBPShortTail int64 `json:"cache_tail_bp_short_tail"`
	CacheTailBPNoMark    int64 `json:"cache_tail_bp_no_mark"`
	CacheTailBPNotFound  int64 `json:"cache_tail_bp_not_found"`
	// a decline because the PrefixAsk path's stashed body does not cover the span this turn was
	// about to commission a summary for — the stale-prefix guard, distinct from NoPrefix ("the
	// session has sent nothing" vs. "something is stashed and it is the wrong something")
	CacheAwareSummarizerStalePrefix int64 `json:"cache_aware_summarizer_stale_prefix"`
	// a decline because an EARLIER COMPONENT changed the message count, so the span to verify
	// against the stash could not be located (components.ErrCoordsShifted). Not a stash defect:
	// expected on every compacted turn of a `high`/`xhigh` pipeline, counted apart from
	// StalePrefix so that counter keeps meaning "the stashed body was the wrong one" (#452)
	CacheAwareSummarizerCoordsShifted int64 `json:"cache_aware_summarizer_coords_shifted"`
	// commission calls that reached the model through components.PrefixAsker rather than a
	// components.MessagesModel — i.e. the Anthropic incoming-model path (#275). Zero here on a
	// deployment running Anthropic-only traffic means this component is still measuring `off`,
	// whatever CacheAwareSummarizerDeclined says
	CacheAwareSummarizerPrefixAskUsed int64 `json:"cache_aware_summarizer_prefix_ask_used"`
	// ⭐ THE DIRECT ANSWER to "is the call actually reading warm" — this component's whole
	// argument. CacheAwareSummarizerCacheReadTokens staying at 0 across many calls is the same
	// "never infer a cache win from placement" signal cheapmodel.CacheUsage's own docstring states
	// for the cheap-model path, applied to this component's own commission calls (any trigger, any
	// path) rather than the agent's traffic
	CacheAwareSummarizerCacheReadTokens  int64 `json:"cache_aware_summarizer_cache_read_tokens"`
	CacheAwareSummarizerCacheWriteTokens int64 `json:"cache_aware_summarizer_cache_write_tokens"`
	// a PAID-FOR call whose raw reply was missing the closing </summary> tag the prompt asks for
	// — the signature of a reply cut off mid-generation by the model's own token/thinking budget.
	// Refused rather than committed, so a non-zero figure here is lost compaction, never a wrong
	// checkpoint
	CacheAwareSummarizerTruncated int64 `json:"cache_aware_summarizer_truncated"`

	// Extract is extract_llm's own economics (#28 part F), including NET savings after
	// its LLM cost — the honest headline for the one component that spends to save.
	// Purely ADDITIVE: no field above was renamed or removed, so deploy/harbor/*.py
	// keeps parsing /stats unchanged.
	Extract *ExtractStats `json:"extract,omitempty"`
	// End-to-end latency (W7): mean ms context-guru added per request, and mean
	// provider round-trip on the active vs bypassed (baseline) path — a with/without
	// context-guru session-latency comparison.
	AddedLatencyMsAvg     float64 `json:"cg_added_ms_avg"`
	UpstreamMsAvg         float64 `json:"upstream_ms_avg"`
	UpstreamMsAvgBypassed float64 `json:"upstream_ms_avg_bypassed"`
	// SSE streaming health (#26). SSEBuffered counts streams context-guru had to read
	// in full before the client saw a byte (to look for an expand tool call); those
	// requests lose streaming entirely, so their TTFB is reported separately. A high
	// buffered share on traffic that never expands is the regression to watch. All four
	// count once per CLIENT REQUEST, not per upstream round: a request that drove
	// several expand rounds waited for all of them.
	SSEStreamed  int64   `json:"sse_streamed"`
	SSEBuffered  int64   `json:"sse_buffered"`
	SSETTFBMsAvg float64 `json:"sse_ttfb_ms_avg"` // streamed-through requests: a real TTFB
	// SSETTFBMsAvgBuf is time-to-LAST-byte by construction, not a comparable TTFB: a
	// buffered response is read in full before the client is written to, so its first
	// byte cannot precede the buffer completing. Read it as "what buffering cost these
	// requests", not as a latency to compare against sse_ttfb_ms_avg.
	SSETTFBMsAvgBuf float64 `json:"sse_ttfb_ms_avg_buffered"`
	SSEBufferedPct  float64 `json:"sse_buffered_pct"`
	// SSEExpandAfterStream counts responses whose expand call reached the CLIENT anyway —
	// batched with a client tool, past the round cap, past the retain bound, or in a dialect
	// that cannot be reconstructed. See Aggregator.RecordSSEExpandAfterStream.
	SSEExpandAfterStream int64 `json:"sse_expand_after_stream"`
	// SSEAdjudicateAfterStream is the same leak for the adjudication tool, split out of
	// SSEExpandAfterStream so the pair can name its tool (#174). See
	// Aggregator.RecordSSEAdjudicateAfterStream.
	SSEAdjudicateAfterStream int64 `json:"sse_adjudicate_after_stream"`
	// Freeze-replay health — the cache-WRITE cost line. A frozen decision replayed
	// (frozen_hits) keeps an already-cached message byte-identical. A decision the store
	// DROPS (frozen_dropped: TTL expiry / pin cap) would flip that message's
	// representation and force the provider to re-write the whole suffix at 11.5x the
	// read price — unless it is re-derived (frozen_repaired). frozen_flips =
	// dropped − repaired is the count that actually cost cache-writes; it should be 0.
	// frozen_misses counts every replay lookup that found nothing, which is dominated by
	// the normal "never frozen yet" case — read it beside frozen_dropped, not instead.
	// Filled by the host at serve time (offload + store live below metrics).
	FrozenHits     int64 `json:"frozen_hits"`
	FrozenMisses   int64 `json:"frozen_misses"`
	FrozenDropped  int64 `json:"frozen_dropped"`
	FrozenRepaired int64 `json:"frozen_repaired"`
	FrozenFlips    int64 `json:"frozen_flips"`
	// Rewind-reserve health — the REVERSIBILITY cost line, and the leading indicator for
	// expand_unresolved_missing. That counter can only move when the agent happens to ask
	// for removed content, so a run whose store could no longer hold payloads read as
	// perfectly healthy until it did (#187: 209 failed expands in one benchmark arm, 0 in
	// the arm where the sweep was inert).
	//
	// StashRefused counts removals DECLINED because the reserve was full: content left
	// verbatim, nothing became irreversible, and the fix is a larger max_entries (or
	// stash_max_bytes — read Bytes against MaxBytes to see which budget bound).
	//
	// StashMissing is the OPPOSITE outcome and must not be read as a refusal: a marker was
	// replayed with no payload behind it, so a dangling marker went out on the wire. It is the
	// one case here that genuinely breaks reversibility. The two shared a counter until the
	// #188 review, which meant the number an operator watches to confirm nothing broke was
	// being incremented by things breaking. It also grows with TURN COUNT rather than with
	// distinct broken markers — a missing payload cannot be restored, so every later turn
	// re-reports it for every affected message.
	//
	// StashExpired counts payloads the TTL reclaimed. Payloads have their OWN, shorter TTL
	// (stash_ttl_seconds) because a payload — unlike a frozen decision — is re-derivable from
	// the transcript: every turn's replay re-writes it, so a reclaimed one is re-created on the
	// request path before any expand could ask for it (see store.DefaultStashTTL, #190).
	//
	// StashRevived is that absorption, counted: a payload written again under a key the TTL had
	// taken. It is why StashExpired is not itself an alert — Expired without Revived is a
	// session that never came back, which is the reclamation working. What breaks the promise is
	// StashMissing, and the remedy for a rising StashMissing is stash_ttl_seconds (the payload
	// was reclaimed too eagerly) or a larger reserve (the re-stash was refused) — read Live
	// against Capacity and Bytes against MaxBytes to tell which.
	//
	// BOTH AT ZERO IS NOT EVIDENCE THAT THE HORIZON WORKS. It means the reserve never bound.
	// sweepExpired runs only from StashRoom, PutStash's pre-refusal path and evictOldest — i.e.
	// only once the reserve, the shared exempt budget or the entry cap is already binding — and
	// PutStash's refresh branch does not check expiry, so on an unsaturated run an
	// expired-but-unswept payload is resurrected in place and NEITHER counter moves. That is the
	// intended behaviour (a slot is released when a slot is wanted), but it means a run must
	// actually saturate the reserve before this pair says anything, which is the same precondition
	// iteration 024 failed to meet for stash_refused — and failing it is how #190 became
	// undecidable from data. What distinguishes "never bound" from "working" is StashRefused and
	// StashLive against StashCapacity.
	// Filled by the host at serve time (offload + store live below metrics).
	// UsageUnparsed and UsageUnreadable are the two ways this proxy failed to ACCOUNT a response
	// it otherwise served perfectly: the provider sent a usage block in a spelling the parser does
	// not recognise, or the bytes examined were not a whole document (a spliced sniffer window).
	// Either way fresh_input_tokens / cache_read_tokens / cache_write_tokens read 0 on a healthy
	// 200 with correct savings, correct latency and correct everything else — which ran for 4,015
	// of 4,015 requests in one benchmark iteration and was found two iterations later, in a
	// post-mortem chasing a different question (#200).
	//
	// Counted apart because the REMEDIES are opposite — add the dialect vs. stop truncating the
	// window — and kept out of the benign cases (a provider that genuinely reported no usage, and
	// a recognised block whose tiers are all zero), which are reported as `usage_miss` on the
	// lifecycle log line and are not alertable. Filled by the host at serve time.
	UsageUnparsed   int64 `json:"usage_unparsed"`
	UsageUnreadable int64 `json:"usage_unreadable"`
	// The early wait-cause scan (#1225, #1227), process-wide, filled by the host at serve time. The keeper
	// takes the scan at response end without waiting: WaitScanUsed turns used its counts, WaitScanNotReady
	// planned without them (the scan was still running), WaitScanUnknown planned without them (the scan
	// said unknown: over the work bound, server-held history, a panic, cancelled). The writer's tracker
	// update reused the scan (WaitScanWriterEarly) or normalized the body itself (WaitScanWriterOwn).
	// Counts only.
	WaitScanUsed        int64 `json:"wait_scan_used"`
	WaitScanNotReady    int64 `json:"wait_scan_not_ready"`
	WaitScanUnknown     int64 `json:"wait_scan_unknown"`
	WaitScanWriterEarly int64 `json:"wait_scan_writer_early"`
	WaitScanWriterOwn   int64 `json:"wait_scan_writer_own"`
	StashRefused        int64 `json:"stash_refused"`
	StashMissing        int64 `json:"stash_missing"`
	StashExpired        int64 `json:"stash_expired"`
	StashRevived        int64 `json:"stash_revived"`
	StashLive           int   `json:"stash_live"`
	StashCapacity       int   `json:"stash_capacity"`
	StashBytes          int64 `json:"stash_bytes"`
	StashMaxBytes       int64 `json:"stash_max_bytes"`
	// ExpandPrefixFlips counts turns where an ESTABLISHED compaction was abandoned because the
	// agent had expanded that content: a frozen decision existed, so the provider holds the
	// compacted bytes, and the turn sends the original in full at the same position. That is a
	// cache-write of the whole suffix at ~11.5x a read — the cost the cache-tail gate exists to
	// avoid everywhere else — and until now no counter distinguished it from any other cache-write,
	// so an operator could not see it and a benchmark could not attribute it (#201).
	//
	// It is a DELIBERATE cost, not a defect: re-compacting would bounce the agent into another
	// expand, and one cache-write is cheaper than an unbounded loop. This makes the trade visible
	// rather than assumed.
	//
	// Per turn per message, not per distinct content — every later turn re-sends the same original
	// and re-observes the same abandonment, and only the FIRST is a real cache-write. Read it as
	// "expansion is churning cached prefixes here", not as a count of cache-writes. Filled by the
	// host at serve time (the counter lives in components/offload).
	//
	// IT COUNTS ONE EVENT, not every expand-induced cache-write: a REPLAY DECLINED because the
	// content was expanded (components/offload.reapplyFrozen, its only increment site). At least one
	// sibling is not counted — protecting expanded content shortens summarize's span, which can
	// invalidate a checkpoint whose boundary reached past it, and re-summarizing produces different
	// summary text at a fixed prefix position, i.e. another suffix cache-write. That is the correct
	// trade (content loss for one cache-write) and the same class of event, but a second increment
	// site would change what this number means, so it is deliberately left to its own decision. Do
	// not read a zero here as "expansion cost nothing".
	ExpandPrefixFlips int64 `json:"expand_prefix_flips"`
	// CompactionResets counts turns whose cached-prefix boundary restarted because the
	// AGENT compacted its own transcript (it shrank under a stable session id). The
	// session id deliberately survives that compaction so one conversation is one
	// session in the dashboard — which means the boundary is the only thing left that can
	// notice, and if it does not, every message of every later turn is treated as already
	// cached and no component can act for the rest of the session. So this is the counter
	// that says "these sessions restarted their prefix N times"; a long run with real
	// auto-compaction should be non-zero, and a run where it stays 0 while savings fall
	// off a cliff mid-session is the regression it exists to expose. Filled by the host at
	// serve time (the counter lives in `modes`, which metrics cannot import).
	CompactionResets int64 `json:"compaction_resets"`
	// cmdfilter attribution: which command FAMILIES pay off (builds/tests/iac/pkg/net),
	// which individual filters fire, and which output shapes matched no filter (the
	// backlog of filters worth writing). Additive fields — nothing above is renamed.
	CmdfilterFamilies map[string]filterStat `json:"cmdfilter_families,omitempty"`
	CmdfilterFilters  map[string]filterStat `json:"cmdfilter_filters,omitempty"`
	CmdfilterMisses   []SelectorMiss        `json:"cmdfilter_selector_misses,omitempty"`

	// --- Operating mode (#31). Everything below is ADDITIVE: no existing key was renamed
	// or removed, because deploy/harbor/*.py parses this payload. ---

	// Mode is the configured operating mode ("sync" | "observe").
	Mode string `json:"mode"`
	// SyncEnforced counts requests whose forwarded body context-guru actually shaped. In
	// observe mode it is 0 BY CONSTRUCTION — that is the machine-readable form of
	// "context-guru did not modify requests".
	SyncEnforced int64 `json:"sync_enforced"`

	// Observe mode: HYPOTHETICALS. Distinct keys (potential_* / projected_*) that never
	// share a name with an enforced metric, so a consumer cannot sum a hypothetical into a
	// real saving even by accident. All zero outside observe mode.
	ObserveNotice            string              `json:"observe_notice,omitempty"`
	ObserveRequests          int64               `json:"observe_hypothetical_requests"`
	ActualBaselineTokens     int64               `json:"actual_baseline_tokens"`     // what the agent really sent
	ProjectedOptimizedTokens int64               `json:"projected_optimized_tokens"` // what it would have sent
	PotentialSavedTokens     int64               `json:"potential_saved_tokens"`
	PotentialSavingsPct      float64             `json:"potential_savings_pct"`
	PotentialComponents      map[string]compStat `json:"potential_components,omitempty"`
	// PotentialOverheadMsAvg is the mean wall time a compaction WOULD have added to each
	// request had this mode been enforcing — measured off-path, so it is what sync would
	// cost, not what observe costs.
	PotentialOverheadMsAvg float64 `json:"potential_overhead_ms_avg"`
	// ObserveLLMNotice warns that context-guru's own model spend (llm_calls /
	// llm_input_tokens / llm_output_tokens, which feed cg_llm_cost in the harnesses) is
	// OFF-PATH measurement cost in observe mode, not the cost of an enforced compaction.
	// The tokens were really spent — the number is not hypothetical and must not be moved
	// into the potential_* namespace — but attributing it to enforcement would be wrong.
	// cg_added_ms_avg is likewise a real measurement of the enforced path, and in observe
	// mode it correctly reads ~0 because that path does no pipeline work. Zeroing either
	// would hide a true number rather than protect anyone.
	ObserveLLMNotice string `json:"observe_llm_notice,omitempty"`

	// ObserveQueue is the off-path worker pool's counter tuple, filled by the host at
	// serve time (the pool lives in `modes`, which sits above this package). All five
	// counters are exposed rather than just `queued` because `dropped` is the one that
	// changes a reader's conclusion: a drop is an observation silently given up, so a
	// rising `dropped` means the potential_*/projected_* figures UNDERSTATE what
	// compaction would have saved. Reporting the queue depth while hiding the drops is
	// exactly the gap noted in headroom's dashboard. Omitted when no pool is running, so
	// a sync-only deployment shows no phantom queue.
	ObserveQueue *QueueStats `json:"observe_queue,omitempty"`

	// KeepAlive is the idle prompt-cache keep-alive's ledger, filled by the host (the
	// mechanism lives in `proxy` because it acts between requests, which is above this
	// layer). Omitted entirely when nothing has opted in, so a deployment that does not use
	// it shows no field rather than a row of zeroes.
	KeepAlive any `json:"keepalive,omitempty"`

	// Savings is /stats' reconciled, DB-backed savings figure — dash.SavingsTotals summed
	// three ways (current session / live sessions / all-time), filled by the host (the
	// query lives in `dash`, which sits above this package). Omitted entirely on a hosted
	// deployment or a proxy with no dashboard, same reasoning as KeepAlive above.
	Savings any `json:"savings,omitempty"`

	// ToolDefer is tool deferral's ledger (#485): the NET saving (deferred tokens at the tier each
	// request was billed at, minus the names list and every search turn), and its counters. Filled by
	// the host. Omitted when deferral never ran in this process.
	ToolDefer any `json:"tool_defer,omitempty"`

	// KeepAlivePingsPriced and KeepAliveRescueFactsMissing say whether the host wires keep-alive credit
	// (filled by the host). Priced: pings the host priced (each PingSavings call that returned ok).
	// Missing: real requests that followed keep-alive pings but found no ping facts, so credit was lost
	// on that return. It also counts a return after an unpriced ping (non-2xx, no usage), after an
	// eviction, and a request whose pricing panicked. If it keeps rising while Priced stays 0, the ping
	// side is not wired or its pings keep failing (see the keeper's pings, failed and skipped). Counts only; Missing moves only with the dashboard on.
	KeepAlivePingsPriced        int64 `json:"keepalive_pings_priced"`
	KeepAliveRescueFactsMissing int64 `json:"keepalive_rescue_facts_missing"`
	// BobBackend counts the replies on Bob's model route by backend label: A, B, other (the
	// reply's marks match neither) and none (no id or no usage), plus id_no_usage (the none
	// replies that have an id). Filled by the host. Always present, so a reader sees 0 and not a
	// missing key before any Bob traffic.
	BobBackend map[string]int64 `json:"bob_backend"`

	// Provider-billed token tiers (W8), summed from response usage. ADDITIVE: the
	// benchmark harnesses parse this payload, so fields are only ever added here,
	// never renamed or removed (see the golden shape test).
	FreshInputTokens int64 `json:"fresh_input_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	// AttemptedTokens is what compaction was ALLOWED to touch; FrozenTokens is what
	// cache-awareness deliberately left alone. SavingsPctAttempted divides savings
	// by the former — the honest ratio, since SavingsPct's whole-request denominator
	// recounts the transcript every turn and trends to ~0% on a long session.
	AttemptedTokens int64 `json:"attempted_tokens"`
	FrozenTokens    int64 `json:"frozen_tokens"`
	// SavingsPctAttempted = saved / attempted. 0 when nothing was attempted.
	SavingsPctAttempted float64 `json:"savings_pct_attempted"`
	// SavingsPctNewInput = saved / (fresh + cache_write + saved): savings as a
	// fraction of what would have newly entered the provider. 0 (not 100) when the
	// provider reported no usage — savings must never be divided by themselves.
	SavingsPctNewInput float64 `json:"savings_pct_new_input"`
}

// QueueStats mirrors modes.Stats. Declared here as a plain struct rather than importing
// modes because the dependency runs the other way (modes uses metrics, not vice versa).
type QueueStats struct {
	Queued    int64 `json:"queued"`
	Pending   int64 `json:"pending"`
	Processed int64 `json:"processed"`
	Dropped   int64 `json:"dropped"`
	Errors    int64 `json:"errors"`
}

// SelectorMiss is one output shape that matched no filter, with how often it appeared.
type SelectorMiss struct {
	Selector string `json:"selector"`
	Count    int64  `json:"count"`
}

// observeNotice is the machine- and human-readable banner: in observe mode nothing was
// applied, and every number prefixed potential_/projected_ is a hypothetical.
const observeNotice = "OBSERVE MODE: context-guru did not modify any request. " +
	"Every potential_*/projected_* field is a hypothetical, not a realized saving."

// observeLLMNotice covers the one place observe legitimately writes an enforced-namespace
// key: its own model spend is real money, so it stays where cost tooling already reads it,
// labelled for what it is.
const observeLLMNotice = "In observe mode llm_calls/llm_input_tokens/llm_output_tokens " +
	"are the cost of MEASURING off-path, not of enforcing a compaction. The spend is real " +
	"(not hypothetical); it simply bought a projection rather than a saving."

// Snapshot returns a point-in-time copy of the rollups.
func (a *Aggregator) Snapshot() Snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	saved := a.before - a.after
	var pct float64
	if a.before > 0 {
		pct = float64(saved) / float64(a.before) * 100
	}
	comps := make(map[string]compStat, len(a.perComp))
	var passthrough, discarded []string
	for k, v := range a.perComp {
		if v.Discarded > 0 {
			discarded = append(discarded, k)
		}
		// forSnapshot, not an inline copy: the snapshot outlives this lock and is
		// marshalled by the caller, so any live map handed out races the next Component().
		comps[k] = v.forSnapshot()
		// Dead weight = ran but never changed the request at all (always skipped
		// or reverted). A component that mutated but saved no content tokens (e.g.
		// cacheinject adds provider cache_control) is NOT passthrough.
		if v.Runs > 0 && v.Mutated == 0 {
			passthrough = append(passthrough, k)
		}
	}
	sort.Strings(passthrough)
	sort.Strings(discarded)
	addedAvg, upAvg, upAvgByp := 0.0, 0.0, 0.0
	if a.addedSamples > 0 {
		addedAvg = a.addedMs / float64(a.addedSamples)
	}
	if a.upstreamN > 0 {
		upAvg = a.upstreamMs / float64(a.upstreamN)
	}
	if a.upstreamNByp > 0 {
		upAvgByp = a.upstreamMsByp / float64(a.upstreamNByp)
	}
	ttfb, ttfbBuf, bufPct := 0.0, 0.0, 0.0
	if a.sseStreamed > 0 {
		ttfb = a.sseTTFBMs / float64(a.sseStreamed)
	}
	if a.sseBuffered > 0 {
		ttfbBuf = a.sseTTFBMsBuf / float64(a.sseBuffered)
	}
	if n := a.sseStreamed + a.sseBuffered; n > 0 {
		bufPct = float64(a.sseBuffered) / float64(n) * 100
	}
	mode := a.mode
	if mode == "" {
		mode = components.ModeSync
	}
	attemptedPct := 0.0
	if a.attempted > 0 {
		attemptedPct = float64(saved) / float64(a.attempted) * 100
	}
	// Guard on the BILLED figure, not the sum: with no usage data the denominator
	// would be `saved` alone and the ratio would read ~100%. No data => report 0.
	newInputPct := 0.0
	if a.freshInput+a.cacheWrite > 0 {
		newInputPct = float64(saved) / float64(a.freshInput+a.cacheWrite+saved) * 100
	}
	snap := Snapshot{
		Requests: a.requests, TokensBefore: a.before, TokensAfter: a.after,
		SavedTokens: saved, SavingsPct: pct,
		WastedTokens: a.wasted, Bounces: a.bounces, AdjustedSaved: saved - a.wasted,
		Components: comps, TopPassthrough: passthrough, TopDiscarded: discarded,
		AddedLatencyMsAvg: addedAvg, UpstreamMsAvg: upAvg, UpstreamMsAvgBypassed: upAvgByp,
		SSEStreamed: a.sseStreamed, SSEBuffered: a.sseBuffered,
		SSETTFBMsAvg: ttfb, SSETTFBMsAvgBuf: ttfbBuf, SSEBufferedPct: bufPct,
		SSEExpandAfterStream:     a.sseExpandLate,
		SSEAdjudicateAfterStream: a.sseAdjudicateLate,
		CmdfilterFamilies:        copyFilterStats(a.filterFam),
		CmdfilterFilters:         copyFilterStats(a.filterName),
		CmdfilterMisses:          topMisses(a.filterMiss, 20),
		Mode:                     string(mode),
		SyncEnforced:             a.syncRequests,
		FreshInputTokens:         a.freshInput, CacheReadTokens: a.cacheRead,
		CacheWriteTokens: a.cacheWrite, OutputTokens: a.outputTok,
		AttemptedTokens: a.attempted, FrozenTokens: a.frozen,
		SavingsPctAttempted: attemptedPct, SavingsPctNewInput: newInputPct,
	}
	if a.potentialRuns > 0 || mode == components.ModeObserve {
		snap.ObserveNotice = observeNotice
		snap.ObserveLLMNotice = observeLLMNotice
		snap.ObserveRequests = a.potentialRuns
		snap.ActualBaselineTokens = a.potentialBefore
		snap.ProjectedOptimizedTokens = a.potentialAfter
		snap.PotentialSavedTokens = a.potentialBefore - a.potentialAfter
		if a.potentialBefore > 0 {
			snap.PotentialSavingsPct = float64(a.potentialBefore-a.potentialAfter) / float64(a.potentialBefore) * 100
		}
		if a.potentialRuns > 0 {
			snap.PotentialOverheadMsAvg = a.potentialMs / float64(a.potentialRuns)
		}
		if len(a.potentialComp) > 0 {
			pc := make(map[string]compStat, len(a.potentialComp))
			for k, v := range a.potentialComp {
				pc[k] = v.forSnapshot()
			}
			snap.PotentialComponents = pc
		}
	}
	return snap
}

func copyFilterStats(src map[string]*filterStat) map[string]filterStat {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]filterStat, len(src))
	for k, v := range src {
		fs := *v
		fs.seenKeys = nil // don't serialize the working set
		out[k] = fs
	}
	return out
}

// topMisses returns the n most frequent unmatched selectors, descending (ties by
// selector, so the output is deterministic).
func topMisses(src map[string]int64, n int) []SelectorMiss {
	if len(src) == 0 {
		return nil
	}
	out := make([]SelectorMiss, 0, len(src))
	for s, c := range src {
		out = append(out, SelectorMiss{Selector: s, Count: c})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Selector < out[j].Selector
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}
