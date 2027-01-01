package proxy

import (
	"context"
	"log/slog"
	"sync"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cachecause"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/lifecycle"
	"github.com/rossoctl/context-guru/thread"
)

// accBegin notes the body the agent sent. It does no work: parsing and hashing a large body cost a request
// milliseconds before it went upstream (issue #1059), so the record is opened by accEnd, off the request
// path. Nil-safe.
func (c *capture) accBegin(meta accountant.RequestMeta, client []byte) {
	defer c.timed("accBegin")()
	if c == nil || c.savings == nil {
		return
	}
	c.accMeta, c.accClient, c.accOpen = meta, client, true
}

// accJob is the accountant's work for one request, running on its own goroutine. w is a private capture that
// holds only what the work reads and writes, so the request goroutine and the job share no field. w is read only
// after done is closed.
type accJob struct {
	done chan struct{}
	w    *capture
}

// accEnd hands the thread, the forwarded body and the operations to the accountant and returns at once. The
// parsing, hashing and bookkeeping run on another goroutine; finish waits for them (accWait) before it prices the
// request, so a request's record is complete before the request is priced. The order of two requests of one thread
// is usual, not guaranteed: finish runs after the response is flushed, so a client can send the next turn first.
// The library recomputes a figure when another request of the thread intervened (Result.Recomputed). Nil-safe; a no-op when accBegin did not note a request.
func (c *capture) accEnd(th thread.Result, forwarded []byte, ops []accountant.Operation) {
	defer c.timed("accEnd")()
	if c == nil || c.savings == nil || !c.accOpen || c.accJob != nil {
		return
	}
	w := &capture{savings: c.savings, provider: c.provider, pings: c.pings, accClient: c.accClient, accClientOf: c.accClientOf, accPreDefer: c.accPreDefer, accMeta: c.accMeta,
		route: c.route}
	job := &accJob{done: make(chan struct{}), w: w}
	meta, client := c.accMeta, c.accClient
	ops = append([]accountant.Operation(nil), ops...)
	// Publish the job last: finish waits for a published job, so nothing that can fail may sit between this line
	// and the go statement.
	c.accJob = job
	go func() {
		defer close(job.done)
		w.accRun(meta, client, th, forwarded, ops)
	}()
}

// accWait joins the accountant's work and takes its results into c. Idempotent. Nil-safe.
func (c *capture) accWait() {
	defer c.timed("accWait")()
	if c == nil || c.accJob == nil {
		return
	}
	job := c.accJob
	<-job.done
	c.accJob = nil
	c.accReq, c.accThread, c.accPingWindow, c.accFacts = job.w.accReq, job.w.accThread, job.w.accPingWindow, job.w.accFacts
	c.inherits, c.hasInherit = job.w.inherits, job.w.hasInherit
	c.accClientBody, c.accForwardedBody = job.w.accClientBody, job.w.accForwardedBody
	c.accClientBP, c.accForwardedBP = job.w.accClientBP, job.w.accForwardedBP
	c.accForwardedRaw = job.w.accForwardedRaw
	if job.w.accNoResult != "" {
		c.accNoResult = job.w.accNoResult
	}
}

// accRun opens the record and ends it. It runs off the request path, on the job's private capture.
//
// The savings record is a side figure. A panic while hashing a hostile body must cost that figure only: the
// request is already on its way, and a panic on this goroutine would end the process. The record is dropped, and
// the event books no saving (issue #918).
func (c *capture) accRun(meta accountant.RequestMeta, client []byte, th thread.Result, forwarded []byte, ops []accountant.Operation) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("accountant: the record panicked; the request is recorded with no saving", "panic", p)
			c.accDrop()
		}
	}()
	// The client body the accountant reads is built by the library (lifecycle.Pre.Account), here, off the
	// request path (#1059).
	if c.accClientOf != nil {
		client = c.accClientOf()
	}
	c.accClient = client
	c.accReq = c.savings.begin(meta, client)
	c.accEndNow(th, forwarded, ops)
}

