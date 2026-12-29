package offload

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// recordingCallback is a components.BilledElsewhereCallback test double that records every
// usage it was told about, so a test can assert both the call count and the exact figures.
type recordingCallback struct {
	mu    sync.Mutex
	calls []components.PrefixUsage
}

func (r *recordingCallback) cb(_ context.Context, usage components.PrefixUsage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, usage)
}

func (r *recordingCallback) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *recordingCallback) last() components.PrefixUsage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[len(r.calls)-1]
}

// GAP 1 (#1590): commissionSync's call succeeds — a complete, non-empty reply — but the
// checkpoint does not end up committed because an erase ran on the session while the call was in
// flight (the same race TestCacheAwareStartAsyncSummaryRefusesAfterRealErase drives for the
// detached path). The keeper then falls back to an ordinary ping and never books this call, so a
// host that registered a BilledElsewhereCallback must hear about it exactly once, with this
// call's own usage.
func TestCacheAwareCommissionSyncReportsUnbookedUsageWhenNotCommitted(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	const session = "ka-nocommit-erase"
	st := store.NewMemory(store.Options{MaxEntries: 400})
	c := threadCtx(session, thread.Primary, st, "warm")
	span := caTranscript(2)

	cb := &recordingCallback{}
	c.Ctx = components.WithBilledElsewhereCallback(c.Ctx, cb.cb)

	callStarted := make(chan struct{})
	releaseCall := make(chan struct{})
	call := func(ctx context.Context) (string, error) {
		close(callStarted)
		<-releaseCall
		cheapmodel.ReplayUsage(ctx, "fake-model", 40, 90, 0, 19595)
		return "<summary>main work.</summary>", nil
	}

	resCh := make(chan KeepAliveSummaryResult, 1)
	go func() {
		resCh <- s.commissionSync(c, call, "test", false, span, len(span), 5*time.Second)
	}()

	select {
	case <-callStarted:
	case <-time.After(5 * time.Second): //timing:ok hang detector on the call, which must start promptly
		t.Fatal("the call never started")
	}

	// The erase runs while the call is still blocked — commitAsyncSummary's erase guard then
	// refuses to write the checkpoint once the call returns, exactly like the detached path.
	if _, err := st.EraseSession(session); err != nil {
		t.Fatal(err)
	}
	close(releaseCall)

	var res KeepAliveSummaryResult
	select {
	case res = <-resCh:
	case <-time.After(5 * time.Second): //timing:ok hang detector on commissionSync itself
		t.Fatal("commissionSync never returned")
	}

	if res.Committed {
		t.Fatal("precondition: the call must not have committed (the erase ran while it was in flight)")
	}
	if got := cb.count(); got != 1 {
		t.Fatalf("callback fired %d times, want exactly 1", got)
	}
	want := components.PrefixUsage{CacheRead: 19595, Fresh: 40, Output: 90}
	if got := cb.last(); got != want {
		t.Errorf("reported usage = %+v, want %+v", got, want)
	}
}

// Without a registered callback — the context-guru proxy's own case, since it does not meter its
// dispatcher — the same not-committed outcome must stay a no-op: no panic, no crash, and
// commissionSync still reports Committed=false as before.
func TestCacheAwareCommissionSyncNoCallbackNoCommitIsANoOp(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	const session = "ka-nocommit-nocallback"
	st := store.NewMemory(store.Options{MaxEntries: 400})
	c := threadCtx(session, thread.Primary, st, "warm")
	span := caTranscript(2)
	// No components.WithBilledElsewhereCallback on c.Ctx at all.

	callStarted := make(chan struct{})
	releaseCall := make(chan struct{})
	call := func(ctx context.Context) (string, error) {
		close(callStarted)
		<-releaseCall
		cheapmodel.ReplayUsage(ctx, "fake-model", 40, 90, 0, 19595)
		return "<summary>main work.</summary>", nil
	}

	resCh := make(chan KeepAliveSummaryResult, 1)
	go func() {
		resCh <- s.commissionSync(c, call, "test", false, span, len(span), 5*time.Second)
	}()

	select {
	case <-callStarted:
	case <-time.After(5 * time.Second): //timing:ok hang detector on the call, which must start promptly
		t.Fatal("the call never started")
	}
	if _, err := st.EraseSession(session); err != nil {
		t.Fatal(err)
	}
	close(releaseCall)

	var res KeepAliveSummaryResult
	select {
	case res = <-resCh:
	case <-time.After(5 * time.Second): //timing:ok hang detector on commissionSync itself
		t.Fatal("commissionSync never returned")
	}
	if res.Committed {
		t.Error("precondition: the call must not have committed")
	}
}

