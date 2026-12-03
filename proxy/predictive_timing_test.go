package proxy

import (
	"testing"
	"time"

	"github.com/rossoctl/context-guru/predictive"
)

// TestPrevThreadTimingBeforeAppend covers the ordering an accounting hook sees when it runs
// BEFORE recordTouch appends the current request (the ordering prevThreadTiming originally
// assumed): the newest entry in pc.pending is already the previous request.
func TestPrevThreadTimingBeforeAppend(t *testing.T) {
	pc := &predCampaign{pending: map[string][]predPending{}}
	pc.pending["s\x00t"] = []predPending{
		{t0Ms: 100, endMs: 150},
	}
	gotT0, gotEnd, ok := pc.prevThreadTiming("s", "t", 200 /* current request's own t0, not yet appended */)
	if !ok || gotT0 != 100 || gotEnd != 150 {
		t.Fatalf("prevThreadTiming = (%d, %d, %v), want (100, 150, true)", gotT0, gotEnd, ok)
	}
}

// TestPrevThreadTimingAfterAppend covers the ordering that was actually a bug (GLM review, PR
// #1628 round 1): recordTouch (lifecycle.Finish's Touch step) appends the CURRENT request before
// the accounting hook (which runs later in Finish) calls prevThreadTiming. Without currentT0Ms,
// the newest entry IS the current request, and the previous request is the one before it.
func TestPrevThreadTimingAfterAppend(t *testing.T) {
	pc := &predCampaign{pending: map[string][]predPending{}}
	pc.pending["s\x00t"] = []predPending{
		{t0Ms: 100, endMs: 150}, // the actual previous request
		{t0Ms: 200, endMs: 250}, // the current request, already appended by recordTouch
	}
	gotT0, gotEnd, ok := pc.prevThreadTiming("s", "t", 200 /* == the just-appended entry's t0Ms */)
	if !ok || gotT0 != 100 || gotEnd != 150 {
		t.Fatalf("prevThreadTiming = (%d, %d, %v), want (100, 150, true) -- the previous request, not the current one", gotT0, gotEnd, ok)
	}
}

// TestPrevThreadTimingFirstRequestOnThread: only the current request's own entry exists (already
// appended), so there is no previous request.
func TestPrevThreadTimingFirstRequestOnThread(t *testing.T) {
	pc := &predCampaign{pending: map[string][]predPending{}}
	pc.pending["s\x00t"] = []predPending{
		{t0Ms: 200, endMs: 250}, // the current request, already appended; nothing before it
	}
	_, _, ok := pc.prevThreadTiming("s", "t", 200)
	if ok {
		t.Fatal("a thread's first request must report ok=false, not its own entry")
	}
}

func TestPrevThreadTimingNoEntry(t *testing.T) {
	pc := &predCampaign{pending: map[string][]predPending{}}
	if _, _, ok := pc.prevThreadTiming("s", "t", 0); ok {
		t.Fatal("an empty thread must report ok=false")
	}
}

func TestPrevThreadTimingNilCampaign(t *testing.T) {
	var pc *predCampaign
	if _, _, ok := pc.prevThreadTiming("s", "t", 0); ok {
		t.Fatal("a nil campaign (no live predictive campaign) must report ok=false")
	}
}

func TestT0UnixMillis(t *testing.T) {
	if got := t0UnixMillis(time.Time{}); got != 0 {
		t.Errorf("t0UnixMillis(zero) = %d, want 0", got)
	}
}

// newTestPredRuntime builds a predRuntime with one tenant's campaign already live, enough to run
// arrive()/resolveLocked for real (round-2 review finding 1, PR #1628): a normal, non-overlapping
// thread has its previous request's pending entry purged by arrive() before the current request
// ever gets a chance to compare against it, so prevThreadTiming must fall back to lastResolved.
func newTestPredRuntime(tenant string) (*predRuntime, *predCampaign) {
	pc := &predCampaign{
		tr:           predictive.NewTracker(),
		pending:      map[string][]predPending{},
		lastResolved: map[string]lastResolvedEntry{},
	}
	rt := &predRuntime{byTenant: map[string]*predCampaign{tenant: pc}}
	return rt, pc
}