// accEndNow records the thread, the forwarded body and the operations (accrec.Recorder.Record holds the rules).
func (c *capture) accEndNow(th thread.Result, forwarded []byte, ops []accountant.Operation) {
	if c.accReq == nil {
		return
	}
	// Set before the record runs, so a panic inside it still leaves the thread named, as it always did.
	c.accThread = accrec.ThreadID(th.ID)
	parent, hasParent := th.InheritsFrom()
	c.inherits, c.hasInherit = parent, hasParent // copied back by accWait for events.Request.Thread (Sub-plan C2)
	// Set before Record runs too (same reason as accThread, two lines up): a panic inside Record
	// (accDrop's other call site, a hostile body) still leaves the real forwarded bytes on this
	// capture, so emitEvent's own fallback parse (Sub-plan C6a's known-gap fix) reads the body that
	// actually went upstream, not the empty value a panic partway through Record would otherwise
	// leave behind.
	c.accForwardedRaw = forwarded
	out := c.savings.Record(c.accReq, accrec.RecordIn{
		Meta: c.accMeta, Client: c.accClient, PreDefer: c.accPreDefer, Forwarded: forwarded, Ops: ops,
		ThreadID: th.ID, Parent: parent, HasParent: hasParent,
		Provider: bschemas.ModelProvider(c.provider), Route: c.route, Pings: c.pings,
	})
	c.accThread, c.accPingWindow, c.accFacts = out.Thread, out.Facts.PingWindow, out.Facts
	c.accClientBody, c.accForwardedBody = out.Client, out.Forwarded
	c.accClientBP, c.accForwardedBP = out.ClientBP, out.ForwardBP
	if out.NoResult != "" {
		c.accNoResult = out.NoResult
	}
}

// accDeferralUnplaced names why a request books no figure when its deferral cannot be placed. The log line says
// acc_fallback deferral_unplaced (noResultWhy). The stored fallback of the event is no_result.
const accDeferralUnplaced = accrec.DeferralUnplaced

// accBilled is the body the accountant records. A request deferral did not change returns the forwarded body. A
// deferral whose stub cannot be placed (a stub that would not be smaller than its definition) also returns the
// forwarded body, and sets accNoResult so the event books no figure and the sum check does not turn it into a
// wrong one. A tool the client deferred itself is left as it is (ownDeferred).
func (c *capture) accBilled(forwarded []byte) []byte {
	b, noResult := accrec.BilledForwarded(forwarded, c.accPreDefer)
	if noResult != "" {
		c.accNoResult = noResult
	}
	return b
}

// envelopeOpsFor is accrec.EnvelopeOpsFor for this request's client body.
func (c *capture) envelopeOpsFor(billed []byte) []accountant.Operation {
	return accrec.EnvelopeOpsFor(c.accClient, billed, c.accPreDefer)
}

// entryFacts is accrec.EntryFacts with the proxy's ping store.
func entryFacts(provider bschemas.ModelProvider, model string, forwarded []byte, pings *PingStore,
	session string, t accountant.Thread) accountant.EntryFacts {
	return accrec.EntryFacts(provider, model, forwarded, pings, session, t) // a nil store has no facts (Peek is nil-safe)
}

// accBilledTTL applies accrec.Recorder.LowerTTL, which holds the accountant's rule (record.BilledTTL): it sets the entry TTL to the tier the response billed, when a gateway downgraded the tier
// the request asked for (1h). It runs after the usage arrives and before Compute, which reads the facts'
// TTL for the verdict and stores it as the entry's TTL. Without it the library treats a gap of 5 to 60
// minutes as hot and can overstate a rescue by up to 55 minutes of idle time.
//
// The rule is keepalive.HeadLifetimeOneHour's: a write any token of which bills at 1 hour lives 1 hour (the head of a mixed write counts). A write bills its tier on the tokens it
// wrote; a turn that wrote nothing bills none and keeps the thread's last billed tier (issue #1078). A
// thread with no earlier write has none to keep, so the asked tier stands. Only an exact lifetime has a TTL
// that can be lowered: a minimum (OpenAI) has no tier. SharedWarm was judged with the asked TTL at accEnd
// and is not redone; it matters only when another thread of the session touched the entry. Nil-safe.
func (c *capture) accBilledTTL(u Usage) {
	defer c.timed("accBilledTTL")()
	if c == nil || c.accReq == nil {
		return
	}
	c.accFacts = c.savings.LowerTTL(c.accReq, c.accMeta.Session, c.accThread, c.accFacts, u.CacheWrite, u.CacheWrite1h)
}

