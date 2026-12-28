package offload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/logging"
	"github.com/rossoctl/context-guru/store"
)

// Producing a summary WITHOUT holding the request that decided to produce one.
//
// # Why the hot path must not wait
//
// summarize's trigger fires when the prompt cache is at or past the end of its life, and the
// component then called the model INLINE with a 300-second budget. Those two facts are
// incompatible: `pre_expiry_seconds` is 60, so a call that takes longer than a minute guarantees
// the entry dies while we are holding the request. Measured on a live run — one call sat for its
// full 300s (upstream itself took 2.8s), the entry expired mid-pipeline, and the request went
// upstream with the FULL 197k transcript, paying the exact rewrite the trigger exists to avoid
// plus a wasted model call. Best case turned into worst case by latency alone.
//
// The same call shape measured directly against the same gateway completes in 5-14s on haiku and
// 6-19s on sonnet, so the hang was not the model and its cause is not established. It does not need
// to be: a design whose worst case is bounded by our own latency should not have that worst case at
// all.
//
// So the firing turn starts the work and forwards immediately with whatever checkpoint it already
// has. A LATER turn splices the result.
//
// # Why there is no keep-alive ping here
//
// The obvious-looking companion — ping the entry to hold it alive while the summary runs — is pure
// waste, and it is worth writing down so nobody adds it back. A ping holds the OLD, FULL prefix
// alive at 0.1x its size. That is the prefix the summary is about to replace, so we would be paying
// to preserve something we intend to discard. Expiry costs nothing once a summary exists: the next
// turn writes the compacted prefix at 1.25xC whether or not the old entry survived.
//
// # Why waiting on a later turn IS worth it
//
// A turn that arrives while a summary is in flight waits for it, up to a cap. The alternative is
// forwarding the full transcript: 1.25xF, and at high fill a real risk of the provider's hard limit
// (observed: `400 prompt is too long: 203,705 > 200,000`). Ten seconds of latency against a 197k
// write — about $0.22 on haiku, $2.70 on Opus at 0.9 of 1M — is a good trade on a turn where the
// agent is already waiting seconds for the model.
//
// EXPECT THAT WAIT TO BE THE NORMAL PATH, not a rare one. The trigger fires only after an idle gap
// of 240s+, so the user is active immediately afterwards; in an agent loop the next request arrives
// 1-3 seconds later while the summary needs 5-14s. A typical episode therefore carries ONE turn
// that stalls for a few seconds. The cap is for the pathological tail, not the common case.

// defaultSummaryWait is how long a later turn will wait for an in-flight summary.
//
// 120 seconds: long enough that the measured 5-19s case always lands and even a badly degraded
// call usually does, short enough that a hung call cannot hold an agent for the summarizer's own
// (much longer) budget. It is a latency ceiling, not a correctness parameter — whatever happens,
// the turn proceeds.
const defaultSummaryWait = 120 * time.Second

// The detached call's budget is summarizeCallTimeout — the SAME budget the synchronous path uses,
// and the same one CONTEXT_GURU_SUMMARIZE_TIMEOUT tunes.
//
// A second, private constant here was the obvious first move ("a summary that lands late is still
// useful, so give the background call longer") and it was wrong twice over: an operator who tunes
// the summarize timeout would reasonably expect it to apply to the call summarize makes, and a
// budget nothing can reach from configuration is a budget nobody can shorten when a provider goes
// bad. The "landing late is still useful" property is already provided by the WAIT CAP being
// shorter than the budget — a turn stops waiting at 120s while the call keeps going to 300s — so
// nothing needed a second constant to express it.
func asyncSummaryBudget() time.Duration { return summarizeCallTimeout }

// summaryJob is one in-flight summary for one session.
type summaryJob struct {
	done chan struct{}
	// started is when the job began, for the metric that matters when tuning the wait cap: how
	// long turns actually spend waiting.
	started time.Time
}

// summaryFlight is the per-session single-flight registry.
//
// SINGLE-FLIGHT IS NOT AN OPTIMIZATION HERE. Without it a busy session fires the trigger on turn N,
// forwards, and fires again on turn N+1 while the first call is still running — so a session that
// stays cold queues one full-transcript model call per turn, each one paying for a ~48k-token
// prompt, and the last writer's checkpoint wins arbitrarily. The registry is what makes "start the
// work and forward" safe to do on every turn.
type summaryFlight struct {
	mu   sync.Mutex
	jobs map[string]*summaryJob
}

var inFlight = &summaryFlight{jobs: map[string]*summaryJob{}}

// maxConcurrentSummaries bounds detached summarizer calls ACROSS sessions.
//
// Single-flight is per session, which is the right unit for correctness — two summaries over one
// transcript race to write the same checkpoint — but it is not a ceiling. The inline path was
// self-limiting in a way that is easy to miss: a call occupied a request, so it was bounded by the
// server's own concurrency, and it showed up in that request's latency and row. Detached, a burst
// of sessions returning from idle can each commission a ~57k-token call at the same moment, with no
// bound, no visible latency, and no row anywhere until each session's next turn.
//
// 8 is chosen to be small. This is not a throughput knob: a summary is a cost-saving measure, so a
// proxy under enough load to saturate it should decline to compact rather than queue work nobody is
// waiting for. Saturation is therefore a REFUSAL (counted as a gate), never a wait.
const maxConcurrentSummaries = 8

