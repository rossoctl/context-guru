// Package cachecause classifies a cache miss: why one request failed to read the cache entry its
// previous request of the same thread wrote. It is a library package: it never imports proxy or
// dash. See CLAUDE.md, "What goes in the proxy" -- a host (the proxy, Cortex, the bifrost adapter)
// would otherwise have to copy this decision to label a miss the same way.
//
// It knows only plain facts (hashes, counts, flags, token counts) that a host reads off its own
// request and hands in; it reads no provider wire format and no dash.Event.
package cachecause

import (
	"context"
	"time"

	"github.com/rossoctl/accountant"

	"github.com/rossoctl/context-guru/models"
)

// Cache-miss attribution buckets. ColdStart is NOT a failure: the first request of a session, or
// the first for a given model, has nothing to hit. TTL wins ties against PrefixChange -- a prefix
// that changed after the cache had already expired was not the cause.
const (
	CacheHit          = "hit"
	CacheColdStart    = "cold_start"
	CacheTTLExpiry    = "ttl_expiry"
	CachePrefixChange = "prefix_change"
	CacheUnknown      = "unknown"
)

// Cache-miss causes (requests.cache_miss_cause). cache_miss_reason keeps its five values for old
// readers. The cause says WHAT changed, and it comes from a comparison with the previous request
// of the same thread (see PrefixFacts), never from a guess. Only the first cause that applies is
// stored, in this order.
const (
	// CauseModelChanged: the thread switched model. Each model has its own cache.
	CauseModelChanged = "model_changed"
	// CauseCompactionAfterRewrite: the agent sent an unmodified request (bypass) after
	// context-guru had rewritten earlier turns of the thread. The cache holds the rewritten
	// history. The bypass forwards the original, so the prefix differs.
	CauseCompactionAfterRewrite = "compaction_after_rewrite"
	// CauseBypassFlip: bypass turned on or off with no earlier rewrite to explain it.
	CauseBypassFlip = "bypass_flip"
	// CauseToolsChanged: the tool declarations differ (digest, or count when no digest).
	CauseToolsChanged = "tools_changed"
	// CauseSystemChanged: the system prompt differs (hash, or block count when no hash).
	CauseSystemChanged = "system_changed"
	// CauseEffortChanged: reasoning effort, thinking mode or thinking budget differs.
	CauseEffortChanged = "effort_changed"
	// CauseConcurrent: nothing measured changed and the previous request began less than
	// ConcurrentGapMs ago. A cache entry is readable only after the first response starts, so
	// parallel sub-agent requests miss. The reason is "unknown", not "prefix_change".
	CauseConcurrent = "concurrent"
	// CauseFirstOnModel: no successful earlier request of the thread ran this model, and the
	// request is short or an earlier one failed. It is not stored as a cause: the reason is
	// cold_start. The caller returns it so Attribute agrees with the thread facts.
	CauseFirstOnModel = "first_on_model"
)

// ConcurrentGapMs is the gap below which an unexplained miss reads as concurrent. Time to first
// byte on these models is a few seconds, and the cache entry exists only after it.
const ConcurrentGapMs = 5000

// ShortFirstMessages is the largest message count of a request that counts as a short first
// request on a model (see CauseFirstOnModel).
const ShortFirstMessages = 2

