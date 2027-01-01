package cachecause

import "testing"

// TestHistoryDashboardOffSequence drives History.Observe the way the dashboard-off proxy path
// does (proxy/accountant_wire.go attributeHostMissReason): Observe, then Attribute, then
// HostMissReason. It walks one thread through each of the four miss values plus a hit, and
// checks HostMissReason's wire form at every step (issue #1912).
func TestHistoryDashboardOffSequence(t *testing.T) {
	const ttlMs = int64(300_000) // 5 minutes, like the proxy's default cache lifetime
	h := NewHistory(0)

	step := func(ts int64, bypassed bool, cacheRead, cacheWrite int64) string {
		cur := PrefixFacts{Model: "m", TS: ts, Messages: 5, Bypassed: bypassed}
		cause, gapMs, seenSession, seenModel, prevPromptTokens, _ := h.Observe("thread-1", cur, true)
		reason, _ := Attribute(seenSession, seenModel, gapMs, ttlMs, cause, cacheRead, cacheWrite, prevPromptTokens)
		return HostMissReason(reason)
	}

	// 1. First request of the thread: nothing to compare with.
	if got := step(1_000, false, 0, 100); got != CacheColdStart {
		t.Fatalf("1st request: got %q, want %q (cold_start)", got, CacheColdStart)
	}
	// 2. Second request, well past the TTL, nothing else differs: ttl_expiry wins the tie.
	if got := step(1_000+ttlMs+1, false, 0, 100); got != CacheTTLExpiry {
		t.Fatalf("2nd request: got %q, want %q (ttl_expiry)", got, CacheTTLExpiry)
	}
	// 3. Third request, inside the TTL and past the concurrent gap, with a bypass flip: a real
	// measured difference, so prefix_change.
	third := 1_000 + ttlMs + 1 + ttlMs/2
	if got := step(third, true, 0, 100); got != CachePrefixChange {
		t.Fatalf("3rd request: got %q, want %q (prefix_change)", got, CachePrefixChange)
	}
	// 4. Fourth request, same shape as the third (no flip), still a miss: nothing measured
	// differed, so unknown.
	fourth := third + ttlMs/2
	if got := step(fourth, true, 0, 100); got != CacheUnknown {
		t.Fatalf("4th request: got %q, want %q (unknown)", got, CacheUnknown)
	}
	// 5. Fifth request reads the cache: a hit sends no attribute at all.
	if got := step(fourth+1_000, true, 500, 0); got != "" {
		t.Fatalf("5th request (hit): got %q, want \"\" (no attribute)", got)
	}
}

// TestHistoryObserveNewThreadIsColdStart checks that a brand-new History (the shape a process
// restart leaves behind, since History is an in-memory map) reads a thread's first request as
// cold_start, never as a guess at the provider's own cache state -- the simplification History's
// doc comment chooses over dash.Recorder's database-backed restart grace.
func TestHistoryObserveNewThreadIsColdStart(t *testing.T) {
	h := NewHistory(0)
	cur := PrefixFacts{Model: "m", TS: 1_000_000, Messages: 5}
	cause, gapMs, seenSession, seenModel, prevPromptTokens, _ := h.Observe("restarted-thread", cur, true)
	reason, _ := Attribute(seenSession, seenModel, gapMs, 300_000, cause, 0, 100, prevPromptTokens)
	if reason != CacheColdStart {
		t.Fatalf("got %q, want %q (cold_start)", reason, CacheColdStart)
	}
}

// TestHistoryObserveDoesNotCommitOnFailure checks that commit=false (the caller's own non-2xx
// check) leaves the thread's baseline untouched, so a later success is still compared against
// the last request that really reached the cache, not the failed one.
func TestHistoryObserveDoesNotCommitOnFailure(t *testing.T) {
	h := NewHistory(0)
	first := PrefixFacts{Model: "m", TS: 1_000, Messages: 5}
	h.Observe("t", first, true)

	failed := PrefixFacts{Model: "m", TS: 10_000, Messages: 5, Bypassed: true}
	h.Observe("t", failed, false) // a failed request: must not become the new baseline

	cause, _, seenSession, seenModel, _, _ := h.Observe("t", PrefixFacts{Model: "m", TS: 20_000, Messages: 5}, true)
	if !seenSession || !seenModel {
		t.Fatalf("seenSession=%v seenModel=%v, want both true", seenSession, seenModel)
	}
	if cause != "" {
		t.Fatalf("cause=%q, want \"\" (compared against the first request, not the failed one)", cause)
	}
}