// summarySlots is the global bound. Buffered channel rather than a semaphore type because the
// non-blocking acquire is the whole point — see startAsyncSummary.
var summarySlots = make(chan struct{}, maxConcurrentSummaries)

// summarizeUnresolved is how many detached calls are outstanding RIGHT NOW.
//
// It says nothing about a restart, and an earlier version of this comment claimed it did — which it
// cannot: it lives in process memory and dies with the process, exactly like the
// started/committed pair whose gap it was supposed to explain. What survives a restart is the LOG,
// which is why commissioning and resolution each emit a line (see logCommission). An unmatched pair
// in the log is a call that was paid for and lost, and it is queryable after the fact.
//
// Nothing drains on shutdown, and that is deliberate rather than unfinished: a shutdown hook that
// waits on in-flight summaries adds a path that can hang the process for a cost-saving measure
// nobody is awaiting. The log makes the loss visible without that risk.
var summarizeUnresolved int64

// begin claims the flight for a session. ok=false means one is already running, and the caller must
// NOT start a second.
func (f *summaryFlight) begin(session string) (*summaryJob, bool) {
	if session == "" {
		// No session id means no way to tell two conversations apart, so there is nothing to
		// single-flight ON. Refuse rather than share one slot between unrelated transcripts.
		return nil, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, running := f.jobs[session]; running {
		return nil, false
	}
	j := &summaryJob{done: make(chan struct{}), started: time.Now()}
	f.jobs[session] = j
	return j, true
}

// finish releases the flight and wakes every waiter. Idempotent, because it runs from a defer on a
// goroutine that may also have panicked.
func (f *summaryFlight) finish(session string, j *summaryJob) {
	f.mu.Lock()
	if cur, ok := f.jobs[session]; ok && cur == j {
		delete(f.jobs, session)
	}
	f.mu.Unlock()
	select {
	case <-j.done: // already closed
	default:
		close(j.done)
	}
}

// peek reports the in-flight job for a session, if any.
func (f *summaryFlight) peek(session string) (*summaryJob, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[session]
	return j, ok
}

// waitFor blocks until the session's in-flight summary finishes, the cap expires, or the REQUEST's
// own context is cancelled — whichever comes first. It reports whether a summary landed.
//
// The request context is in the select on purpose: a client that has already given up must not be
// held here, and a wait that outlived its request would be holding a goroutine for nobody.
func (f *summaryFlight) waitFor(ctx context.Context, session string, limit time.Duration) (waited time.Duration, landed bool) {
	j, ok := f.peek(session)
	if !ok {
		return 0, false
	}
	if limit <= 0 {
		limit = defaultSummaryWait
	}
	t := time.NewTimer(limit)
	defer t.Stop()
	start := time.Now()
	select {
	case <-j.done:
		return time.Since(start), true
	case <-t.C:
		return time.Since(start), false
	case <-ctx.Done():
		return time.Since(start), false
	}
}

// summaryWait is the configured cap, or the default.
func (s *Summarize) summaryWait() time.Duration {
	if s.summaryWaitSeconds > 0 {
		return time.Duration(s.summaryWaitSeconds) * time.Second
	}
	return defaultSummaryWait
}

// startAsyncSummary produces a summary in the background and saves it as a checkpoint. It returns
// immediately; nothing about this request's response depends on it.
//
// The span is COPIED before the goroutine starts. req.Input is the live request body, which apply
// rebuilds and the caller keeps mutating after this returns — handing a goroutine a slice that
// aliases it is a data race and, worse, a summary of whatever the transcript became rather than of
// what was measured.
//
// The context is DETACHED from the request. c.Ctx is cancelled the moment the response is written,
// so a background call inheriting it would be cancelled essentially always — the failure mode being
// a component that appears to work, files its event, and never produces anything.
// It returns the REASON it declined, or "" when the call was started. Two refusals, two remedies: a
// session already summarizing is ordinary and self-correcting, while the global bound being full
// means the proxy is shedding compaction under load. One gate name for both would report a busy
// deployment as a busy session.
func (s *Summarize) startAsyncSummary(c *components.Ctx, model components.Model,
	span []bschemas.ChatMessage, spanJSON []byte, coveredHash, goal string, coveredCount int) string {
	conv := convKey(c)
	j, ok := inFlight.begin(conv)
	if !ok {
		return "summary_already_in_flight"
	}
	// The global bound, acquired WITHOUT blocking: a saturated proxy declines to compact rather
	// than queueing a call nobody is waiting for. Releasing the per-session flight first, so a
	// refusal here does not leave the session marked busy.
	select {
	case summarySlots <- struct{}{}:
	default:
		inFlight.finish(conv, j)
		atomic.AddInt64(&summarizeAsyncRefused, 1)
		return "summary_concurrency_full"
	}
	atomic.AddInt64(&summarizeAsyncStarted, 1)
	atomic.AddInt64(&summarizeUnresolved, 1)
	// Logged, because the counters cannot survive a restart and this is the only record that can.
	// A commission with no matching resolution line is a call that was paid for and lost.
	logging.From(c.Ctx).Info("summarize: commissioned a detached summary",
		"session", c.Session, "covered_messages", coveredCount)
	spanCopy := make([]bschemas.ChatMessage, len(span))
	copy(spanCopy, span)
	stashCopy := append([]byte(nil), spanJSON...)
	// Everything the goroutine needs, read HERE while we are still on the request's goroutine.
	//
	// `st`, not `store`: the obvious name shadows the store PACKAGE, which this goroutine also
	// calls into (store.PutStash, store.SumPrefix). It compiled, which is what makes it worth
	// renaming rather than leaving.
	// `mode` is read HERE too, and that is the point of this line existing separately.
	//
	// commitAsyncSummary used to take the live `*Ctx` and call effectiveMode(c, s.mode) from inside
	// the goroutine, which reads c.Store — contradicting the discipline stated two lines above and
	// putting a concurrent read on a struct the request owns. No production write to a Ctx field
	// exists today (a Ctx is per-request and never pooled), so it was latent rather than a live
	// race; the race detector trips on it, and it is exactly the shape where the NEXT field write
	// becomes a silent production race. A review found it.
	session, st, mode := c.Session, c.Store, effectiveMode(c, s.mode)
	origin := originOf(c)
	// Snapshotting st's erase state HERE too, for the same reason: commitAsyncSummary and
	// deferUsage both check it right before they write, and a snapshot read from inside the
	// goroutine would be the store's state at COMMIT time, not at commission time, so it could
	// never see an erase that ran and finished before the model call itself returned.
	before, hasGen := store.EraseSnapshotOf(st)
	// Detached from the request's cancellation but keeping its logger, so the resolution line
	// carries the same request-scoped fields the commission line did.
	baseCtx := context.WithoutCancel(c.Ctx)
	go func() {
		defer inFlight.finish(conv, j)
		defer func() {
			atomic.AddInt64(&summarizeUnresolved, -1)
			<-summarySlots
			// The matching half of the commission line. Emitted from a defer so it fires on every
			// exit — success, model error, timeout, or a recovered panic — because an unmatched
			// commission is exactly the signal being preserved and a missed line would fake one.
			logging.From(baseCtx).Info("summarize: detached summary resolved", "session", session)
		}()
		// Fail open, always: a panic in a detached goroutine takes the process down, which is a
		// far worse outcome than a missing summary. The pipeline's own recover cannot reach here.
		//
		// AND IT IS NOT SILENT. `_ = recover()` swallowed the only evidence that anything had gone
		// wrong: nothing on the hot path waits for this call, so a panicking summarizer produced a
		// growing asyncStarted/asyncCommitted gap and no other trace at all — a component failing
		// invisibly, which is the shape this repo has been bitten by before. A counter so it shows
		// up in /stats beside the other async figures, and a log line with the value so the cause
		// is diagnosable rather than merely countable.
		defer func() {
			if r := recover(); r != nil {
				atomic.AddInt64(&summarizeAsyncPanics, 1)
				logging.From(baseCtx).Error("summarize: detached summary panicked; no summary was "+
					"committed for this turn", "session", session, "panic", fmt.Sprint(r))
			}
		}()
		ctx, cancel := context.WithTimeout(baseCtx, asyncSummaryBudget())
		defer cancel()
		// A DETACHED sink, not a nested one. This goroutine inherits the commissioning request's
		// context, so a chained sink would also reach THAT request's row — and when the call
		// finishes before the row is written, the cost lands there as well as being replayed onto
		// the next turn, charging one call twice. Measured at exactly 2x. Detaching makes the
		// attribution single-valued; process totals are counted by the model wrapper regardless.
		ctx, callSink := cheapmodel.WithDetachedSink(ctx)
		callStart := time.Now()
		summary, err := s.summarize(ctx, model, spanCopy, goal)
		callMs := float64(time.Since(callStart).Milliseconds())
		// Deferred BEFORE the error check: a call that timed out or failed may still have been
		// billed for its input, and a cost we incurred is a cost we report. Gated on the same
		// erase check commitAsyncSummary uses below: a write refused because the session was
		// erased must not leave a usage row behind either (#1801 review, finding 3).
		if eraseStillSafe(st, before, hasGen) {
			deferUsage(origin, st, session, "summarize", "", "turn", callMs, callSink)
		}
		if err != nil {
			// Classified here rather than swallowed: with nothing on the hot path waiting for
			// this call, these two counters are the ONLY place a degraded summarizer shows up.
			// The pair (asyncStarted, asyncCommitted) says work is being lost; these say why.
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				atomic.AddInt64(&summarizeTimeouts, 1)
			} else {
				atomic.AddInt64(&summarizeErrors, 1)
			}
			return
		}
		if strings.TrimSpace(summary) == "" {
			return
		}
		s.commitAsyncSummary(mode, conv, st, spanCopy, stashCopy, coveredHash, summary, coveredCount,
			before, hasGen)
	}()
	return ""
}

