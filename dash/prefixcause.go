package dash

import (
	"github.com/rossoctl/context-guru/cachecause"
	"github.com/rossoctl/context-guru/keepalive"
	cglifecycle "github.com/rossoctl/context-guru/lifecycle"
	"github.com/rossoctl/context-guru/thread"
)

// FactsOf reads the prefix facts off a captured event.
func FactsOf(e *Event) cachecause.PrefixFacts {
	return cachecause.PrefixFacts{
		TS: e.TS, Model: e.Model, DeclDigest: e.DeclDigest, Tools: e.Tools,
		SystemHash: e.SystemHash, SystemBlocks: e.SystemBlocks,
		Effort: e.ReasoningEffort, Thinking: e.ThinkingMode, Budget: e.ThinkingBudget,
		Bypassed: e.Bypassed, Messages: e.Messages,
		PromptTokens: cglifecycle.BilledTokens(e.FreshInput, e.CacheRead, e.CacheWrite),
		Rewrote:      !e.Bypassed && e.TokensAfter < e.TokensBefore,
		// The head rule (keepalive.HeadLifetimeOneHour): a mixed write (1-hour head, 5-minute tail) lives 1 hour,
		// as the accountant books it. The seed (seedOneHourTiers) reads the same rule.
		OneHour: keepalive.HeadLifetimeOneHour(e.CacheWrite, e.CacheWrite1h, false), NoWrite: e.CacheWrite == 0,
	}
}

// ObservePrefix compares cur with the thread's previous request of the SAME model, and returns:
//
//   - cause: one of the cachecause.Cause* constants, or "" when nothing differed or there is
//     nothing to compare with. The caller uses it only on a miss.
//   - gapMs: the time since that same-model request, the figure the TTL test must use. A cache
//     entry belongs to one model, so a request on model B in between does not refresh model A's
//     entry. -1 means the thread has no same-model request: the entry never existed, so no TTL
//     can have expired it.
//   - lastWasSame: the thread's latest committed request ran this model, so a keep-alive ping
//     after it refreshed this model's entry (see entryAgeMs).
//   - known: false when the thread has no facts at all. The caller then keeps the gap it
//     measured itself (a restart forgets facts but not recency).
//   - prevOneHour: the billed tier of that same-model previous request's entry (cachecause.PrefixFacts.OneHour).
//     false when unknown, which keeps the five-minute lifetime.
//   - prevPromptTokens: that same-model previous request's whole prompt (fresh input + cache
//     read + cache write), 0 when there is none. AttributeCache uses it to tell a hit that
//     covers the prompt from a partial read (#496).
//
// A thread whose earlier requests were all on another model reads cachecause.CauseModelChanged,
// with two exceptions that read cachecause.CauseFirstOnModel (stored as cold_start). Both are a
// first request on this model, and not a switch the user made:
//
//   - the request is short (1 to cachecause.ShortFirstMessages messages). Claude Code sends small
//     helper requests on another model; they are not a /model switch.
//   - an earlier request on this model failed. A failed request writes no cache entry, so the
//     next success starts cold. Only a 2xx request counts as "seen" for a model.
//
// commit says whether cur becomes the thread's new baseline. A failed request must not: its
// tools or effort would then stand in for the last request that really reached the cache.
// It must run once per request, in request order, with the key ObserveThread uses. fromThread is
// the thread a new thread inherits from (hasFrom says there is one); it is read only when the
// thread has no facts yet.
func (r *Recorder) ObservePrefix(session, threadID, fromThread string, hasFrom bool, cur cachecause.PrefixFacts, commit bool) (cause string, gapMs int64, known, lastWasSame bool, prevPromptTokens int64, prevOneHour bool) {
	if r == nil {
		return "", 0, false, false, 0, false
	}
	key := thread.Key(session, threadID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastFacts == nil {
		r.lastFacts = map[string]cachecause.PrefixFacts{}
	}
	any := func(k string) (cachecause.PrefixFacts, bool) { f, ok := r.lastFacts[k]; return f, ok }
	perModel := func(k string) string { return k + "\x00" + cur.Model }
	prev, same := any(perModel(key))
	last, hadAny := any(key)
	if !same && !hadAny && hasFrom {
		pk := thread.Key(session, fromThread)
		prev, same = any(perModel(pk))
		last, hadAny = any(pk)
	}
	// A restart forgets lastFacts but SeedSessions reloads the billed tier. Use it only while the
	// thread has no facts at all.
	// The tier is per model, and a fork reads its parent's, as lastFacts does above (#994).
	_, seededTier := r.seedTier[perModel(key)]
	if !seededTier && hasFrom {
		_, seededTier = r.seedTier[perModel(thread.Key(session, fromThread))]
	}
	seededTier = seededTier && !same && !hadAny
	// The thread's latest committed request was on this model, so a keep-alive ping after it
	// refreshed THIS model's entry.
	lastWasSame = hadAny && last.Model == cur.Model
	failedKey := perModel(key) + "\x00failed"
	_, failedSame := any(failedKey)
	if !commit {
		r.lastFacts[failedKey] = cur
	}
	if commit {
		delete(r.lastFacts, failedKey)
		// A bypassed request re-writes the original history into the cache, which ends the
		// effect of an earlier rewrite.
		if cur.NoWrite && same {
			cur.OneHour = prev.OneHour
		} else if cur.NoWrite && seededTier {
			cur.OneHour = true
		}
		cur.RewroteEarlier = same && !cur.Bypassed && (prev.RewroteEarlier || prev.Rewrote)
		r.lastFacts[key] = cur
		r.lastFacts[perModel(key)] = cur
	}
	switch {
	case same:
		gap := cur.TS - prev.TS
		return cachecause.PrefixChangeCause(prev, cur, gap), gap, true, lastWasSame, prev.PromptTokens, prev.OneHour
	case failedSame, hadAny && cur.Messages > 0 && cur.Messages <= cachecause.ShortFirstMessages:
		return cachecause.CauseFirstOnModel, -1, hadAny, false, 0, false
	case hadAny:
		return cachecause.CauseModelChanged, -1, true, false, 0, false
	}
	return "", 0, false, false, 0, seededTier
}
