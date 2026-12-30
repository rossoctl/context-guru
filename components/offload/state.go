package offload

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/internal/extract"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// State reuse over the generic Store (key→bytes), session-scoped by key prefix
// so a prior compaction is reused across turns instead of re-calling the LLM.
// Reusing the previous output byte-for-byte also keeps the request prefix stable
// (KV-cache friendly) — re-deriving a different summary/extraction each turn is
// both costly and cache-hostile.

// Nothing in this file is namespaced by a "compaction epoch", and that is a decision, not
// an omission. When the AGENT compacts its own transcript the session id deliberately
// stays put (one conversation, one session in the dashboard) and only the cached-prefix
// boundary restarts — see modes.Boundary. Everything here survives, because none of it
// encodes a claim about a message POSITION:
//
//   - resultKey / frozenKey are keyed by a CONTENT hash. "This content reduces to these
//     bytes" is as true after a compaction as before, and replaying it is what keeps the
//     bytes the provider already cached stable. Resetting them would re-derive — for
//     extract_llm, a fresh sampled model call that may emit DIFFERENT bytes, so the reset
//     would spend money to cause the cache-write it was supposed to avoid.
//   - sumKey holds CoveredCount, which IS an index — but it is guarded by CoveredHash, so
//     tryReuse already declines when the covered span changed, and its boundary > end
//     check already declines when the transcript got shorter than the checkpoint. A
//     compaction moves both, so the checkpoint self-invalidates and the next turn
//     summarizes fresh. An explicit reset would be a second mechanism for an outcome the
//     hash already produces.
//   - seenKey / ownerKey are session-independent or observational by design. keptKey is per session.
//
// Keeping them is also what keeps PRE-compaction content readable: the expand markers that
// survive into the agent's summary resolve through the same content-hash keys.

// resultKey namespaces a per-content reduced output (extract) by session.
func resultKey(session, id string) string { return store.ResultPrefix + session + ":" + id }

// cachedResult is the whole replayed decision for one content id: the compacted
// projection AND the one-line summary re-emitted beside it. They live under ONE key
// because they must live and die together — as two independently-TTL'd, independently-
// pinned keys, losing only the summary made the replay HIT and emit different bytes (the
// "[summary] " segment silently vanishing) with nothing reported lost.
type cachedResult struct {
	Projected string `json:"p"`
	Summary   string `json:"s,omitempty"`
}

// getResult returns a previously cached reduced output for content id, if any. This is
// extract_llm's replay lookup, so it feeds the same hit/miss counters as reapplyFrozen —
// otherwise the shipped coding config (no mask, failed_run self-skipping) would report
// zero freeze activity while doing all of its replay through here.
func getResult(c *components.Ctx, id string) (cachedResult, bool) {
	b, ok := c.Store.Get(resultKey(c.Session, id))
	if !ok {
		frozenMisses.Add(1)
		return cachedResult{}, false
	}
	var r cachedResult
	if json.Unmarshal(b, &r) != nil || r.Projected == "" {
		frozenMisses.Add(1) // unreadable => treat as absent, never splice half a decision
		return cachedResult{}, false
	}
	frozenHits.Add(1)
	return r, true
}

// putResult caches a reduced output so a later turn re-sending the same content
// reuses it (no LLM call, byte-identical result).
func putResult(c *components.Ctx, id, projected, summary string) {
	if b, err := json.Marshal(cachedResult{Projected: projected, Summary: summary}); err == nil {
		c.Store.Put(resultKey(c.Session, id), b)
	}
}

// --- Global (session-independent) extraction result cache (#28 C) -----------
//
// The session prefix above was throwing away most of the available reuse: an extraction
// is a CONTEXT-FREE derived result, so the same content under the same extractor
// semantics reduces the same way in any session. Measured on Terminal-Bench: 82 of 103
// unique contents recurred ACROSS sessions, and ~93% of the component's realized value
// came from cache reuse rather than from new LLM calls.
//
// Contrast issue #27's xdedup index, which is session-scoped ON PURPOSE: it mints a
// conversational reference ("same as step N") that is meaningless outside its session.
// The distinction is reference vs derived result, and it decides the namespace.
//
// The key is built by extract.ResultKey (content + prompt version + model + config
// fingerprint), so a prompt bump, a model switch, or a config change MISSES rather than
// silently serving a stale extraction. The store is already bounded (TTL + LRU), which
// bounds this namespace too.

