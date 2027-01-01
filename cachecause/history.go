package cachecause

import "sync"

// DefaultHistoryKeys bounds History the same way modes.DefaultMaxKeys bounds the pipeline's
// cached-prefix tracker: a per-thread map must not grow without limit. cachecause does not
// import modes (this package has no other reason to depend on it), so the bound is its own
// small constant, not modes.DefaultMaxKeys, but the number and the reasoning are the same: one
// busy session holds one entry per subagent and per side request, and a few thousand entries of
// a few dozen bytes each is well under a megabyte.
const DefaultHistoryKeys = 4096

// History is the per-thread record Attribute needs to compare one request with the thread's
// previous one: whether this thread and this model have been seen before, and the previous
// same-model request's own PrefixFacts. It holds no content and no provider or client identity —
// the caller derives one thread key itself (for example thread.Key(session, threadID)) and hands
// it in; History reads and writes that key's state as one atomic step under one lock, so two
// concurrent requests of the same thread cannot race each other's view of "seen".
//
// This is the shared, host-generic home issue #1912 asks for: a dashboard-off proxy and Cortex
// can both keep one of these and get the same cache.host_miss_reason verdict a dashboard-on
// proxy already gets from dash.Recorder.ObservePrefix (issue #1398). It is deliberately a SMALLER
// store than ObservePrefix keeps: no parent/fork inheritance, no cross-session alias widening,
// and no restart-grace seed read from a database (dash's seedTier/SeedSessions). None of those
// three are generic across hosts — they depend on the dashboard's own store or its own keep-alive
// bookkeeping — so they stay exactly where they are, for the dashboard-on path, which keeps
// reading from dash.Recorder unchanged. A later PR can move more of ObservePrefix's behavior in
// here once a second host actually needs it; see context-guru#1912.
//
// A process restart clears History like any in-memory map: the next request of an old thread
// reads as cold_start (Attribute's seenSession=false path), never as a guess about whether the
// provider's own entry is still warm. That is a deliberate simplification over ObservePrefix's
// restart grace, made because the grace needs exactly the database-backed seed this package does
// not have. See the PR that added this file for the alternative (reading "unknown" instead).
type History struct {
	mu sync.Mutex
	// facts holds each thread key's latest COMMITTED request (any model), and, under
	// key+"\x00"+model, that thread's latest committed request on that one model.
	facts map[string]PrefixFacts
	// seenModel says a thread key + model combination has had at least one committed request.
	// Kept apart from facts's own presence check so Observe can read "seen" before it writes
	// this request's own facts over it.
	seenModel map[string]bool
	max       int
	order     []string // thread keys, oldest first; bounds facts/seenModel together (evictLocked)
}

// NewHistory returns an empty History. maxKeys <= 0 uses DefaultHistoryKeys.
func NewHistory(maxKeys int) *History {
	if maxKeys <= 0 {
		maxKeys = DefaultHistoryKeys
	}
	return &History{facts: map[string]PrefixFacts{}, seenModel: map[string]bool{}, max: maxKeys}
}

// Observe compares cur with key's previous committed request on the SAME model and returns
// Attribute's own inputs:
//
//   - cause: one of the Cause* constants (PrefixChangeCause's result, or CauseFirstOnModel on a
//     short or failed first request on this model), or "" when nothing differed or there is
//     nothing to compare with.
//   - sinceLastMs: the time since that same-model request; -1 when there is none.
//   - seenSession: key has any committed request at all (any model).
//   - seenModel: key has a committed request on cur.Model.
//   - prevPromptTokens, prevOneHour: that same-model previous request's own facts, 0/false when
//     there is none.
//
// commit says whether cur becomes key's new baseline. A failed request must not: its facts would
// then stand in for the last request that really reached the cache. Call it once per request, in
// request order, with one key per thread.
//
// Unlike dash.Recorder.ObservePrefix, Observe takes a single thread key with no parent/fork
// inheritance and no cross-session alias — a host that needs those keeps using the dashboard's
// own Recorder.
func (h *History) Observe(key string, cur PrefixFacts, commit bool) (cause string, sinceLastMs int64, seenSession, seenModel bool, prevPromptTokens int64, prevOneHour bool) {
	if h == nil {
		return "", -1, false, false, 0, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	perModel := key + "\x00" + cur.Model
	prev, same := h.facts[perModel]
	_, hadAny := h.facts[key]
	seenSession, seenModel = hadAny, h.seenModel[perModel]
	if commit {
		h.evictLocked(key)
		h.facts[key] = cur
		h.facts[perModel] = cur
		h.seenModel[perModel] = true
	}
	switch {
	case same:
		gap := cur.TS - prev.TS
		return PrefixChangeCause(prev, cur, gap), gap, seenSession, seenModel, prev.PromptTokens, prev.OneHour
	case hadAny && cur.Messages > 0 && cur.Messages <= ShortFirstMessages:
		return CauseFirstOnModel, -1, seenSession, seenModel, 0, false
	case hadAny:
		return CauseModelChanged, -1, seenSession, seenModel, 0, false
	}
	return "", -1, seenSession, seenModel, 0, false
}

// evictLocked makes room for a new thread key, FIFO, when key is not already tracked and the
// store is at its bound. It removes the oldest key's own entry and every per-model entry under
// it (a linear scan of facts, bounded by how many models one thread has run, which is small).
// Simpler than modes.Tracker's least-recently-used rule on purpose: this store answers a cache
// attribution question, not a cached-prefix boundary, so evicting a still-active thread a little
// early costs that one request a coarser verdict (cold_start instead of a real comparison), never
// a wrong rewrite.
func (h *History) evictLocked(key string) {
	if _, ok := h.facts[key]; ok {
		return // already tracked; only new model variants of a known thread grow past this point
	}
	if len(h.order) >= h.max {
		oldest := h.order[0]
		h.order = h.order[1:]
		h.dropThreadLocked(oldest)
	}
	h.order = append(h.order, key)
}

func (h *History) dropThreadLocked(key string) {
	delete(h.facts, key)
	prefix := key + "\x00"
	for k := range h.facts {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			delete(h.facts, k)
		}
	}
	for k := range h.seenModel {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			delete(h.seenModel, k)
		}
	}
}