// accCapture returns the capture the accountant runs on. With the dashboard on it is cp. With the dashboard off it is
// a lean capture that holds only what the accountant reads, so the accountant runs on every request (#1451). It is
// nil when the handler has no savings tracker. The lean capture has no recorder: finish sends it to
// finishAccountant, and no dashboard code runs on it.
// cl and project are the same facts newCapture would have set on cp (agent.Client, the directory
// the agent was started in): the accountant's lean capture needs them too, since Sub-plan C2 (the
// events stream) reads tenant/agent/project off whichever capture it runs on, dashboard on or off.
func (h *Handler) accCapture(cp *capture, start time.Time, provider, route string, tn *Tenancy, cl agent.Client, project string) *capture {
	if cp != nil {
		return cp
	}
	if h == nil || h.savings == nil {
		return nil
	}
	return &capture{pricer: h.opts.Prices, route: route, provider: provider, start: start, savings: h.savings, accMu: new(sync.Mutex),
		pings: h.opts.Pings, metrics: h.opts.MetricsSink, observe: tn.Mode == components.ModeObserve, timing: &reqTiming{}, events: h.opts.Events,
		triggers: h.triggers,
		// hosted is the same rule as newCapture (dashcapture.go): a hosted server has no zone of its
		// own user, so accrec.TZOffsetMin must see it here too, on the lean capture the dashboard-off
		// path runs the accountant.request event on (context-guru#1911).
		hosted: h.opts.Tenants != nil,
		tenant: tn.ID, agent: cl, project: project}
}

// accCompute joins the accountant's job and prices the request once, then books the metrics. It is idempotent: the
// first call with a billed usage prices, and later calls return the same Result. ok is false when the request books
// no figure (see accrec.Recorder.Price for the rules). It reads sizes, hashes and token counts only. Nil-safe.
func (c *capture) accCompute(usage Usage, usageOK bool) (accountant.Result, bool) {
	if c == nil {
		return accountant.Result{}, false
	}
	if c.accMu != nil {
		c.accMu.Lock() // the ledger's hook and the finish goroutine can both ask
		defer c.accMu.Unlock()
	}
	c.accWait()
	if c.accReq != nil && usageOK && !c.accDone {
		c.accDone = true
		out := c.savings.Price(c.accReq, accrec.PriceIn{
			Status: c.status, Rounds: c.rounds, NoResult: c.accNoResult, Usage: usage.accrec(),
			BeforeCompute: func() { c.accBilledTTL(usage); c.accDeferSpend(usage); c.accCallSpend() },
			// The metrics are booked before the rescue counter and the ping-facts drop, as they always were.
			AfterCompute: func(res accountant.Result) {
				c.observeMetrics(res, usage.accrec().Accountant(), int(usage.Output))
				c.observeOperatorSpend(res)
			},
			Session: c.accMeta.Session, Thread: c.accThread, KaPings: c.kaPings, PingWindow: c.accPingWindow, Pings: c.pings,
		})
		c.accNoResult = out.NoResult
		if out.Priced {
			r := out.Result
			c.accRes = &r
		}
	}
	if c.accRes == nil {
		return accountant.Result{}, false
	}
	return *c.accRes, true
}