// PrefixFacts is what one request tells us about its cache prefix, as hashes, counts and flags.
// No request body is in it.
type PrefixFacts struct {
	Model        string
	DeclDigest   string // tool_declarations.digest; "" when the inventory was not read
	Tools        int
	SystemHash   string // "" when the system prompt was not read
	SystemBlocks int
	Effort       string
	Thinking     string
	Budget       int
	Bypassed     bool
	// Messages is the message count of the request. 0 means it was not read.
	Messages int
	// PromptTokens is the request's whole prompt: fresh input + cache read + cache write.
	// A token count, so metadata only. 0 means the usage block was not read.
	PromptTokens int64
	// Rewrote says the host shortened this request (tokens_after < tokens_before).
	Rewrote bool
	// TS is the request time in epoch ms.
	TS int64
	// RewroteEarlier is sticky: some earlier, non-bypassed request of the thread was rewritten,
	// so the provider cache holds a history that differs from the original one.
	RewroteEarlier bool
	// OneHour says the provider BILLED the WHOLE write of this request at the one-hour tier
	// (cache_write_1h >= cache_write > 0), not that the request asked for it. A mixed write (a
	// 1h head over a 5m tail) is not one-hour: its tail dies in five minutes. A request that
	// wrote nothing keeps the tier of the previous same-model request. Metadata only: a token
	// count.
	OneHour bool
	// NoWrite says the request wrote no cache, so it read an existing entry and left its tier as is.
	NoWrite bool
}

// differs is true when both hashes are known and unequal. An unread hash is no evidence.
func differs(a, b string) bool { return a != "" && b != "" && a != b }

// PrefixChangeCause compares two consecutive requests of one thread. The first difference wins,
// in the order of the Cause* constants. Both requests are on one model (the caller picks them so;
// a model switch is named by the caller, as CauseModelChanged). "" means nothing measured
// differed.
func PrefixChangeCause(prev, cur PrefixFacts, sinceLastMs int64) string {
	switch {
	case cur.Bypassed && (prev.RewroteEarlier || prev.Rewrote):
		return CauseCompactionAfterRewrite
	case cur.Bypassed != prev.Bypassed:
		return CauseBypassFlip
	case prev.Tools != cur.Tools || differs(prev.DeclDigest, cur.DeclDigest):
		return CauseToolsChanged
	case prev.SystemBlocks != cur.SystemBlocks || differs(prev.SystemHash, cur.SystemHash):
		return CauseSystemChanged
	case prev.Effort != cur.Effort || prev.Thinking != cur.Thinking || prev.Budget != cur.Budget:
		return CauseEffortChanged
	case sinceLastMs >= 0 && sinceLastMs < ConcurrentGapMs:
		return CauseConcurrent
	}
	return ""
}

// Attribute buckets a request's cache behavior. seenSession/seenModel say whether the host has
// already seen a request for this session / this model -- the first of either is a COLD START,
// which is not a failure and must never be reported as a bust. TTL wins ties: a prefix that
// changed after the entry had already expired was not the cause.
//
// cause is the measured difference from the thread's previous request (PrefixChangeCause): ""
// when nothing differed. A miss with no measured difference is "unknown", not "prefix_change".
//
// prevPromptTokens is that previous same-model request's whole prompt (fresh input + cache read +
// cache write), 0 when none is known. A read alone is not a hit: a client that keeps the system
// prompt and tools under a separate breakpoint can send a request that re-wrote the rest of the
// prompt and still reads a large token count. A PARTIAL read -- under half the previous prompt,
// with more written than read -- re-wrote most of the prompt, so it is a miss and takes the chain
// below like any other.
func Attribute(seenSession, seenModel bool, sinceLastMs, ttlMs int64, cause string, cacheRead, cacheWrite, prevPromptTokens int64) (reason, outCause string) {
	partialRead := prevPromptTokens > 0 && cacheRead*2 < prevPromptTokens && cacheWrite > cacheRead
	switch {
	case cacheRead > 0 && !partialRead:
		return CacheHit, ""
	case !seenSession || !seenModel || cause == CauseFirstOnModel:
		return CacheColdStart, ""
	case ttlMs > 0 && sinceLastMs > ttlMs:
		return CacheTTLExpiry, ""
	case cause == "":
		return CacheUnknown, ""
	case cause == CauseConcurrent:
		return CacheUnknown, cause
	case cacheWrite <= 0:
		// Nothing was written, so no prefix was re-created: a changed prefix would have
		// written it. A failed request or one with no usage lands here.
		return CacheUnknown, ""
	default:
		return CachePrefixChange, cause
	}
}