// commitAsyncSummary stashes the span and writes the checkpoint, from the background goroutine.
//
// It does the same two things the synchronous path does and in the same order — stash first, then
// checkpoint — because a checkpoint whose marker resolves to nothing is an irreversible loss
// dressed up as a reversible one. If the stash is refused (the rewind reserve is full), NO
// checkpoint is written: the next turn then simply sends what it would have sent anyway.
//
// It deliberately does NOT touch req.Input or the Report. This goroutine has no request to mutate
// and no Report to file against — both belong to a turn that has already been answered. Everything
// it produces reaches the wire through the next turn's replay, which is the one place that splice
// happens.
//
// before/hasGen are startAsyncSummary's snapshot of st's erase state, taken before the model
// call (see eraseStillSafe). If st has no EraseWatcher capability, hasGen is false and this runs
// unchanged — the pre-fix behavior. Otherwise, a change means EraseSession or EraseAll ran, or
// was running, for SOME session (process-wide, not per-session, same as Memory.eraseGen itself)
// while the model call was in flight, in THIS process or another one sharing the same disk file
// — this goroutine has no way to tell whether it was its own session's erase, so it refuses the
// whole commit rather than risk writing for an erased one (#1572 finding 2).
func (s *Summarize) commitAsyncSummary(mode markerMode, conv string, st store.Store,
	span []bschemas.ChatMessage, spanJSON []byte, coveredHash, summary string, coveredCount int,
	before store.EraseSnapshot, hasGen bool) {
	if !eraseStillSafe(st, before, hasGen) {
		return
	}
	var key string
	if mode == markerFull {
		key = hashKey(string(spanJSON))
		if !store.PutStash(st, key, spanJSON) {
			// No stash means the summary would be an unrecoverable drop. Refuse the whole
			// checkpoint rather than ship a marker that resolves to nothing.
			return
		}
	}
	cp := sumCheckpoint{
		SummaryMsg:   summaryWrapper(summary, key, mode),
		CoveredCount: coveredCount,
		CoveredHash:  coveredHash,
		Key:          key,
	}
	if b, err := json.Marshal(cp); err == nil {
		st.Put(sumKey(conv), b)
	}
	atomic.AddInt64(&summarizeAsyncCommitted, 1)
}

