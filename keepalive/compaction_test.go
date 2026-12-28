package keepalive

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
)

// recCompaction records one finished request on key, like rec, with the compaction flag set as given.
func recCompaction(k *Keeper, key Key, at time.Time, status int, compaction bool) {
	k.Record(Record{Key: key, StartedAt: at, Body: []byte(kaBody), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: status, Usage: Usage{CacheRead: 48576, CacheWrite: 1200}, UsageOK: true,
		Policy: kaPolicy(), Header: kaHeader(), Hold: fakeOf(k).hold(key), Compaction: compaction})
}

func liveCount(k *Keeper) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.live)
}

// A normal request is tracked, and the idle sweep pings it (the control).
func TestNormalRequestIsATargetAndIsPinged(t *testing.T) {
	k, _, clock := testKeeper(t)
	recCompaction(k, sess1, clock.now().Add(-time.Second), http.StatusOK, false)
	recCompaction(k, sess1, clock.now(), http.StatusOK, false)
	if got := liveCount(k); got != 1 {
		t.Fatalf("live entries = %d, want 1", got)
	}
	if n := k.Sweep(clock.advance(281 * time.Second)); n != 1 {
		t.Fatalf("sweep fired %d pings, want 1", n)
	}
}

// A client compaction is not a target, it drops the thread's older target, and no ping fires (#1843).
func TestCompactionRequestIsNoTargetAndDropsTheOldOne(t *testing.T) {
	k, fd, clock := testKeeper(t)
	recCompaction(k, sess1, clock.now().Add(-time.Second), http.StatusOK, false)
	recCompaction(k, sess1, clock.now(), http.StatusOK, false)
	if got := liveCount(k); got != 1 {
		t.Fatalf("setup: live entries = %d, want 1", got)
	}
	recCompaction(k, sess1, clock.now(), http.StatusOK, true)
	if got := liveCount(k); got != 0 {
		t.Fatalf("live entries after a compaction = %d, want 0", got)
	}
	if got := fd.holds(sess1); got != 0 {
		t.Errorf("credential holds after a compaction = %d, want 0 (released)", got)
	}
	if n := k.Sweep(clock.advance(281 * time.Second)); n != 0 {
		t.Fatalf("sweep fired %d pings after a compaction, want 0", n)
	}
	if fd.n() != 0 {
		t.Errorf("dispatcher sent %d pings, want 0", fd.n())
	}
	if got := k.Stats().CompactionSkipped; got != 1 {
		t.Errorf("CompactionSkipped = %d, want 1", got)
	}
}

// The next request after a compaction is tracked again: the thread is not blocked.
func TestRequestAfterCompactionIsATargetAgain(t *testing.T) {
	k, _, clock := testKeeper(t)
	recCompaction(k, sess1, clock.now().Add(-time.Second), http.StatusOK, true)
	recCompaction(k, sess1, clock.now(), http.StatusOK, false)
	if got := liveCount(k); got != 1 {
		t.Fatalf("live entries = %d, want 1 (the compaction counted as a turn, so this one is pingable)", got)
	}
	if n := k.Sweep(clock.advance(281 * time.Second)); n != 1 {
		t.Fatalf("sweep fired %d pings, want 1", n)
	}
}

// A compaction on one thread never drops another thread's target (a subagent, or the main thread).
func TestCompactionOnOneThreadKeepsTheOtherThreadsTarget(t *testing.T) {
	k, _, clock := testKeeper(t)
	main := Key{Tenant: "t1", Session: "sess-1"}
	sub := Key{Tenant: "t1", Session: "sess-1", Thread: "sub-1"}
	recCompaction(k, main, clock.now().Add(-time.Second), http.StatusOK, false)
	recCompaction(k, main, clock.now(), http.StatusOK, false)
	recCompaction(k, sub, clock.now(), http.StatusOK, true)
	if got := liveCount(k); got != 1 {
		t.Fatalf("live entries = %d, want 1 (the main thread's)", got)
	}
	if n := k.Sweep(clock.advance(281 * time.Second)); n != 1 {
		t.Fatalf("sweep fired %d pings, want 1 for the main thread", n)
	}
}