// TestPrevThreadTimingAfterArrivePurge is the exact sequence the round-2 review traced: turn 1
// ends, its entry sits in pending; turn 2 arrives, and arrive()'s purge removes turn 1's entry
// (its response already ended) before turn 2 appends its own. prevThreadTiming must still return
// turn 1's t0/end, from lastResolved, not ok=false.
func TestPrevThreadTimingAfterArrivePurge(t *testing.T) {
	rt, pc := newTestPredRuntime("tenant")
	const session, thread = "s", "t"
	key := session + "\x00" + thread

	turn1T0 := time.UnixMilli(1_000)
	turn1End := time.UnixMilli(5_000)
	pc.mu.Lock()
	pc.pending[key] = []predPending{{t0Ms: turn1T0.UnixMilli(), startMs: turn1T0.UnixMilli(), endMs: turn1End.UnixMilli(), k: 1}}
	pc.mu.Unlock()

	// Turn 2 arrives after turn 1's response already ended: arrive() purges turn 1's entry.
	turn2Arrive := time.UnixMilli(10_000)
	if a := rt.arrive("tenant", session, thread, turn2Arrive); a == nil {
		t.Fatal("arrive() returned nil for a live campaign")
	}

	pc.mu.Lock()
	if n := len(pc.pending[key]); n != 0 {
		t.Fatalf("pending still has %d entries after the purge, want 0", n)
	}
	pc.mu.Unlock()

	// Turn 2 appends its own entry (recordTouch, after it decides).
	turn2T0 := time.UnixMilli(10_000)
	turn2End := time.UnixMilli(15_000)
	pc.mu.Lock()
	pc.pending[key] = append(pc.pending[key], predPending{t0Ms: turn2T0.UnixMilli(), startMs: turn2T0.UnixMilli(), endMs: turn2End.UnixMilli(), k: 1})
	pc.mu.Unlock()

	// An accounting hook for turn 2 reads the seam: it must get turn 1's timing, not ok=false and
	// not turn 2's own.
	gotT0, gotEnd, ok := pc.prevThreadTiming(session, thread, turn2T0.UnixMilli())
	if !ok {
		t.Fatal("prevThreadTiming = ok=false, want turn 1's timing from lastResolved")
	}
	if gotT0 != turn1T0.UnixMilli() || gotEnd != turn1End.UnixMilli() {
		t.Errorf("prevThreadTiming = (%d, %d), want turn 1's (%d, %d)", gotT0, gotEnd, turn1T0.UnixMilli(), turn1End.UnixMilli())
	}
}

// TestPrevThreadTimingFirstTurnOnThreadWithRuntime: a thread's very first turn has nothing to
// purge and nothing in lastResolved, so the seam must report ok=false, not fabricate a value.
func TestPrevThreadTimingFirstTurnOnThreadWithRuntime(t *testing.T) {
	rt, pc := newTestPredRuntime("tenant")
	const session, thread = "s", "t"

	if a := rt.arrive("tenant", session, thread, time.UnixMilli(1_000)); a == nil {
		t.Fatal("arrive() returned nil for a live campaign")
	}
	pc.mu.Lock()
	pc.pending[session+"\x00"+thread] = append(pc.pending[session+"\x00"+thread], predPending{t0Ms: 1_000, startMs: 1_000, endMs: 5_000})
	pc.mu.Unlock()

	if _, _, ok := pc.prevThreadTiming(session, thread, 1_000); ok {
		t.Fatal("a thread's first turn must report ok=false, not a fabricated previous request")
	}
}

// TestPrevThreadTimingAfterSweep is round-3 review finding 1 (GLM reviewer 1): sweepLocked removes
// a stale pending entry without stashing it, unlike arrive. A thread that goes idle past
// predResolveTTL, then gets swept, then gets a new request, must still see its true previous
// request's timing — not an even-older stash, and not ok=false.
func TestPrevThreadTimingAfterSweep(t *testing.T) {
	pc := &predCampaign{pending: map[string][]predPending{}, lastResolved: map[string]lastResolvedEntry{}}
	const key = "s\x00t"
	turn1T0, turn1End := int64(1_000), int64(5_000)
	pc.pending[key] = []predPending{{t0Ms: turn1T0, startMs: turn1T0, endMs: turn1End}}

	// The thread sits idle past predResolveTTL; sweepLocked purges turn 1.
	sweepAt := turn1End + predResolveTTL.Milliseconds() + 1_000
	pc.sweepLocked(sweepAt)
	if n := len(pc.pending[key]); n != 0 {
		t.Fatalf("pending still has %d entries after the sweep, want 0", n)
	}

	// Turn 2 appends its own entry.
	turn2T0, turn2End := sweepAt+1_000, sweepAt+5_000
	pc.pending[key] = append(pc.pending[key], predPending{t0Ms: turn2T0, startMs: turn2T0, endMs: turn2End})

	gotT0, gotEnd, ok := pc.prevThreadTiming("s", "t", turn2T0)
	if !ok {
		t.Fatal("prevThreadTiming = ok=false, want turn 1's timing from lastResolved (stashed by the sweep)")
	}
	if gotT0 != turn1T0 || gotEnd != turn1End {
		t.Errorf("prevThreadTiming = (%d, %d), want turn 1's (%d, %d)", gotT0, gotEnd, turn1T0, turn1End)
	}
}