// getResultGlobal returns a previously cached reduced output for a global key.
//
// ONE key holding the whole decision, matching the session-scoped cachedResult above and
// for the same reason: as two independently-TTL'd, independently-pinned keys, losing only
// the summary made the replay HIT and emit different bytes (the "[summary] " segment
// silently vanishing) with nothing reported lost. That failure is if anything worse in the
// global namespace, where a half-decision can propagate into a session that never produced
// it.
func getResultGlobal(c *components.Ctx, gkey string) (cachedResult, bool) {
	b, ok := c.Store.Get(gkey)
	if !ok {
		return cachedResult{}, false
	}
	var r cachedResult
	if json.Unmarshal(b, &r) != nil || r.Projected == "" {
		return cachedResult{}, false // unreadable => absent, never splice half a decision
	}
	return r, true
}

// putResultGlobal caches a reduced output under its global key.
func putResultGlobal(c *components.Ctx, gkey, projected, summary string) {
	if b, err := json.Marshal(cachedResult{Projected: projected, Summary: summary}); err == nil {
		c.Store.Put(gkey, b)
	}
}

// --- Content recurrence (the economic gate's reuse signal) -------------------
//
// The gate needs to know whether content is likely to RECUR, because a compaction's
// saving is collected on every later turn it is replayed on — recurrence is what makes an
// extraction call pay for itself under caching. Recording each content key we considered
// (session-independent, like the result cache) turns "have I seen this before anywhere?"
// into a cheap store lookup.

func seenKey(ck string) string { return "cg:xseen:" + ck }

// markSeenContent records that this content was OBSERVED and reports whether it had
// ALREADY been seen (on an earlier turn, or in another session).
//
// Test-and-set in one call so the gate cannot read a flag that this same sighting just
// wrote. Marking after the gate allowed a call made first sight reclassify itself as
// recurring and collect a 50% valuation bump (6 expected reuses vs 4) it had not earned.
// Marking on observation also means a SUPPRESSED candidate still counts as seen, which is
// correct: recurrence is a property of the content, not of what we chose to spend on it.
func markSeenContent(c *components.Ctx, ck string) bool {
	k := seenKey(ck)
	_, seen := c.Store.Get(k)
	if !seen {
		c.Store.Put(k, []byte{1})
	}
	return seen
}

// --- Freeze + reapply (cache stability) -------------------------------------
//
// The cache-safety invariant: once an offloader compacts an output, it must send the
// SAME bytes for that output on every later turn — otherwise the agent (which re-sends
// the ORIGINAL each turn) makes the output flip compacted→full→compacted, churning the
// provider KV cache. A tail gate alone is not enough: it compacts in the tail then
// skips once the content is in the prefix, which is exactly that churn. So a tail-gated
// offloader FREEZES its decision here (keyed by component + original-content hash) and
// REAPPLIES it on every turn, regardless of the tail boundary. New decisions are still
// gated to the tail; frozen ones are replayed everywhere.

func frozenKey(session, comp, ck string) string {
	return store.FrozenPrefix + session + ":" + comp + ":" + ck
}

// freeze records the replacement text a component produced for an original content, so
// later turns replay it byte-for-byte.
func freeze(c *components.Ctx, comp, original, replacement string) {
	c.Store.Put(frozenKey(c.Session, comp, contentKey(original)), []byte(replacement))
}

// frozenLost reports that this component DID freeze a decision for this content and the
// store has since dropped it (TTL expiry / pin cap). It is the counterpart to a plain
// reapplyFrozen miss, which is indistinguishable from "never frozen" — and the two call
// for OPPOSITE behavior:
//
//   - never frozen: obey the tail gate. Compacting content the provider already cached
//     flips it and forces a suffix cache-write, so NEW decisions stay in the tail.
//   - frozen, then lost: the provider ALREADY holds the compacted bytes for this message,
//     so leaving it verbatim is itself the cache-destructive move. Re-derive the decision
//     even at depth. This is not a fail-open exception — an offloader's replacement text
//     is a pure function of (content, component config), and the marker key is
//     sha256(original), so re-deriving reproduces the SAME bytes the provider cached and
//     re-establishes the freeze. For an ESTABLISHED compaction the safe direction is the
//     opposite of the usual "forward the original" (see docs/design.md).
//
// Only the FACT of the freeze has to survive, not its payload — one key in a bounded set,
// which is why the signal lives in the store instead of a second content index.
func frozenLost(c *components.Ctx, key string) bool {
	fl, ok := c.Store.(store.FrozenLoser)
	return ok && fl.FrozenLost(key)
}

