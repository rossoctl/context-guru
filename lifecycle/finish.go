package lifecycle

import (
	"log/slog"
	"sync"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// resolveDeferredSummary releases a held cache-aware summary. A test replaces it to see the outcome flag.
var resolveDeferredSummary = offload.ResolveDeferredCacheAwareSummaryAfter

// finWarnOnce logs Fin.Check() at most once per process (#1796): see preWarnOnce in prepare.go
// for why the first call stands in for "at host start" here too.
var finWarnOnce sync.Once

// Fin is the input of Finish: the facts of one finished request and the steps only the host can do.
type Fin struct {
	// Store is the tenant's store. Shadow is the store the observe-mode off-path run reads. It may be nil.
	Store, Shadow store.Store
	Mode          components.Mode
	// Session and ThreadID are Trace.Session and the thread of the request. Every write below
	// uses this pair, or state is written under one key and read under another.
	Session, ThreadID string
	// UsageOK says the response reported usage. Billed is fresh + cache read + cache write input.
	UsageOK bool
	Billed  int64
	// RatioTokens and RatioBytes are the request ratio of this turn: the provider's billed tokens of the forwarded
	// text and its bytes (accountant.Ratio.Text), 0 when the host has none. Kept for the thread's next turn (#1533).
	RatioTokens, RatioBytes int
	// Forwarded says the upstream answered with a 2xx status. CacheRead is the cache-read tokens of the response.
	Forwarded bool
	CacheRead int
	// ObserveSession derives the session id the shadow pipeline uses, for an observe-mode request
	// (where Session is empty). nil or "" skips the shadow record. ObserveThread is the thread
	// resolver the off-path run uses; nil keeps ThreadID.
	ObserveSession func() string
	ObserveThread  func(session string) thread.Result

	// Compaction says the request is the client's own compaction (agent.IsClientCompaction). Learn is its
	// key (compactionpoint.LearnKeyFor). Together they make one observation of the client's compaction point
	// (#1629). Learner may be the zero value. A true Compaction also drops a held cache-aware summary instead of
	// dispatching it (offload.DropDeferredCacheAwareSummary).
	Compaction bool
	Learn      compactionpoint.LearnKey
	Learner    compactionpoint.Learner

	// Touch hands the finished request to the keep-alive. It runs first.
	Touch func()
	// Ledger books the request in the tool-deferral ledger.
	Ledger func()
	// Counters runs after the warm sweep's question and before the billed-input writes. The host
	// books its SSE and usage counters here.
	Counters func()
}

// Finish runs the steps after the response, in their order:
//
//  1. Touch (keep-alive), then Ledger (tool deferral);
//  2. release a cache-aware summary the turn deferred because its cache was cold (drop it when the request
//     is the client's own compaction);
//  3. run the warm sweep's question, if the trigger registered one;
//  4. Counters (the host's SSE and usage counters);
//  5. only when usage is OK: keep the billed input for the next turn, under the session and the
//     thread, and, in observe mode, under the shadow store too.
//
// A response without usage leaves the previous turn's figure in place: a zero would read as
// "unknown" and shut the fraction gate.
func Finish(f Fin) {
	finWarnOnce.Do(func() { hostcheck.Warn("lifecycle.Fin", f.Check()) })
	// Fail open: one recover per step, so a panic in one step costs that step only and the steps after it still run.
	if f.Touch != nil {
		failOpen("touch", f.Touch)
	}
	if f.Ledger != nil {
		failOpen("ledger", f.Ledger)
	}
	// Harmless, and nearly free, on a session that never deferred anything. A failed forward
	// resolves the deferral too: see offload.ResolveDeferredCacheAwareSummary.
	// The client's own compaction replaces the transcript a held summary covers, so that summary is
	// dropped, not dispatched: its paid call would never be applied. Unknown reads as no compaction.
	if f.Compaction {
		failOpen("deferred summary", func() { offload.DropDeferredCacheAwareSummary(f.Session, f.ThreadID) })
	} else {
		failOpen("deferred summary", func() { resolveDeferredSummary(f.Session, f.ThreadID, !f.Forwarded) })
	}
	failOpen("warm question", func() { offload.ResolveWarmQuestion(f.Session, f.ThreadID, f.Forwarded, f.CacheRead) })
	if f.Counters != nil {
		failOpen("counters", f.Counters)
	}
	// The billed input of the turn before a client compaction is one observation of where the client compacts.
	// It is read here, before this turn's own figure replaces it. A failed forward is not an observation.
	if f.Compaction && f.Forwarded {
		failOpen("learned compaction point", func() {
			f.Learner.Observe(f.Store, f.Learn, apply.LastBilledInput(f.Store, f.Session, f.ThreadID))
		})
	}
	if !f.UsageOK {
		return
	}
	failOpen("billed input", func() {
		apply.RecordBilledInput(f.Store, f.Session, f.Billed)
		apply.RecordBilledInputThread(f.Store, f.Session, f.ThreadID, f.Billed)
		apply.RecordRatioThread(f.Store, f.Session, f.ThreadID, f.RatioTokens, f.RatioBytes)
	})
	// Observe mode needs its own record. The enforced path runs no pipeline there, so Session is
	// empty and the write above does nothing. The off-path run reads the shadow store, which
	// nothing else writes the billed input into: without this the fraction gate reads "unknown"
	// on every turn and the projection is a permanent zero.
	if f.Mode == components.ModeObserve && f.Shadow != nil && f.ObserveSession != nil {
		failOpen("shadow billed input", func() {
			if sid := f.ObserveSession(); sid != "" {
				apply.RecordBilledInput(f.Shadow, sid, f.Billed)
				obsThread := f.ThreadID
				if f.ObserveThread != nil {
					obsThread = f.ObserveThread(sid).ID
				}
				apply.RecordBilledInputThread(f.Shadow, sid, obsThread, f.Billed)
				apply.RecordRatioThread(f.Shadow, sid, obsThread, f.RatioTokens, f.RatioBytes)
			}
		})
	}
}

// failOpen runs one step of Finish. A panic is logged and drops that step only (issue #1510).
func failOpen(step string, fn func()) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("lifecycle: a step after the response panicked; it is skipped and the next step runs", "step", step, "panic", p)
		}
	}()
	fn()
}