// accFigure is the request's accountant figure in dollars: accountant.Figure, priced with the host pricer at the
// prompt size of each side (PriceAt, Price.At). ByComponent is keyed by operator. It works with or without the
// dashboard, and it can be called at any time after the response: it joins the job and prices the request if finish
// has not (accCompute), so the order of the two does not matter. ok is false when the request books no figure: no
// billed usage, a rejected or multi-round request, an observe run, no model price, a request that accrec.Gate
// refuses (the same gate as the dashboard row: dropped operations, checks, unpriced, size, rows), or any panic. It never changes the request. It is the hook for the deferral ledger (deferLedger).
func (c *capture) accFigure(ctx context.Context, usage Usage, usageOK bool) (fig accountant.USDFigure, ok bool) {
	if c == nil || c.pricer == nil || c.model == "" {
		return accountant.USDFigure{}, false
	}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("accountant: the figure panicked; the request books no figure", "panic", p)
			fig, ok = accountant.USDFigure{}, false
		}
	}()
	res, have := c.accCompute(usage, usageOK)
	if !have {
		return accountant.USDFigure{}, false
	}
	if _, priced := c.pricer.Price(ctx, c.model); !priced {
		return accountant.USDFigure{}, false
	}
	fig = accountant.Figure(accountant.FigureInput{
		Model: c.model, At: c.start, Output: int(usage.Output), Result: res,
		Billed: usage.accrec().Accountant(),
	}, modelinfo.ChainRates(c.pricer))
	// The dashboard row's gate, so a request the row refuses books no figure here either (accrec.Gate).
	in := accrec.GateIn{Observe: c.observe, OpsDropped: c.trace.OpsDropped, Rows: accrec.GateRowsOf(c.trace.Run)}
	if reason, _ := accrec.Gate(res, fig, in); reason != "" {
		return accountant.USDFigure{}, false
	}
	return fig, true
}

// finishAccountant ends a request that has no dashboard. It runs on its own goroutine, off the client's path. It prices the request (which books the metrics), drops the
// record and keeps the thinking counts. Fail open: a panic here costs the figure only.
func (c *capture) finishAccountant(usage Usage, usageOK bool) {
	failOpenAccountant("finish", func() {
		defer func() { c.savings.drop(c.accReq) }() // a closure: accReq is set by the join in accCompute
		c.accCompute(usage, usageOK)
		// cache.host_miss_reason (issue #1912), dashboard-off path. Before emitEvent, so the event
		// carries it; fail open (#1510): a panic here costs this row's attribution only.
		failOpenAccountant("cache attribution", func() { c.attributeHostMissReason(usage, usageOK) })
		// After accCompute, so the record carries the figure when there is one (emitEvent).
		failOpenAccountant("events", func() { c.emitEvent(usage, usageOK) })
		c.runDeferBook()
		if usageOK && !c.rejected() {
			c.savings.recordThinking(usage.Thinking)
		}
		c.savings.finished(c, usage, usageOK)
	})
}

