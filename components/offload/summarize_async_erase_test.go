package offload

import (
	"context"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// Fixes context-guru#1572 finding 2: commitAsyncSummary can write after an erase.
//
// commitAsyncSummary runs from a detached goroutine, with no erase-generation check of its own
// (unlike LoadSession and getGlobal in store/disk.go, which both compare m.eraseGen before
// installing a disk read). So work that was already under way when EraseSession ran for that
// same session could land anyway: the stash and the checkpoint would commit as if the erase had
// not happened, leaving the "erased" session non-empty. startAsyncSummary (and commissionSync)
// now snapshot the store's erase state before the model call and commitAsyncSummary refuses to
// write when that state has changed by the time it runs.
func TestCommitAsyncSummaryRefusesAfterErase(t *testing.T) {
	m := store.NewMemory(store.Options{})
	const session = "s1"

	// startAsyncSummary's own snapshot, taken before the (here, simulated) model call.
	before, hasGen := store.EraseSnapshotOf(m)
	if !hasGen {
		t.Fatal("*store.Memory does not implement store.EraseWatcher")
	}

	// The erase runs while that call would have been in flight.
	if _, err := m.EraseSession(session); err != nil {
		t.Fatal(err)
	}

	span := []bschemas.ChatMessage{{Role: bschemas.ChatMessageRoleUser}}
	s := &Summarize{}
	s.commitAsyncSummary(markerFull, session, m, span, []byte(`[]`), "coveredhash", "A SUMMARY", 1,
		before, hasGen)

	if _, ok := m.Get(sumKey(session)); ok {
		t.Error("commitAsyncSummary committed a checkpoint for a session that was erased before " +
			"the commit ran; the erase should have left the session empty")
	}
}

// Without an erase in between, commitAsyncSummary still commits: the erase check must not refuse
// ordinary, uncontested work.
func TestCommitAsyncSummaryCommitsWithoutErase(t *testing.T) {
	m := store.NewMemory(store.Options{})
	const session = "s1"

	before, hasGen := store.EraseSnapshotOf(m)

	span := []bschemas.ChatMessage{{Role: bschemas.ChatMessageRoleUser}}
	s := &Summarize{}
	s.commitAsyncSummary(markerFull, session, m, span, []byte(`[]`), "coveredhash", "A SUMMARY", 1,
		before, hasGen)

	if _, ok := m.Get(sumKey(session)); !ok {
		t.Error("commitAsyncSummary did not commit a checkpoint when no erase ran")
	}
}

// CacheAwareSummarizer.commitAsyncSummary has its own copy of the same guard (#1801 review,
// finding 4: only Summarize's copy had a direct test).
func TestCacheAwareCommitAsyncSummaryRefusesAfterErase(t *testing.T) {
	m := store.NewMemory(store.Options{})
	const session = "s1"

	before, hasGen := store.EraseSnapshotOf(m)
	if _, err := m.EraseSession(session); err != nil {
		t.Fatal(err)
	}

	span := []bschemas.ChatMessage{{Role: bschemas.ChatMessageRoleUser}}
	s := &CacheAwareSummarizer{}
	s.commitAsyncSummary(markerFull, session, m, span, "<summary>A SUMMARY</summary>", 1, false,
		before, hasGen, "call:x")

	if _, ok := m.Get(sumKey(session)); ok {
		t.Error("CacheAwareSummarizer.commitAsyncSummary committed a checkpoint for a session " +
			"erased before the commit ran")
	}
}

// Drives the REAL detached path (#1801 review, finding 4): a blocked model call, an erase that
// runs while it is still blocked, then the call returns. No test before this one exercised the
// snapshot startAsyncSummary itself takes, so a regression that moved the snapshot inside the
// goroutine (reading the store's state at commit time instead of commission time, exactly the
// mistake the code comments warn about) would have passed the suite.
func TestCacheAwareStartAsyncSummaryRefusesAfterRealErase(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	st := store.NewMemory(store.Options{MaxEntries: 400})
	const session = "thr-erase-race"
	c := threadCtx(session, thread.Primary, st, "warm")
	span := caTranscript(2)

	callStarted := make(chan struct{})
	releaseCall := make(chan struct{})
	call := func(context.Context) (string, error) {
		close(callStarted)
		<-releaseCall
		return "<summary>main work.</summary>", nil
	}

	if gate := s.startAsyncSummary(c, call, "test", "test", false, span, len(span)); gate != "" {
		t.Fatalf("startAsyncSummary declined: gate %q", gate)
	}

	select {
	case <-callStarted:
	case <-time.After(5 * time.Second): //timing:ok hang detector on the detached call, which must start promptly
		t.Fatal("the detached call never started")
	}

	// The erase runs while the model call is still blocked — the exact race #1572 finding 2
	// describes.
	if _, err := st.EraseSession(session); err != nil {
		t.Fatal(err)
	}
	close(releaseCall)

	if !WaitForSummaryForTest(convKey(c), 5*time.Second) {
		t.Fatal("the detached summary never resolved")
	}
	if _, ok := loadCheckpoint(c); ok {
		t.Error("a summary commissioned before an erase committed a checkpoint after it")
	}
}
