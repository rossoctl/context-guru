package proxy

import (
	"testing"
	"time"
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