// TestCacheAwareCommissionSyncCommittedIsNotFooledByAnotherSessionsCommit is the review finding
// on #1878: commissionSync must not read cacheAwareAsyncCommitted (a process-wide /stats
// counter) before and after its own commitAsyncSummary call and diff the two, because two
// sessions' commitAsyncSummary calls are never serialized against each other (only a session's
// own calls are, by commissionSync's single-flight lock on its own conv). A diff of that shared
// counter would read Committed=true for a call that itself committed nothing, if an unrelated
// session's own commit happened to land in the same narrow window — and, since this PR, would
// then also give that un-committed call a CallID that names no checkpoint anywhere.
//
// This test drives exactly that window: the erase race from the test above (so THIS session's
// own commitAsyncSummary refuses to write its checkpoint), with another goroutine bumping the
// counter concurrently to simulate an unrelated session's commit landing at the same time.
// commissionSync must still report Committed=false and CallID="".
func TestCacheAwareCommissionSyncCommittedIsNotFooledByAnotherSessionsCommit(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	const session = "ka-nocommit-otherSessionRace"
	st := store.NewMemory(store.Options{MaxEntries: 400})
	c := threadCtx(session, thread.Primary, st, "warm")
	span := caTranscript(2)

	callStarted := make(chan struct{})
	releaseCall := make(chan struct{})
	call := func(ctx context.Context) (string, error) {
		close(callStarted)
		<-releaseCall
		cheapmodel.ReplayUsage(ctx, "fake-model", 40, 90, 0, 19595)
		return "<summary>main work.</summary>", nil
	}

	resCh := make(chan KeepAliveSummaryResult, 1)
	go func() {
		resCh <- s.commissionSync(c, call, "test", false, span, len(span), 5*time.Second)
	}()

	select {
	case <-callStarted:
	case <-time.After(5 * time.Second): //timing:ok hang detector on the call, which must start promptly
		t.Fatal("the call never started")
	}
	// The erase runs while the call is still blocked, same as the test above: THIS session's own
	// commitAsyncSummary will refuse to write a checkpoint once the call returns.
	if _, err := st.EraseSession(session); err != nil {
		t.Fatal(err)
	}
	// An unrelated session's own commit, racing commitAsyncSummary's own increment below. The old
	// committedBefore/after diff could not tell this apart from THIS call's own commit.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				atomic.AddInt64(&cacheAwareAsyncCommitted, 1)
			}
		}
	}()
	close(releaseCall)

	var res KeepAliveSummaryResult
	select {
	case res = <-resCh:
	case <-time.After(5 * time.Second): //timing:ok hang detector on commissionSync itself
		t.Fatal("commissionSync never returned")
	}
	close(stop)
	wg.Wait()

	if res.Committed {
		t.Error("Committed = true, want false: this call's own commit was refused by the erase race")
	}
	if res.CallID != "" {
		t.Errorf("CallID = %q, want \"\": an uncommitted call must name no checkpoint", res.CallID)
	}
}

// GAP 2 (#1590): a panic inside call(ctx) itself, after ctx was already marked
// components.WithBilledElsewhere, skips commissionSync's own booking defer entirely (Go never
// registers a defer whose statement did not execute). There is no recover() anywhere else in the
// real call chain (fireSummarySubstitute, Keeper.fire, Options.Go all propagate a panic to the
// process), so the only chance to tell a registered host callback about this call's usage is
// right where the panic happens — and the crash itself must still happen afterward.
func TestCacheAwareCommissionSyncReportsUnbookedUsageOnPanicThenRepanics(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	const session = "ka-panic"
	st := store.NewMemory(store.Options{MaxEntries: 400})
	c := threadCtx(session, thread.Primary, st, "warm")
	span := caTranscript(2)

	cb := &recordingCallback{}
	c.Ctx = components.WithBilledElsewhereCallback(c.Ctx, cb.cb)

	call := func(ctx context.Context) (string, error) {
		// A partial response was already recorded before the call blew up — the general case
		// the fix must handle, not just a panic before anything was billed.
		cheapmodel.ReplayUsage(ctx, "fake-model", 7, 0, 0, 123)
		panic("provider call blew up")
	}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		s.commissionSync(c, call, "test", false, span, len(span), 5*time.Second)
	}()

	if recovered == nil {
		t.Fatal("commissionSync swallowed the panic; it must re-panic unchanged")
	}
	if recovered != "provider call blew up" {
		t.Errorf("repanicked value = %v, want the original panic value", recovered)
	}
	if got := cb.count(); got != 1 {
		t.Fatalf("callback fired %d times, want exactly 1", got)
	}
	want := components.PrefixUsage{CacheRead: 123, Fresh: 7, Output: 0}
	if got := cb.last(); got != want {
		t.Errorf("reported usage = %+v, want %+v", got, want)
	}
}