// Counters for the async path, exported through /stats beside the existing summarize ones.
//
// asyncStarted vs asyncCommitted is the pair that matters: a growing gap means calls are being
// started and not landing, which is invisible from the request side now that nothing waits for
// them. summarizeWaitedMs and summarizeWaitTimeouts are what say whether the wait cap is set
// anywhere near right — a timeout count that climbs means turns are paying the full cap and
// getting nothing for it.
var (
	summarizeAsyncStarted   int64
	summarizeAsyncCommitted int64
	summarizeWaitedMs       int64
	summarizeWaitTimeouts   int64
	// summarizeAsyncRefused counts commissions the GLOBAL bound turned away — distinct from the
	// per-session single-flight refusal, which is ordinary and expected on a busy session. A
	// climbing value here means the proxy is shedding compaction under load, which is the designed
	// behaviour but worth seeing.
	summarizeAsyncRefused int64
	// summarizeAsyncPanics counts recovered panics in the detached goroutine. It exists because the
	// recover() was silent: nothing on the hot path waits for this call, so a panicking summarizer
	// showed up ONLY as a growing started/committed gap and no other trace anywhere. Fail-open is
	// right; failing open without a countable trace is not.
	summarizeAsyncPanics int64
)

// MaxConcurrentSummaries is the global bound, reported beside the counts for the reason
// llm_call_timeout_ms travels with its timeout total: a refusal count is meaningless without the
// ceiling it was measured against.
func MaxConcurrentSummaries() int64 { return maxConcurrentSummaries }

// AsyncSummaryStats reports the async path's counters for /stats.
func AsyncSummaryStats() (started, committed, waitedMs, waitTimeouts, refused, unresolved, panics int64) {
	return atomic.LoadInt64(&summarizeAsyncStarted),
		atomic.LoadInt64(&summarizeAsyncCommitted),
		atomic.LoadInt64(&summarizeWaitedMs),
		atomic.LoadInt64(&summarizeWaitTimeouts),
		atomic.LoadInt64(&summarizeAsyncRefused),
		atomic.LoadInt64(&summarizeUnresolved),
		atomic.LoadInt64(&summarizeAsyncPanics)
}

// deferredUsage is what detached calls used since this session's last turn, waiting for a turn
// to attribute it to. In/Out/CacheWrite/CacheRead are the FULL SUM across every call that landed
// in the gap (two can: a commission and a roll-forward) — that total is the ledger truth
// (cheapmodel.ReplayUsage reads it) and is never truncated. Calls is a bounded PER-CALL detail
// list: the dashboard rows and the ModelCalls a host books (Report.Calls). Past
// maxDeferredCallDetails rows, a billed call is merged into an overflow row (mergeOverflow), so
// every billed token still reaches a ModelCall; only per-call detail is lost on a busy session.
type deferredUsage struct {
	Model      string         `json:"model"`
	In         int            `json:"in"`
	Out        int            `json:"out"`
	CacheWrite int            `json:"cache_write"`
	CacheRead  int            `json:"cache_read"`
	Calls      []deferredCall `json:"calls,omitempty"`
}