// reapplyFrozen replays a component's frozen decision for the message at m, if one
// exists and still shrinks it. It also refreshes the expand originals for any markers
// in the replacement (the agent re-sent the full original as m's content), so
// restoration keeps working across turns. Returns the marker keys + whether it acted.
func reapplyFrozen(c *components.Ctx, rep *components.Report, comp string, m *bschemas.ChatMessage) ([]string, int, bool) {
	content := schema.MessageText(*m)
	if isKeptVerbatim(c, contentKey(content)) {
		// The agent expanded this; replaying the collapse would loop it into another expand.
		//
		// COUNT THE FLIP, which needs one more lookup than declining does. Whether this turn
		// costs anything depends on something this branch did not previously ask: was there a
		// frozen decision? If there was, the provider is holding COMPACTED bytes for this
		// message and we are about to send the original in full at the same position — a change
		// inside the cached prefix, so the whole suffix is re-written at ~11.5x a read. If there
		// was not, the message was never compacted and nothing flips.
		//
		// Both cases raise the same gate at the caller (kept_verbatim_after_expand), because from
		// the offloader's point of view they are the same decision. Only this one has a price, and
		// nothing distinguished them before — so an expand-induced cache-write was indistinguishable
		// from any other, which is #201's second bullet.
		//
		// store.Peek, NOT Get, and this is the load-bearing part of the probe rather than a
		// micro-optimisation. Memory.Get SLIDES the TTL and reorders the LRU, and FrozenPrefix is
		// one of the PINNED namespaces — so probing with Get renewed a pinned entry that this
		// branch has just decided will never be replayed, and pinned entries count against the
		// shared exempt budget that gates rewind-reserve admission. A diagnostic would have been
		// applying back-pressure to the reserve. Measured: with a 100s TTL and ten turns 60s apart,
		// the probe kept a frozen decision alive 600s in.
		//
		// One extra lookup on rare content: this branch is reached only for content the agent
		// actually expanded, not on the hot path.
		if store.Peek(c.Store, frozenKey(c.Session, comp, contentKey(content))) {
			expandFlips.Add(1)
		}
		return nil, 0, false
	}
	repl, ok := c.Store.Get(frozenKey(c.Session, comp, contentKey(content)))
	if !ok {
		frozenMisses.Add(1)
		return nil, 0, false
	}
	frozenHits.Add(1)
	rs := string(repl)
	saved := schema.TextTokens(content) - schema.TextTokens(rs)
	if saved <= 0 {
		return nil, 0, false
	}
	keys := expand.ParseMarkers(rs)
	if len(keys) == 0 {
		// A REPLAY WITH NO MARKERS IS A DEGRADED-MODE REPLAY, and it has to say so.
		//
		// Under marker_mode summary/off nothing was stashed, so the frozen replacement carries no
		// <<cg:HASH>> to parse and this returns no cache keys — while still shrinking the message.
		// components/pipeline.go reverts exactly that combination ("dropped content without
		// stashing a cache_key") unless rep.Irreversible says the loss was chosen.
		//
		// The turn that MADE the decision sets it, through commitMark's non-full branch. Every
		// later turn replays it through here and did not, so from turn 2 onward a summary-mode
		// offloader had its whole component reverted and the transcript sent verbatim — a
		// full-suffix cache write at ~11.5x the read price, on every turn, for the rest of the
		// session. Measured on a two-turn mask fixture: turn 1 Irreversible=true, turn 2
		// Irreversible=false with the message rewritten and no keys returned.
		//
		// The blanket flag cannot mask a FULL-mode bug: every freeze() site is downstream of a
		// tryMark/commitMark pair, so a full-mode frozen replacement always carries a marker and
		// len(keys) == 0 implies a degraded mode.
		rep.Irreversible = true
	}
	for _, k := range keys {
		// Refresh the stashed original for expand. A key already present is always retained
		// (see store.Stasher), so a false answer means this replayed decision's payload had
		// already left the store: the marker about to go out is DANGLING. The replacement
		// bytes are replayed anyway — declining would flip an already-cached message and
		// cannot un-send the marker — and commitRefresh counts it as stash_missing, which is
		// the counter for a broken promise. It used to increment stashRefusals, the counter
		// whose whole operator-facing meaning is "nothing became irreversible".
		commitRefresh(c, rep, markerFull, k, content)
	}
	schema.SetMessageText(m, rs)
	return keys, saved, true
}