// GAP 1 (#1590), the error path: a call that returns a transport/provider error can still have
// billed real input tokens first (a timeout after the provider read the prefix). commissionSync's
// early return at the err != nil check must report that usage too, not only the succeeded-but-
// refused-commit path — the keeper's fallback (an ordinary ping) is identical either way, and a
// host that cannot read the deferred ledger has no other record of this call (offload-review
// round 1 findings).
func TestCacheAwareCommissionSyncReportsUnbookedUsageOnCallError(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	const session = "ka-err"
	st := store.NewMemory(store.Options{MaxEntries: 400})
	c := threadCtx(session, thread.Primary, st, "warm")
	span := caTranscript(2)

	cb := &recordingCallback{}
	c.Ctx = components.WithBilledElsewhereCallback(c.Ctx, cb.cb)

	call := func(ctx context.Context) (string, error) {
		// The provider billed the input before the call timed out.
		cheapmodel.ReplayUsage(ctx, "fake-model", 50, 0, 0, 0)
		return "", context.DeadlineExceeded
	}

	res := s.commissionSync(c, call, "test", false, span, len(span), 5*time.Second)

	if res.Committed {
		t.Fatal("precondition: an errored call must not have committed")
	}
	if got := cb.count(); got != 1 {
		t.Fatalf("callback fired %d times, want exactly 1", got)
	}
	want := components.PrefixUsage{Fresh: 50}
	if got := cb.last(); got != want {
		t.Errorf("reported usage = %+v, want %+v", got, want)
	}
}

// A call that errors out with NO usage at all (refused locally, never reached the provider) must
// not report anything: there is nothing for a host to book.
func TestCacheAwareCommissionSyncNoReportWhenErrorHasNoUsage(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	const session = "ka-err-nousage"
	st := store.NewMemory(store.Options{MaxEntries: 400})
	c := threadCtx(session, thread.Primary, st, "warm")
	span := caTranscript(2)

	cb := &recordingCallback{}
	c.Ctx = components.WithBilledElsewhereCallback(c.Ctx, cb.cb)

	call := func(ctx context.Context) (string, error) {
		return "", components.ErrNoPrefix
	}

	res := s.commissionSync(c, call, "test", false, span, len(span), 5*time.Second)

	if res.Committed {
		t.Fatal("precondition: an errored call must not have committed")
	}
	if got := cb.count(); got != 0 {
		t.Fatalf("callback fired %d times, want 0 (no usage was incurred)", got)
	}
}

// Without a registered callback, a panic inside call(ctx) must still propagate exactly as
// before: no swallowing, no change in crash behaviour, just no callback to tell.
func TestCacheAwareCommissionSyncPanicNoCallbackStillRepanics(t *testing.T) {
	s := newCacheAware(t, "keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\n"+
		"trigger:\n  min_request_frac: 0\n  cache_state: any\n")
	const session = "ka-panic-nocallback"
	st := store.NewMemory(store.Options{MaxEntries: 400})
	c := threadCtx(session, thread.Primary, st, "warm")
	span := caTranscript(2)
	// No components.WithBilledElsewhereCallback on c.Ctx at all.

	call := func(ctx context.Context) (string, error) {
		cheapmodel.ReplayUsage(ctx, "fake-model", 7, 0, 0, 123)
		panic("provider call blew up")
	}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		s.commissionSync(c, call, "test", false, span, len(span), 5*time.Second)
	}()

	if recovered == nil {
		t.Fatal("commissionSync swallowed the panic; it must re-panic unchanged")
	}
	if recovered != "provider call blew up" {
		t.Errorf("repanicked value = %v, want the original panic value", recovered)
	}
}