// deferredCall is one detached call's own record, for one components.ModelCall dashboard row —
// the summary call's own usage was otherwise invisible: it never appears on the triggering
// turn's Report (it hasn't happened yet) nor the splicing turn's (it ran on a different
// goroutine, with no Report of its own).
type deferredCall struct {
	Model      string `json:"model"`
	In         int    `json:"in"`
	Out        int    `json:"out"`
	CacheWrite int    `json:"cache_write"`
	CacheRead  int    `json:"cache_read"`
	Component  string `json:"component"`
	// Path is "messages" (components.MessagesModel) or "prefix_ask" (components.PrefixAsker) —
	// cache_aware_summarizer's only, "" for summarize's always-flat-prompt call.
	Path string `json:"path,omitempty"`
	// Trigger is "turn" (commissioned directly from an eligible turn), "cold_deferred"
	// (cache_aware_summarizer's cold-turn deferral — see cache_aware_cold.go), or
	// "keepalive_substitute" (proxy/keepalive.go's substitute ping) — "" for summarize, which has
	// only the one shape.
	Trigger   string  `json:"trigger,omitempty"`
	LatencyMs float64 `json:"latency_ms"`
	// BilledElsewhere marks a call whose spend another record already carries (a committed
	// keep-alive summary call: the keeper books it on the ping row it replaces, #455). Its
	// detail row is still written to extraction_calls, but its tokens are NOT added to the
	// deferred ledger, so requests.cg_llm_cost_usd never counts it a second time. Its Trigger ends
	// in "_billed" (keepalive_substitute_billed), so the extraction_calls row says so too: the
	// dashboard's component-cost query (dash/query.go) leaves such rows out of the gateway
	// cost-share split and adds their own cost back afterwards.
	BilledElsewhere bool `json:"billed_elsewhere,omitempty"`
	// CacheWrite1h is the part of CacheWrite billed at the one-hour rate (a subset).
	CacheWrite1h int `json:"cache_write_1h,omitempty"`
	// ID is the call's op id (components.NewCallID). ParentRequestID and ParentThread name the request that
	// started the call. Reason is why it ran (components.Reason*). They let a late call be joined to its
	// parent: the call ends after the parent's own record is written.
	ID              string `json:"id,omitempty"`
	ParentRequestID string `json:"parent_request_id,omitempty"`
	ParentThread    string `json:"parent_thread,omitempty"`
	Reason          string `json:"reason,omitempty"`
	// StartMs, Status, Failure and Error are the call's outcome, from its sink (cheapmodel.Sink.Start and
	// Result): when it was sent (Unix ms, 0 unknown), the upstream status (0: no answer), the class of a
	// transport failure (an events.Failure value) and the provider error class of a 4xx. Metadata only: the
	// error class holds a type, a fixed class and numbers, never the message text (#1844).
	// Overflow is the number of calls in an overflow row (a row made when the session's list of rows was full,
	// maxDeferredCallDetails): 0 for a normal row; an overflow row counts every call it holds, also when it holds
	// one. An overflow row keeps the tokens of every call merged into it, so each billed token reaches a components.ModelCall (#1844). Its id is the first merged
	// call's, and no checkpoint names it.
	Overflow int `json:"overflow,omitempty"`
	// EventSent and SpendBooked say what the host's hook booked when this row was written
	// (components.CallBooking), so the request that takes the record books only the rest
	// (ModelCall.EventSent, ModelCall.SpendBooked). An overflow row holds only calls of the same marks.
	EventSent   bool                         `json:"event_sent,omitempty"`
	SpendBooked bool                         `json:"spend_booked,omitempty"`
	StartMs     int64                        `json:"start_ms,omitempty"`
	Status      int                          `json:"status,omitempty"`
	Failure     string                       `json:"failure,omitempty"`
	Error       *providerfacts.ProviderError `json:"error,omitempty"`
}

// callOrigin is what a detached call records of the request that started it. It is read on the request's
// goroutine, before the call starts (originOf), because a detached goroutine must not read the live Ctx.
type callOrigin struct {
	RequestID, Thread string
	// AfterError says the parent request got no 2xx answer, so a call dispatched when it ended is a retry
	// after that error (components.ReasonRetryAfterError).
	AfterError bool
	// Hook is the host's late-call record hook on the parent request's context, nil when none
	// (components.WithCallRecordHook).
	Hook components.CallRecordHook
	// Books is what Hook books for each call (components.CallBooking).
	Books components.CallBooking
}

// afterErrorKey marks a context as the one of a call dispatched after its parent request failed.
type afterErrorKey struct{}

// originOf reads the origin of a call from c: the request id and thread, and whether the host dispatched the
// call because the request failed (markAfterError). Nil-safe.
func originOf(c *components.Ctx) callOrigin {
	if c == nil {
		return callOrigin{}
	}
	o := callOrigin{RequestID: c.RequestID, Thread: c.Thread}
	if c.Ctx != nil {
		o.AfterError, _ = c.Ctx.Value(afterErrorKey{}).(bool)
		o.Hook, o.Books = components.CallRecordHookFrom(c.Ctx)
	}
	return o
}