// repairLostFreeze reports whether an offloader may compact this message even though the
// cache-tail gate would forbid it, because a freeze for it was established and then lost.
// Re-deriving reproduces the bytes the provider already cached; NOT re-deriving is what
// flips the representation and re-writes the suffix. The caller's own never-worse and
// skipReduce guards still apply, so this only ever LIFTS the depth restriction.
//
// ONLY safe for offloaders whose replacement is a pure function of (content, config):
// mask and failed_run build `prefix + headPeek(content) + Marker(sha256(content))`, which
// is position-independent — their windows (keep_recent, runs[:len-1]) gate WHETHER the
// component considers a message, never WHAT bytes it emits, and config cannot drift
// mid-session (no hot reload; a restart wipes the store with it).
//
// It is deliberately NOT offered to extract_llm. That replacement is a SAMPLED model
// output (cheapmodel sends no temperature/seed), so re-deriving may emit different bytes
// at depth — and the trade does not work even ignoring that: if the bytes differ, the
// suffix is cache-written either way, so the repair branch pays a model call for nothing.
// A lost extract_llm decision therefore just declines, like any other tail-gated miss.
func repairLostFreeze(c *components.Ctx, comp, content string) bool {
	return frozenLost(c, frozenKey(c.Session, comp, contentKey(content)))
}

// Freeze-replay counters: how often a replay landed vs found nothing. Cache-write is the
// largest cost line on long-horizon traffic and a lost freeze is the mechanism that
// produces it, so the store counts the drops and the repairs (a re-Put of a dropped
// frozen key) itself — exactly once each, regardless of how many turns observe them —
// while these two count the replay path. /stats reports all of them together.
var (
	frozenHits   atomic.Int64
	frozenMisses atomic.Int64
)

// FrozenStats returns the cumulative freeze-replay hits and misses since process start.
// Exported for the host's /stats, which pairs them with the store's drop/repair counts.
func FrozenStats() (hits, misses int64) { return frozenHits.Load(), frozenMisses.Load() }

// expandFlips counts turns where an ESTABLISHED compaction was abandoned because the agent had
// expanded that content: a frozen decision existed, so the provider is holding the compacted bytes,
// and this turn sends the original in full at the same position.
//
// That costs a cache-write of the whole suffix at ~11.5x a read — the exact cost the cache-tail
// gate exists to avoid everywhere else — and it was undocumented, uncounted and invisible: no
// counter distinguished "the prefix flipped because the agent expanded" from any other cache-write,
// so an operator could not see it and a benchmark could not attribute it (#201).
//
// It is a deliberate cost, not a bug. Re-compacting would bounce the agent straight into another
// expand, and one cache-write is cheaper than an unbounded expand loop — which is why cg:keep:
// exists. Counting it makes the trade visible instead of assumed.
//
// ONE PER TURN PER MESSAGE, not one per distinct content: every later turn re-sends the same
// original and re-observes the same abandonment, so this grows with turn count. Only the FIRST is
// a real cache-write — after that the provider has cached the full form — so read it as "expansion
// is costing prefix churn in this deployment", not as a count of cache-writes. Distinct content is
// what kept_verbatim_after_expand's per-component gate approximates.
//
// AND ONE EVENT, not every expand-induced cache-write. This is its only increment site: a replay
// declined because the content was expanded. summarize has a sibling that is NOT counted here —
// trimSpanForKeptVerbatim shortens the span to protect expanded content, which can invalidate a
// checkpoint whose boundary reached past the new end, and re-summarizing emits different summary
// text at a fixed prefix position. Same class of cost, correct trade, deliberately uncounted:
// a second increment site changes what this number means and wants its own decision.
var expandFlips atomic.Int64