// attributeHostMissReason fills c.accHostMissReason (cache.host_miss_reason, issue #1912) on the
// DASHBOARD-OFF path. It is finishAccountant's own counterpart of dashcapture.go's cache
// attribution: same verdict function (cachecause.Attribute), same wire mapping
// (cachecause.HostMissReason), but its per-thread history is c.savings.missHist
// (cachecause.History) rather than dash.Recorder — see that type's doc comment for why, and for
// the rules the dashboard-on path keeps instead.
//
// The history this proxy mode can offer Attribute is narrower than the dashboard's: with no
// dash.Inventory (c.inv is nil when the dashboard is off), this path never reads a tool
// declaration digest or a system-prompt hash, so it can name model_changed, bypass_flip and
// concurrent, but never tools_changed or system_changed — those land on CacheUnknown instead of
// CachePrefixChange, which is the safe direction (a miss this path cannot explain is never
// mislabeled). cachecause.PrefixFacts already treats an unset hash as "not read, no evidence"
// (see its differs helper), so leaving those fields at their zero value is the correct way to
// say "unknown", not a shortcut.
//
// The verdict sequence itself (History.Observe -> Attribute -> HostMissReason) already lives in
// cachecause, a library package; this function is only the host-side glue a proxy needs to feed
// it its own thread key, usage and TTL -- the same shape dashcapture.go's pre-existing cache
// attribution call already has for the dashboard-on path. Cortex gets the identical call once it
// adopts this release; see the PR for #1912.
//
//arch:ok h7 see the paragraph above
func (c *capture) attributeHostMissReason(usage Usage, usageOK bool) {
	if c == nil || c.savings == nil || c.savings.missHist == nil {
		return
	}
	key := thread.Key(c.accMeta.Session, c.accThread)
	cur := cachecause.PrefixFacts{
		Model: c.model, Bypassed: c.trace.Bypassed, Messages: c.trace.Messages,
		TS:      c.start.UnixMilli(),
		OneHour: keepalive.HeadLifetimeOneHour(usage.CacheWrite, usage.CacheWrite1h, false),
		NoWrite: usage.CacheWrite == 0,
	}
	if usageOK {
		cur.PromptTokens = lifecycle.BilledTokens(usage.FreshInput, usage.CacheRead, usage.CacheWrite)
	}
	if run := c.trace.Run; run != nil {
		cur.Rewrote = !cur.Bypassed && run.TokensAfter < run.TokensBefore
	}
	commit := usageOK && !c.rejected()
	cause, gapMs, seenSession, seenModel, prevPromptTokens, prevOneHour := c.savings.missHist.Observe(key, cur, commit)
	age := gapMs
	if gapMs >= 0 {
		age = apply.EntryAgeMs(gapMs, cur.TS, c.kaRefreshedAt)
	}
	ttlMs := apply.BilledLifetimeMs(bschemas.ModelProvider(c.provider), c.model, prevOneHour)
	var cacheRead, cacheWrite int64
	if usageOK {
		cacheRead, cacheWrite = usage.CacheRead, usage.CacheWrite
	}
	reason, _ := cachecause.Attribute(seenSession, seenModel, age, ttlMs, cause, cacheRead, cacheWrite, prevPromptTokens)
	c.accHostMissReason = cachecause.HostMissReason(reason)
}

// failOpenAccountant runs one accountant step and, on a panic, logs it and drops the step: the request books no figure
// for it, and what runs after the step still runs (#1504). The steps that run in the handler's terminal defer use it,
// so a panic does not cost the dashboard row, stopEarlyScan or the request's log line.
func failOpenAccountant(what string, step func()) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("accountant: "+what+" panicked; the request books no figure for it", "panic", p)
		}
	}()
	step()
}

// accDeferSpend reports the search-turn costs of a deferred request to the accountant as spend operations on the
// tooldefer operator (#1441), so the one figure for deferral holds them. It runs before Compute. Nil-safe.
func (c *capture) accDeferSpend(usage Usage) {
	d := c.deferFacts
	if c.accReq == nil || d == nil || !d.spendOK {
		return
	}
	for _, op := range accrec.DeferSpendOps(d.spend, c.savings.RatioFor(c.accReq, usage.accrec())) {
		c.accReq.Add(op)
	}
}

// accCallSpend books the model calls of the request's run as spend operations, so the request's figure and its
// accountant.request event carry their cost: the inline calls (accrec.CallOps), and the late calls that the run
// took from an earlier request's deferred record (accrec.LateSpendOps, detached spends on this request). The
// proxy's record hook sends the late call's event only (CallBooking{Event: true}), so the late spend is booked
// here in both modes: the figure is the same with events on and off. It
// keeps their call facts for emitEvent (HostFacts.Ops.Calls). Each of these calls also gets its own
// accountant.call event (emitCalls, accrec.RunCalls), with the same id, so a query counts it once (§6.15.2). It runs before
// Compute. Nil-safe.
func (c *capture) accCallSpend() {
	if c.accReq == nil {
		return
	}
	ops, facts, _ := accrec.CallOps(c.runCalls, c.pricer, c.start)
	lateOps, lateFacts := accrec.LateSpendOps(c.runCalls, c.pricer, c.start)
	for _, op := range append(ops, lateOps...) {
		c.accReq.Add(op)
	}
	calls := facts.Calls
	for id, f := range lateFacts.Calls {
		if calls == nil {
			calls = map[string]events.CallFacts{}
		}
		calls[id] = f
	}
	c.callFacts = calls
}