// markAfterError returns a Ctx like c whose originOf says the call follows a failed parent request.
func markAfterError(c *components.Ctx) *components.Ctx {
	if c == nil || c.Ctx == nil {
		return c
	}
	cc := *c
	cc.Ctx = context.WithValue(c.Ctx, afterErrorKey{}, true)
	return &cc
}

// reasonOf says why a detached call ran, from its trigger and its origin. A call sent in place of a keep-alive
// ping is a substitute. Any other detached call is deferred, or a retry when the parent request failed.
func reasonOf(trigger string, o callOrigin) string {
	switch {
	case strings.HasPrefix(trigger, "keepalive_substitute") || trigger == "keepalive_ping":
		return components.ReasonSubstitute
	case o.AfterError:
		return components.ReasonRetryAfterError
	}
	return components.ReasonDeferred
}

// maxOverflowRows bounds the overflow rows a full list may add (mergeOverflow): one for each component,
// model, reason and booking marks, up to this many, plus at most one more row for each set of booking marks
// that has no row yet (rule 4 of mergeOverflow). The first maxOverflowRows rows always hold at least one set of
// marks, so rule 4 adds at most bookingMarkSets-1 rows. A session's record holds at most
// maxDeferredCallDetails + maxOverflowRows + bookingMarkSets - 1 = 11 rows.
const maxOverflowRows = 4

// bookingMarkSets is the number of different (EventSent, SpendBooked) pairs a row can have.
const bookingMarkSets = 4

// mergeOverflow adds detail to calls, whose first maxDeferredCallDetails rows are full:
//
//  1. into the overflow row of the same component, model, reason and booking marks;
//  2. else into a new overflow row, while there are fewer than maxOverflowRows;
//  3. else into the last overflow row with the same booking marks (the last-resort merge);
//  4. else into a new overflow row: no row has these marks yet (at most bookingMarkSets-1 such rows, because
//     the rows of rule 2 already hold at least one set of marks).
//
// A merge never mixes booking marks: a row's EventSent and SpendBooked say what a host's hook booked for every
// call in it, so a call that no hook booked never merges into a row whose event or spend was booked (its
// event or spend would then be skipped at the next request, #1870 round 2). The last-resort merge keeps the
// row's first component, model and reason, so the merged tokens can be priced at the wrong model and counted
// for the wrong component in a per-component query; its tokens are all there. It happens only past
// maxDeferredCallDetails + maxOverflowRows late calls of different kinds in one window.
func mergeOverflow(calls []deferredCall, detail deferredCall) []deferredCall {
	over := calls[maxDeferredCallDetails:]
	sameMarks := func(o deferredCall) bool {
		return o.EventSent == detail.EventSent && o.SpendBooked == detail.SpendBooked
	}
	for i := range over {
		o := &over[i]
		if o.Component == detail.Component && o.Model == detail.Model && o.Reason == detail.Reason && sameMarks(*o) {
			addOverflow(o, detail)
			return calls
		}
	}
	if len(over) < maxOverflowRows {
		detail.Overflow = 1
		return append(calls, detail)
	}
	for i := len(over) - 1; i >= 0; i-- {
		if sameMarks(over[i]) {
			addOverflow(&over[i], detail)
			return calls
		}
	}
	detail.Overflow = 1
	return append(calls, detail)
}

// addOverflow merges the tokens and the latency of detail into the overflow row o.
func addOverflow(o *deferredCall, d deferredCall) {
	o.In += d.In
	o.Out += d.Out
	o.CacheWrite += d.CacheWrite
	o.CacheRead += d.CacheRead
	o.CacheWrite1h += d.CacheWrite1h
	o.LatencyMs += d.LatencyMs
	o.Overflow++
}

// maxDeferredCallDetails bounds the per-call detail list — see deferredUsage's own comment on
// why truncating it is safe. 4 covers every normal session (one commission between two turns is
// the overwhelmingly common case) with room for the rare double.
const maxDeferredCallDetails = 4

// deferUsage records what a detached call used, for this session's next turn to attribute.
//
// Additive rather than replacing: two calls can complete between one turn and the next (a
// commission and a roll-forward), and the second must not erase the first's cost. The whole point
// of this record is that a cost we incurred is a cost we report.
//
// component/path/trigger/latencyMs describe THIS call for the dashboard row takeDeferredUsage
// will build from it — see deferredCall. component is required ("summarize" or
// "cache_aware_summarizer"); path/trigger are "" for summarize, which has only one shape of each.
//
// deferredUsageMu serializes the read-modify-write on a session's deferred-usage record.
//
// deferUsage does Get -> add -> Put on a background goroutine while takeDeferredUsage does
// Get -> clear -> replay on a request. Without a lock, a call finishing between the take's Get and
// its clear has its record erased UNREAD: the cost silently vanishes, which is the one direction the
// episode panel must not lean, and it is the same hazard deferUsage's additive read guards against
// from the other side. store.Store offers no atomic read-and-clear, so the mutex is the mechanism.
var deferredUsageMu sync.Mutex

func deferUsage(origin callOrigin, st store.Store, session, component, path, trigger string, latencyMs float64, sink *cheapmodel.Sink) {
	deferUsageAs(origin, st, session, component, path, trigger, latencyMs, sink, false, "")
}