// ExpandPrefixFlips returns how many times a replay declined because the agent had expanded content
// that WAS compacted before. Non-zero means expansion is re-writing cached prefixes; see
// expandFlips for why it is per turn per message rather than per distinct content.
func ExpandPrefixFlips() int64 { return expandFlips.Load() }

// contentKey is a marker/whitespace-insensitive content hash (shared with extract's
// result cache), so the same output re-sent across turns maps to one frozen decision.
func contentKey(s string) string { return extract.ContentKey(s) }

// --- Kept-verbatim (expanded content) -------------------------------------
//
// When the agent expands an offloaded output, re-compacting it on the next turn would
// just make the agent expand it again — an expand loop (wasted round-trips + cache
// churn). The expand handler marks the restored content's key kept-verbatim so the
// offloaders leave it alone thereafter.

// keptKey is the session-scoped mark: cg:keep:<session>:<contentkey> (#175). The mark stops ONE
// session's expand loop, so it must not exempt the same bytes in another session. Nothing parses
// the key: the session part may hold ":" (a scoped id is tenant:base, and an explicit id may hold
// one too), so the key is only ever built and looked up whole.
//
// There is no read of the pre-#175 shape (cg:keep:<contentkey>). Since #1097 the mark can outlive
// the process (session state on disk) and a tenant pipeline rebuild (store.CarryPrefix), but both
// copy only marks written in the new shape, because the new shape is the only one that was ever
// written after #175. Reading the old shape would only keep the cross-session exemption alive for
// no gain.
func keptKey(session, ck string) string { return store.KeptPrefix + session + ":" + ck }

// MarkKeptVerbatim records that this session expanded this original content, so it must not be
// re-compacted in this session (keyed by session and content hash). Exported for the proxy's
// expand loop, which has the restored original but not the offload Ctx.
//
// An empty session writes NOTHING. A fallback to a global key would bring the cross-session leak
// back through the default path.
func MarkKeptVerbatim(st store.Store, session, original string) {
	if session == "" {
		return
	}
	st.Put(keptKey(session, contentKey(original)), []byte{1})
}

// KeptVerbatim reports whether this content has already been marked in THIS session. The expand
// repair reads it to charge a restored original to the dashboard ONCE: the client keeps its own
// copy of the error, so the same repair runs on every later turn, and counting each one drives the
// headline savings arbitrarily negative (ExpandTokens is subtracted from a unique-counted
// total, so the units do not even match).
//
// It is session-scoped like the mark, and that is a choice (#175): the dashboard row is per
// session, so a second session that gets the same bytes back is a second recovery and is charged.
// A global "counted" flag would charge it to the first session only.
func KeptVerbatim(st store.Store, session, original string) bool {
	_, ok := st.Get(keptKey(session, contentKey(original)))
	return ok
}

// isKeptVerbatim is the ONE place every offloader asks "did the agent expand this?" — reapplyFrozen,
// skipReduce, extract_llm, extract_llm_sweep and failed_run all come through here — which is why
// fixed restore (#407) is decided here rather than per component. When the host re-inserts this
// content at a fixed anchor this turn (c.Restored), the answer is no: each offloader then does
// exactly what it did before the expand, so the compacted bytes at the original position are
// replayed unchanged instead of reverting to the full original inside the cached prefix.
// Anything that makes the anchor unusable leaves c.Restored without the key, and the mark below
// applies as it always has.
func isKeptVerbatim(c *components.Ctx, ck string) bool {
	if _, ok := c.Restored[ck]; ok {
		return false
	}
	_, ok := c.Store.Get(keptKey(c.Session, ck))
	return ok
}

// restoredSpanGuard reports whether text is, in either form, an original the host restores at a
// fixed anchor this turn: the full original (its content key), or the compacted message that
// replaced it (it carries that original's marker).
//
// The span removers need it because they are the one place isKeptVerbatim's "no" is wrong. In-place
// offloaders replay a compaction at the original position, which is what keeps the prefix stable;
// summarize REPLACES a span with one new message, so a span covering the original would also cover
// the anchor right after the turn that expanded it, and the inserted copy would lose its place.
// Protecting the original exactly as kept-verbatim did keeps the span ending before it.
func restoredSpanGuard(c *components.Ctx, text string) bool {
	if len(c.Restored) == 0 {
		return false
	}
	if _, ok := c.Restored[contentKey(text)]; ok {
		return true
	}
	for _, id := range c.Restored {
		if strings.Contains(text, expand.Marker(id)) {
			return true
		}
	}
	return false
}