// HostMissReason maps Attribute's own reason to cache.host_miss_reason's wire form (issue #1912,
// accountant/events §6.8): a hit sends no attribute at all (""), so does an uncomputed reason
// ("", for example the dashboard is off or AttributeCache never ran); the four miss reasons
// (cold_start, ttl_expiry, prefix_change, unknown) pass through unchanged. Attribute returns
// nothing else today, but a value this function does not recognize still reads as unknown, never
// a guess. This is dashboard-only: see proxy/dashcapture.go, the only caller of Attribute.
func HostMissReason(reason string) string {
	switch reason {
	case "", CacheHit:
		return ""
	case CacheColdStart, CacheTTLExpiry, CachePrefixChange, CacheUnknown:
		return reason
	default:
		return CacheUnknown
	}
}

// MissCause maps a stored reason/cause pair to the shared metrics spec's set: ttl_expiry,
// prefix_change, model_changed, compaction_after_rewrite, bypass_flip, concurrent, unexplained,
// cold_start, other. A hit is not a miss. tools, system and effort changes all change the cached
// prefix, so they are prefix_change. unexplained is a miss that wrote cache tokens while the
// comparison with the previous request found no difference. A miss with nothing to compare with
// (the first of a live thread after a restart) is other: the caller does not guess. A miss that
// wrote nothing re-created no prefix: it stays other, and its miss cost is zero.
func MissCause(reason, cause string, prefixCompared bool, cacheWrite int64) (string, bool) {
	switch reason {
	case CacheHit, "":
		return "", false
	case CacheColdStart:
		return "cold_start", true
	case CacheTTLExpiry:
		return "ttl_expiry", true
	}
	switch cause {
	case CauseModelChanged:
		return "model_changed", true
	case CauseCompactionAfterRewrite:
		return "compaction_after_rewrite", true
	case CauseBypassFlip:
		return "bypass_flip", true
	case CauseToolsChanged, CauseSystemChanged, CauseEffortChanged:
		return "prefix_change", true
	case CauseConcurrent:
		return "concurrent", true
	}
	if reason == CacheUnknown && cause == "" && prefixCompared && cacheWrite > 0 {
		return "unexplained", true
	}
	return "other", true
}

// MissCostUSD is the avoidable write premium (docs/metrics/spec.md 5.4): what the written prefix
// cost above a read of the same tokens. Each write tier is priced at its own rate, as the bill is:
// a 5-minute token pays (5-minute write rate - read rate), and a token billed at the 1-hour tier
// (cacheWrite1h, a part of cacheWrite) pays (1-hour write rate - read rate). Each part is never
// below zero. Output and fresh input are not in it: a hit would have paid them too. It is zero for
// a model with no price or no write. A tier rate the price leaves blank is the model's standard
// multiple of its input rate, as Price.Resolved fills it.
func MissCostUSD(ctx context.Context, prices models.Pricer, model string, at time.Time, freshInput, cacheRead, cacheWrite, cacheWrite1h int64) float64 {
	if prices == nil || cacheWrite <= 0 {
		return 0
	}
	p, ok := prices.Price(ctx, model)
	if !ok {
		return 0
	}
	size := models.PromptTokens(freshInput, cacheRead, cacheWrite)
	w1h := min(max(cacheWrite1h, 0), cacheWrite)
	// Each part is priced at its own write tier (accountant.MissCost): never below zero, at the
	// rates of the request's own prompt size.
	m5, _ := accountant.MissCost(accountant.MissInput{Model: model, At: at, Prefix: cacheWrite - w1h, PromptTokens: size}, models.OnePrice{Model: model, Price: p})
	m1h, _ := accountant.MissCost(accountant.MissInput{Model: model, At: at, Prefix: w1h, PromptTokens: size, OneHour: true}, models.OnePrice{Model: model, Price: p})
	return m5 + m1h
}