// deferDetailOnly records a call's detail row for the next real turn WITHOUT adding its tokens to
// the deferred ledger — for a call another record already bills (see deferredCall.BilledElsewhere).
func deferDetailOnly(origin callOrigin, st store.Store, session, component, path, trigger string, latencyMs float64, sink *cheapmodel.Sink) {
	deferUsageAs(origin, st, session, component, path, trigger, latencyMs, sink, true, "")
}

// deferUsageAs is deferUsage (billedElsewhere false) or deferDetailOnly (true). id is the call's op id; ""
// mints a new one (components.NewCallID). A caller that must name the call elsewhere too (the checkpoint its
// result goes to, sumCheckpoint.CallID) mints the id first and passes it.
//
// landed reports whether the call's own detail row was written. It is false when there is nothing to record
// (no store, no session, no sink, or a call that billed nothing and did not fail) and when the session's detail
// list is full (maxDeferredCallDetails). On a full list a billed call goes into an overflow row
// (mergeOverflow): a new overflow row keeps the call's id, but a later call can merge into it, so the row is not
// this call's alone. landed is false then too, and a caller does not name the id elsewhere (a checkpoint that
// named it would point at a row that is not one call). This is the safe side: no money is lost.
func deferUsageAs(origin callOrigin, st store.Store, session, component, path, trigger string, latencyMs float64,
	sink *cheapmodel.Sink, billedElsewhere bool, id string) (landed bool) {
	if st == nil || session == "" || sink == nil {
		return false
	}
	// The host's hook books the call once its record is written (origin.Hook, components.CallRecordHook).
	// Registered before the unlock below, so it runs after it: the hook never holds the record's lock.
	var booked *components.ModelCall
	defer func() {
		if booked != nil {
			components.RunCallRecordHook(origin.Hook, session, *booked)
		}
	}()
	deferredUsageMu.Lock()
	defer deferredUsageMu.Unlock()
	calls, in, out := sink.Totals()
	cw, cr := sink.CacheTotals()
	res := sink.Result()
	if calls == 0 || (in == 0 && out == 0 && cw == 0 && cr == 0) {
		// A call that billed nothing writes a row only when it FAILED (a transport failure, or a status of
		// 400 or above): its accountant.call event is then the one record that the call was sent and why it
		// failed (#1844, owner decision on #1855). Its tokens are all 0, so the ledger below adds nothing.
		// A call that billed nothing and did not fail keeps no row, as before: it either never reached the
		// provider (no prefix, a stale one, so no Result), or it answered with no usage at all, and a row of
		// zeros for it would only add an empty line to the dashboard's call list.
		//
		// A failure is read from the newest FAILED call of the sink (LastFailure), not only from the newest
		// call: a failed call followed by a retry that also billed nothing keeps its failure.
		if !res.Failed() {
			f, ok := sink.LastFailure()
			if !ok {
				return false
			}
			res = f
		}
	}
	model := sink.Model()
	if model == "" {
		model = res.Model // a call that billed nothing has no usage to name its model
	}
	detail := deferredCall{Model: model, In: int(in), Out: int(out), CacheWrite: int(cw), CacheRead: int(cr),
		Component: component, Path: path, Trigger: trigger, LatencyMs: latencyMs, BilledElsewhere: billedElsewhere,
		CacheWrite1h: int(sink.CacheWrite1h()), ID: id,
		ParentRequestID: origin.RequestID, ParentThread: origin.Thread, Reason: reasonOf(trigger, origin)}
	if detail.ID == "" {
		detail.ID = components.NewCallID(origin.RequestID, component)
	}
	if t := sink.Start(); !t.IsZero() {
		detail.StartMs = t.UnixMilli()
	}
	detail.Status, detail.Failure = res.Status, string(res.Failure)
	if res.Error != (providerfacts.ProviderError{}) {
		pe := res.Error
		detail.Error = &pe
	}
	detail.EventSent, detail.SpendBooked = origin.Books.Event, origin.Books.Spend
	u := deferredUsage{Model: sink.Model()}
	if !billedElsewhere {
		u.In, u.Out, u.CacheWrite, u.CacheRead = int(in), int(out), int(cw), int(cr)
	}
	if b, ok := st.Get(store.UsagePrefix + session); ok && len(b) > 0 {
		var prev deferredUsage
		if json.Unmarshal(b, &prev) == nil {
			u.In += prev.In
			u.Out += prev.Out
			u.CacheWrite += prev.CacheWrite
			u.CacheRead += prev.CacheRead
			if u.Model == "" {
				u.Model = prev.Model
			}
			u.Calls = prev.Calls
		}
	}
	switch {
	case len(u.Calls) < maxDeferredCallDetails:
		u.Calls = append(u.Calls, detail)
		landed = true
	case !billedElsewhere && (in != 0 || out != 0 || cw != 0 || cr != 0):
		// The list is full, but this call billed tokens: merge it into an overflow row, so its money still
		// reaches a ModelCall (no host books the ledger totals alone). landed stays false: the row's id is
		// not this call's.
		u.Calls = mergeOverflow(u.Calls, detail)
	}
	// A billed-elsewhere call, or a failed call that billed nothing, with the list full keeps no row: it
	// carries no money (its cost is on another record, or it has none).
	if b, err := json.Marshal(u); err == nil {
		st.Put(store.UsagePrefix+session, b)
		if origin.Hook != nil {
			// The hook books this one call, with its own id and tokens, also when it was merged into an
			// overflow row or kept no row (a billed-elsewhere call on a full list).
			mc := callsOfRecord(deferredUsage{Calls: []deferredCall{detail}}, nil)[0]
			mc.EventSent, mc.SpendBooked = false, false // the hook books it; the marks are what the record says to the request that takes it
			booked = &mc
		}
	} else {
		landed = false
	}
	return landed
}