// skipReduce reports whether an offloader must leave this content untouched: it
// already carries an offload marker (reducing again would double-compact and can
// orphan the earlier stash), or the agent expanded it and re-compacting would just
// trigger another expand — a per-turn bounce loop. Every offloader consults this on
// each candidate so the kept-verbatim / never-double-reduce guarantees hold uniformly.
// It returns WHICH of the two, because the caller publishes it as a gate and the two reasons want
// opposite readings (#201). "Already carries a marker" is benign — that content is already
// compacted, and nothing about this turn changes. "The agent expanded it" is an established
// compaction being abandoned: from this turn on the original goes upstream in full at its own
// position, which is a change inside the provider's cached prefix.
//
// They shared the label `marker_or_kept_verbatim` at eight of eleven sites while three offloaders
// (extract_sweep, extract_llm, failed_run) already raised `kept_verbatim_after_expand` for exactly
// the same condition. Gates reach /stats per component, so that was a published counter reporting
// both a benign outcome and a real cost — and a published experimental figure was corrected twice
// off it before anyone noticed the label was the problem. Same rule as #200 and #188.
func skipReduce(c *components.Ctx, content string) (gate string, skip bool) {
	// Marker first: content that already carries one was compacted by some component, and asking
	// the store about kept-verbatim would be a wasted Get on the common path.
	if expand.HasPlaceholder(content) {
		return GateAlreadyMarked, true
	}
	if isKeptVerbatim(c, contentKey(content)) {
		return GateKeptVerbatim, true
	}
	return "", false
}

// The two gate labels skipReduce distinguishes, named constants because eleven offloaders raise
// them and a typo in one would silently split a counter in two.
const (
	// GateAlreadyMarked: this content already carries an offload marker, so reducing again would
	// double-compact and can orphan the earlier stash. Benign — nothing flips.
	GateAlreadyMarked = "already_marked"
	// GateKeptVerbatim: the agent expanded this content, so it must not be re-compacted (that
	// would bounce it straight into another expand). The turn this first appears is the turn the
	// message reverts to its full form inside the cached prefix — see ExpandPrefixFlips.
	GateKeptVerbatim = "kept_verbatim_after_expand"
)

// --- Stash ownership (scoping GET /expand by session) ----------------------
//
// A rewind stash is keyed by a content HASH, which is global (the same content in two
// sessions hashes the same). The model-driven expand loop is inherently same-session (a
// request only ever contains markers minted from its own content), but the management
// GET /expand endpoint takes an arbitrary id — so without a scope check any client that
// reaches the proxy could fetch another session's stashed original. We record, per
// (session, key), that this session stashed that key, and GET /expand only resolves a
// key the caller's session actually owns.

func ownerKey(session, key string) string { return store.OwnPrefix + session + ":" + key }

// recordOwner marks that this session stashed key (no-op for empty key / summary-off).
func recordOwner(c *components.Ctx, key string) {
	if key != "" {
		c.Store.Put(ownerKey(c.Session, key), []byte{1})
	}
}

// OwnsKey reports whether session stashed key. Exported for the proxy's GET /expand
// handler to scope retrieval to the caller's session (prevents cross-session/tenant
// disclosure of offloaded originals). Returns false when either is empty.
func OwnsKey(st store.Store, session, key string) bool {
	if session == "" || key == "" {
		return false
	}
	_, ok := st.Get(ownerKey(session, key))
	return ok
}