// withCallRecordHook registers the proxy's late-call record hook on ctx (components.WithCallRecordHook): each
// late call that this request starts (a detached summary, a sweep question, a keep-alive substitute, a late
// call that failed) gets its accountant.call event when its record is written, priced at this request's start
// (W6.10). The library marks the call EventSent, so the request that later takes the record sends no event
// for it. The proxy has no detached ledger, so the hook books no spend (CallBooking{Event: true}): the request
// that takes the record books it (accCallSpend), as with events off. The hook keeps only the emitter, the tenant,
// the project, the pricer, the start and the raw user key -- not the capture, and not body. ctx unchanged when
// events are off. Nil-safe.
//
// body is the request as it stood when Apply registered this hook (proxy.go's own `b`, before the pipeline
// rewrote it): metadata.user_id is never rewritten by a component, so reading it here, once, gives the SAME
// key RawUserKey(c.agent, c.accClient) would give later, and does not need c.accClient, which accBegin has
// not set yet at registration time (context-guru#1920 review round 1).
func (c *capture) withCallRecordHook(ctx context.Context, body []byte) context.Context {
	if c == nil || c.events == nil {
		return ctx
	}
	em, tenant, project, pricer, start, userKey := c.events, c.tenant, c.project, c.pricer, c.start, accrec.RawUserKey(c.agent, body)
	return components.WithCallRecordHook(ctx, func(session string, call components.ModelCall) {
		if ev, ok := accrec.LateCall(call, accrec.LateCallIn{Session: session, Tenant: tenant, Project: project, UserKey: userKey, ParentAt: start, Pricer: pricer}); ok {
			// x.thread_kind (context-guru#1916): accrec cannot set this itself (CallEvent's own
			// doc comment explains the import cycle), so the caller sets it here, from the SAME
			// id LateCall already gave ev.Thread.ID.
			ev.Extra = cgevents.ThreadKindExtraValue(ev.Thread.ID)
			em.Call(ev)
		}
	}, components.CallBooking{Event: true})
}

// runDeferBook books the deferral ledger's dollars, once, after the accountant has priced the request. Nil-safe.
func (c *capture) runDeferBook() {
	if c == nil || c.deferBook == nil {
		return
	}
	f := c.deferBook
	c.deferBook = nil
	defer func() { // fail open: the closure recovers its own panic; this guards the call itself
		if p := recover(); p != nil {
			slog.Error("tool deferral: the ledger hook panicked; the request books no figure", "panic", p)
		}
	}()
	f()
}

// liveRatioText is the request ratio's text counts for the thread's next turn (#1533). The rule for which ratio a
// thread keeps is accrec.Recorder.RatioTextFor's. This only joins the accountant job first (the record is opened off
// the request path, and finish reads it later), then calls it. It runs before the request is priced, while the forwarded
// body is still held. Fail open: a panic gives 0, 0. Nil-safe.
func (c *capture) liveRatioText(usage Usage, usageOK bool) (tokens, bytes int) {
	if c == nil || c.savings == nil || !usageOK {
		return 0, 0
	}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("accountant: the request ratio panicked; the thread keeps its last ratio", "panic", p)
			tokens, bytes = 0, 0
		}
	}()
	if c.accMu != nil {
		c.accMu.Lock() // the ledger's hook and the finish goroutine can both join the job
		defer c.accMu.Unlock()
	}
	c.accWait() // idempotent: the record is c.accReq only after the job is joined
	if c.accReq == nil {
		return 0, 0
	}
	return c.savings.RatioTextFor(c.accReq, usage.accrec(), c.status, c.rounds)
}