// deferredCallRates resolves the rate card for one deferred call's model — c.RatesFor first
// (resolves ANY model id, not just the incoming one; needed because cache_aware_summarizer may
// be configured with model.source: config, a DIFFERENT model than the request's own), falling
// back to c.SelfRates when the model matches (or RatesFor is unavailable). Zero means no usable
// rate — reported as $0 rather than guessed, the same convention this codebase uses elsewhere
// for "the price list is incomplete".
func deferredCallRates(c *components.Ctx, model string) components.TokenRates {
	if c.RatesFor != nil {
		if r := c.RatesFor(model); !r.Zero() {
			return r
		}
	}
	return c.SelfRates
}

// takeDeferredUsage attributes any pending detached-call usage to THIS request, and clears it.
//
// Read-then-delete-then-replay, in that order: replaying without deleting would charge the same
// call to every later turn, which is a worse error than the missing cost it fixes.
//
// rep receives one components.ModelCall per detail entry (nil-safe: Report.Gate-style methods
// all nil-check, but Calls is a plain slice append, so this checks rep itself). This is the ONLY
// place a detached summarizer call's own usage becomes visible on a dashboard — see deferredCall.
func takeDeferredUsage(c *components.Ctx, rep *components.Report) {
	if c == nil || c.Store == nil || c.Session == "" {
		return
	}
	deferredUsageMu.Lock()
	key := store.UsagePrefix + c.Session
	b, ok := c.Store.Get(key)
	if !ok || len(b) == 0 {
		deferredUsageMu.Unlock()
		return
	}
	// CLEARED BEFORE REPLAYING, not after: replaying without clearing charges the same call to
	// every later turn of the session, which is a worse error than the missing cost it fixes.
	// Overwritten rather than deleted because store.Store has no Delete — an empty record reads
	// back as all-zero and is refused by the guard below.
	c.Store.Put(key, []byte("{}"))
	// Unlocked as soon as the record is CLEARED: the replay below touches only this request's sink,
	// so holding the lock across it would serialize unrelated requests for nothing.
	deferredUsageMu.Unlock()
	var u deferredUsage
	if json.Unmarshal(b, &u) != nil {
		return
	}
	ledger := u.In != 0 || u.Out != 0 || u.CacheWrite != 0 || u.CacheRead != 0
	if !ledger && len(u.Calls) == 0 {
		// An already-cleared record.
		return
	}
	// Replayed only when the ledger is non-zero: ReplayUsage would otherwise increment the sink's
	// CALL count for a call another record already bills (deferredCall.BilledElsewhere).
	if ledger {
		cheapmodel.ReplayUsage(c.Ctx, u.Model, u.In, u.Out, u.CacheWrite, u.CacheRead)
	}
	if rep == nil {
		return
	}
	rep.Calls = append(rep.Calls, callsOfRecord(u, func(model string) components.TokenRates { return deferredCallRates(c, model) })...)
}

// callsOfRecord is the components.ModelCall of each row of a deferred record. rates gives the rates of a
// model for ModelCall.CostUSD (the dashboard's figure); nil gives no cost.
func callsOfRecord(u deferredUsage, rates func(model string) components.TokenRates) []components.ModelCall {
	var out []components.ModelCall
	for _, dc := range u.Calls {
		mc := components.ModelCall{
			Component: dc.Component, Model: dc.Model,
			Strategy:         strings.TrimSuffix(dc.Path+"/"+dc.Trigger, "/"),
			PromptTokens:     int64(dc.In),
			CompletionTokens: int64(dc.Out),
			CacheRead:        int64(dc.CacheRead),
			CacheWrite:       int64(dc.CacheWrite),
			CacheWrite1h:     int64(dc.CacheWrite1h),
			ID:               dc.ID, ParentRequestID: dc.ParentRequestID, ParentThread: dc.ParentThread, Reason: dc.Reason,
			BilledElsewhere: dc.BilledElsewhere,
			EventSent:       dc.EventSent,
			SpendBooked:     dc.SpendBooked,
			Merged:          dc.Overflow,
			LatencyMs:       dc.LatencyMs,
			Accepted:        true,
			Status:          dc.Status, Failure: dc.Failure,
		}
		if rates != nil {
			mc.CostUSD = rates(dc.Model).Cost(int64(dc.In), int64(dc.Out), int64(dc.CacheWrite), int64(dc.CacheRead))
		}
		if dc.StartMs > 0 {
			mc.StartedAt = time.UnixMilli(dc.StartMs)
		}
		if dc.Error != nil {
			mc.ProviderError = *dc.Error
		}
		out = append(out, mc)
	}
	return out
}