// sumCheckpoint is the per-session summarize state: the exact summary message
// text produced last time (re-emitted verbatim so the prefix stays byte-stable),
// how many leading span messages it subsumed, a hash of that span to prove the
// prefix is unchanged before reusing, and the stash key of the summarized span
// (its original is refreshed in the Store on reuse so expand keeps working).
type sumCheckpoint struct {
	SummaryMsg   string `json:"m"`
	CoveredCount int    `json:"c"`
	CoveredHash  string `json:"h"`
	Key          string `json:"k"`
	// Reserved marks a cache_aware_summarizer checkpoint commissioned under cache_state:
	// pre_expiry that has not yet been spliced into any forwarded body. It is cache_aware_
	// summarizer's own field, in a struct this file shares with summarize (same store key
	// namespace, sumKey(convKey(c))) — summarize never sets it, and cache_aware_summarizer
	// never sets it for its own cache_state: any, so a zero value here always means "apply
	// immediately", exactly as both components behaved before this field existed. See
	// cache_aware_summarizer.go's own package comment on the two cache-state modes, and
	// cacheAwareApplyPhase for how a Reserved checkpoint graduates.
	Reserved bool `json:"reserved,omitempty"`
	// CallID is the id (components.ModelCall.ID) of the model call that wrote this summary, so a request that
	// splices it can name that call (components.Report.AppliedCall). "" for summarize's own checkpoints and for
	// a checkpoint written before this field existed.
	CallID string `json:"call,omitempty"`
	// ReserveTokens is schema.TextTokens(SummaryMsg) measured at commit time, when Reserved is
	// true — 0 for every non-reserve checkpoint and for one written before this field existed.
	// Feeds cg.summary.reserve_written/.reserve_used (events.md §6.9.1, context-guru#1910): a
	// later turn that finds a Reserved checkpoint reports this as reserve_written, and again as
	// reserve_used on the turn that graduates it.
	ReserveTokens int `json:"rtok,omitempty"`
	// ReserveCommittedAtUnix is time.Now().Unix() at the moment this reserve was committed, 0 for
	// every non-reserve checkpoint and for one written before this field existed. Feeds
	// cg.summary.reserve_age_s — see reserveAgeS, which turns 0 into "no age", never a 0 or
	// epoch-based age (back-compat for a checkpoint persisted before this field existed).
	ReserveCommittedAtUnix int64 `json:"rcau,omitempty"`
}

// reserveAgeS returns cp's reserve age in seconds as of now, for cg.summary.reserve_age_s. ok is
// false when cp carries no commit time (not a reserve, or a checkpoint written before
// ReserveCommittedAtUnix existed) — the caller must then leave reserve_age_s absent, never report
// a 0 or epoch-based age.
func (cp sumCheckpoint) reserveAgeS(now time.Time) (age int, ok bool) {
	if cp.ReserveCommittedAtUnix <= 0 {
		return 0, false
	}
	age = int(now.Unix() - cp.ReserveCommittedAtUnix)
	if age < 0 {
		age = 0
	}
	return age, true
}

func sumKey(conv string) string { return store.SumPrefix + conv }

// eraseStillSafe reports whether it is still safe to write for the session whose erase state
// `before` snapshots — true when st has no EraseWatcher capability (nothing to check: the same
// relaxation PutStash and StashRoom already use for a store without their own optional
// capability) or when nothing has changed since `before`. Both callers of commitAsyncSummary's
// async work (startAsyncSummary in summarize_async.go and cache_aware_async.go, and
// commissionSync's synchronous call) use it to gate the deferred usage record as well as the
// commit itself: a write refused because of an erase must not leave a usage row behind either —
// context-guru#1572 finding 2, and the gap in its first fix (#1801 review, finding 3).
func eraseStillSafe(st store.Store, before store.EraseSnapshot, hasGen bool) bool {
	if !hasGen {
		return true
	}
	after, ok := store.EraseSnapshotOf(st)
	return ok && !store.EraseChanged(before, after)
}

// convKey is the key of the ONE conversation a request continues: its thread, not its session
// (#430). A Claude Code session holds many threads (the main agent, each subagent, each fork), and
// each thread is its own message list with its own provider cache entry (#423). Keyed by session,
// one thread's summary checkpoint was offered to every thread of the session, one thread's
// commission in flight blocked the others, and a committed summary on a subagent took the keep-alive
// substitute away from the main thread. The summary checkpoint, the single-flight registry and the
// cold-deferral registry all key by it. The primary thread keys by the bare session, so a
// single-thread session keeps the keys, and the checkpoints, it had before threads existed.
//
// Deferred billing (deferUsage, takeDeferredUsage) stays per SESSION on purpose: it only has to land
// on some later request of the session, and keyed by thread a subagent that never sends again would
// keep its summary call's cost off every row.
func convKey(c *components.Ctx) string { return thread.Key(c.Session, c.Thread) }