// A failed compaction (non-2xx) records nothing, as any failed request. The arrival of the request
// already dropped the old target, so nothing is left to ping. Same as before #1843, and the counter stays 0.
func TestFailedCompactionBehavesAsAnyFailedRequest(t *testing.T) {
	k, fd, clock := testKeeper(t)
	recCompaction(k, sess1, clock.now().Add(-time.Second), http.StatusOK, false)
	recCompaction(k, sess1, clock.now(), http.StatusOK, false)
	k.Arrive(sess1) // the compaction request arrives: the old target goes
	recCompaction(k, sess1, clock.now(), http.StatusInternalServerError, true)
	if got := liveCount(k); got != 0 {
		t.Fatalf("live entries = %d, want 0", got)
	}
	if n := k.Sweep(clock.advance(281 * time.Second)); n != 0 || fd.n() != 0 {
		t.Fatalf("sweep fired %d pings, want 0", n)
	}
	if got := k.Stats().CompactionSkipped; got != 0 {
		t.Errorf("CompactionSkipped = %d, want 0 for a failed compaction", got)
	}
}

// Touch passes the flag through to Record.
func TestTouchPassesCompactionToRecord(t *testing.T) {
	k, _, _ := testKeeper(t)
	prime := baseTouch(k, nil)
	prime.StartedAt = prime.StartedAt.Add(-time.Second)
	k.Touch(prime)
	in := baseTouch(k, nil)
	in.Compaction = true
	if plan := k.Touch(in); plan != nil {
		t.Errorf("Touch of a compaction built a plan: %+v", plan)
	}
	if got := liveCount(k); got != 0 {
		t.Errorf("live entries = %d, want 0", got)
	}
}

// Compaction requests alone never grow the turn map past MaxTurnKeys (#1843 review): the gate shares the trim
// of the tracked path.
func TestCompactionTurnCountStaysBounded(t *testing.T) {
	k, _, clock := testKeeper(t)
	for i := 0; i < MaxTurnKeys+50; i++ {
		key := Key{Tenant: "t1", Session: "sess-" + strconv.Itoa(i)}
		recCompaction(k, key, clock.now(), http.StatusOK, true)
	}
	k.mu.Lock()
	n := len(k.turns)
	k.mu.Unlock()
	if n > MaxTurnKeys {
		t.Fatalf("turns holds %d keys, want at most %d", n, MaxTurnKeys)
	}
	if n == 0 {
		t.Fatal("turns is empty: the current thread must keep its count")
	}
}

// A tenant that is not opted in grows no turn count and is not counted: the consent check returns first.
func TestCompactionOfAnUnopttedTenantGrowsNothing(t *testing.T) {
	k, _, clock := testKeeper(t)
	k.Record(Record{Key: sess1, StartedAt: clock.now(), Body: []byte(kaBody), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: http.StatusOK, Usage: Usage{CacheRead: 48576, CacheWrite: 1200}, UsageOK: true,
		Policy: Policy{}, Header: kaHeader(), Hold: fakeOf(k).hold(sess1), Compaction: true})
	k.mu.Lock()
	n := len(k.turns)
	k.mu.Unlock()
	if n != 0 {
		t.Errorf("turns holds %d keys, want 0", n)
	}
	if got := k.Stats().CompactionSkipped; got != 0 {
		t.Errorf("CompactionSkipped = %d, want 0", got)
	}
}

// A compaction of a thread held only for the Ping button gives no manual hold, and says why.
func TestCompactionWithAManualHoldGivesNoEntryReason(t *testing.T) {
	k, _, clock := testKeeper(t)
	pol := Policy{ManualHold: true}
	k.Record(Record{Key: sess1, StartedAt: clock.now(), Body: []byte(kaBody), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: http.StatusOK, Usage: Usage{CacheRead: 48576, CacheWrite: 1200}, UsageOK: true,
		Policy: pol, Header: kaHeader(), Hold: fakeOf(k).hold(sess1), Compaction: true})
	if got := liveCount(k); got != 0 {
		t.Fatalf("live entries = %d, want 0", got)
	}
	k.mu.Lock()
	reason := k.reasons[sess1.id()]
	k.mu.Unlock()
	if reason.reason != ReasonNoEntry {
		t.Errorf("reason = %+v, want %q", reason, ReasonNoEntry)
	}
	if got := k.Stats().CompactionSkipped; got != 1 {
		t.Errorf("CompactionSkipped = %d, want 1", got)
	}
}