// TestPrevThreadTimingAfterSessionEnded is the sessionEnded half of the same round-3 finding.
func TestPrevThreadTimingAfterSessionEnded(t *testing.T) {
	rt, pc := newTestPredRuntime("tenant")
	const session, thread = "s", "t"
	key := session + "\x00" + thread

	turn1T0, turn1End := int64(1_000), int64(5_000)
	pc.mu.Lock()
	pc.pending[key] = []predPending{{t0Ms: turn1T0, startMs: turn1T0, endMs: turn1End}}
	pc.mu.Unlock()

	// A SessionEnd signal resolves every open decision of the session (zero cutoff).
	rt.sessionEnded("tenant", session, time.UnixMilli(turn1End+1_000), time.Time{})
	pc.mu.Lock()
	if n := len(pc.pending[key]); n != 0 {
		t.Fatalf("pending still has %d entries after sessionEnded, want 0", n)
	}
	pc.mu.Unlock()

	turn2T0, turn2End := turn1End+10_000, turn1End+15_000
	pc.mu.Lock()
	pc.pending[key] = append(pc.pending[key], predPending{t0Ms: turn2T0, startMs: turn2T0, endMs: turn2End})
	pc.mu.Unlock()

	gotT0, gotEnd, ok := pc.prevThreadTiming(session, thread, turn2T0)
	if !ok {
		t.Fatal("prevThreadTiming = ok=false, want turn 1's timing from lastResolved (stashed by sessionEnded)")
	}
	if gotT0 != turn1T0 || gotEnd != turn1End {
		t.Errorf("prevThreadTiming = (%d, %d), want turn 1's (%d, %d)", gotT0, gotEnd, turn1T0, turn1End)
	}
}

// TestLastResolvedEvictedAfterTTL is round-3 review finding 2 (reviewer 2 / claude): lastResolved
// must not grow for the life of a campaign. An entry is evicted predResolveTTL after it was
// STASHED, not after the resolved request's own endMs.
func TestLastResolvedEvictedAfterTTL(t *testing.T) {
	pc := &predCampaign{pending: map[string][]predPending{}, lastResolved: map[string]lastResolvedEntry{}}
	const key = "s\x00t"

	stashAt := int64(1_000)
	pc.stashResolvedLocked(key, predPending{t0Ms: 0, endMs: 500}, stashAt)
	if _, ok := pc.lastResolved[key]; !ok {
		t.Fatal("stashResolvedLocked did not write the entry")
	}

	// Just under the TTL since it was stashed: still present.
	pc.sweepLastResolvedLocked(stashAt + predResolveTTL.Milliseconds() - 1)
	if _, ok := pc.lastResolved[key]; !ok {
		t.Fatal("entry evicted before its TTL (measured from when it was stashed) elapsed")
	}

	// Past the TTL since it was stashed: evicted.
	pc.sweepLastResolvedLocked(stashAt + predResolveTTL.Milliseconds() + 1)
	if _, ok := pc.lastResolved[key]; ok {
		t.Fatal("entry was not evicted after its TTL elapsed")
	}
}

// TestLastResolvedSurvivesTheSweepThatStashedIt: a thread swept for sitting idle past
// predResolveTTL (its endMs is already "expired" by that same TTL) must still get a fresh grace
// window once stashed -- the sweep that stashes it must not also be the sweep that evicts it.
func TestLastResolvedSurvivesTheSweepThatStashedIt(t *testing.T) {
	pc := &predCampaign{pending: map[string][]predPending{}, lastResolved: map[string]lastResolvedEntry{}}
	const key = "s\x00t"
	endMs := int64(1_000)
	pc.pending[key] = []predPending{{t0Ms: 0, startMs: 0, endMs: endMs}}

	sweepAt := endMs + predResolveTTL.Milliseconds() + 1 // old enough for sweepLocked to purge it
	pc.sweepLocked(sweepAt)                              // stashes, then calls sweepLastResolvedLocked(sweepAt) itself

	if _, ok := pc.lastResolved[key]; !ok {
		t.Fatal("the entry sweepLocked just stashed was evicted in the same pass -- it never got a grace window")
	}
}