// parentConvKey is the conversation key of the thread this request's NEW thread continues
// (Ctx.ThreadParent), or ok=false when it continues none. Set only on a new thread's first
// request: the one request whose own checkpoint key is still empty.
func parentConvKey(c *components.Ctx) (string, bool) {
	if c == nil || !c.ThreadInherits {
		return "", false
	}
	k := thread.Key(c.Session, c.ThreadParent)
	return k, k != convKey(c)
}

// loadCheckpoint reads the thread's own checkpoint. On a new thread's first request that has none,
// it reads the PARENT's, read-only. A side request (a title, a quota check, an end-of-turn note) or
// a fork carries the parent's prefix, and the provider cached that prefix with the parent's summary
// spliced in; splicing the same summary lets the new thread read that cache instead of re-writing
// the whole unsummarized history. Every write goes to the thread's own key (saveCheckpoint), so the
// parent's checkpoint is never changed. The span-hash check on every reuse still refuses a splice
// whose covered span this request does not carry.
func loadCheckpoint(c *components.Ctx) (sumCheckpoint, bool) {
	b, ok := c.Store.Get(sumKey(convKey(c)))
	if !ok {
		if pk, has := parentConvKey(c); has {
			b, ok = c.Store.Get(sumKey(pk))
		}
	}
	if !ok {
		return sumCheckpoint{}, false
	}
	var cp sumCheckpoint
	if json.Unmarshal(b, &cp) != nil {
		return sumCheckpoint{}, false
	}
	return cp, true
}

// sideRequest reports a tool-less request that starts a new thread on another thread's prefix: a
// Claude Code title, quota check or end-of-turn note. Such a request may splice its parent's
// checkpoint (loadCheckpoint) but must never pay for a summary. Its thread id is new on every side
// request, so a summary commissioned under it is never reused. Before #430 the session-wide
// in-flight guard also stopped it from commissioning beside the main thread; with per-thread keys
// nothing else does.
func sideRequest(c *components.Ctx) bool {
	return c != nil && c.ThreadInherits && !c.DeclaresTools
}

// adoptParentCheckpoint gives a new inheriting thread a COPY of its parent's checkpoint, under the
// thread's own key. Ctx.ThreadInherits is set only on the thread's first request, so without a copy
// the thread's second request would find no checkpoint, send the unsummarized history, and re-write
// the prefix its first request read from cache.
//
// Only a thread that declares tools gets a copy: a fork or a rewind of the main agent, which goes on
// for more turns. A tool-less side request is one request long, so it reads the parent's checkpoint
// read-only (loadCheckpoint) and stores nothing. Since #469 every Claude Code side request is a
// thread of its own, and a copy for each would fill the Store with checkpoints nothing reads again.
func adoptParentCheckpoint(c *components.Ctx) {
	if c == nil || c.Store == nil || !c.DeclaresTools {
		return
	}
	pk, ok := parentConvKey(c)
	if !ok {
		return
	}
	own := sumKey(convKey(c))
	if store.Peek(c.Store, own) {
		return
	}
	if b, ok := c.Store.Get(sumKey(pk)); ok {
		c.Store.Put(own, append([]byte(nil), b...))
	}
}

func saveCheckpoint(c *components.Ctx, cp sumCheckpoint) {
	if b, err := json.Marshal(cp); err == nil {
		c.Store.Put(sumKey(convKey(c)), b)
	}
}

// spanHash is a stable content hash of a message span, used to confirm the
// covered prefix is unchanged on a later turn before reusing the summary.
//
// A thin wrapper around components.SpanHash, which is exported so the body stash (bodystash.Stash) can compute
// the identical hash when answering components.PrefixCoverage.CoversSpan — see that interface's
// own doc comment. Kept as a package-private name here rather than switched to the exported one
// at every call site, so this package's many callers do not all have to change at once.
func spanHash(span []bschemas.ChatMessage) string {
	return components.SpanHash(span)
}

// spanHashMatches is how a span is compared with a STORED spanHash: it also accepts the hash an
// earlier version wrote (components.SpanHashMatches, #783), so an upgrade does not make every
// standing checkpoint read as a different conversation.
func spanHashMatches(span []bschemas.ChatMessage, want string) bool {
	return components.SpanHashMatches(span, want)
}
