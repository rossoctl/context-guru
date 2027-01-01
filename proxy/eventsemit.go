package proxy

import (
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/schema"
)

// emitEvent sends the structural event stream's accountant.request record (accountant/events,
// accountant#85), once per request the accountant opened (accBegin), whatever way it ended: priced,
// unpriced (no billed usage, a rejected status, a multi-round loop), an upstream failure, or a
// record dropped after a pipeline panic (accDrop). Nil-safe: a no-op when the stream is off
// (c.events nil) or when accBegin never ran (no session, a /compact call, a server-held history, or
// a request a gate refused before the pipeline — and so accBegin — ever ran).
//
// It runs from the two places a request ends, finish (dashboard on) and finishAccountant (dashboard
// off), after accCompute, so Result is the request's own figure when it has one and nil when it does
// not (E4: no figure is absent, not zero). Usage is present only when the response billed it.
//
// The fill is Sub-plan C2's partial HostFacts (docs/accountant/events-integration-plan.md), built by
// the accountant's own events.BuildHostFacts (W6.9): Identity.Tenant/Project,
// Route.Provider/Model/ClientName/Version, the full Timing group (events.TimingFromPoints),
// Response.Status, plus resp.error_kind (events.ErrorKind of the status and the upstream failure,
// Sub-plan C4), resp.stop_reason/
// resp.sse_buffered (Sub-plan C5), and (Sub-plan C6a) the A-sourced §6.5 body structure:
// Request.Client/Forwarded (the accountant.Body values accEndNow's Record call builds for the
// client body and the body sent upstream, on the normal path) and ClientBP/ForwardBP (their own
// breakpoints). The module derives body.in/out.count/bytes/media_bytes/max_bytes, the breakpoint
// list, prefix_at_breakpoints and common_prefix from these alone.
//
// On a record dropped before accEndNow completed (accReq went back to nil via accDrop — a pipeline
// panic before forward, or a panic inside Record itself on a hostile body), accClientBody/
// accForwardedBody stay the zero value: sending them as-is would read as "the body was empty"
// (every body.*.count 0) rather than "never captured," and the events module has no presence flag
// for this group at all (unlike UsagePresent/ToolDeclsKnown) — originally left as a known gap
// needing an accountant module change. It does not: this method instead re-parses the raw bytes
// this capture already has (accrec.FallbackBody, the same accwire.For(raw).Parse Record's own
// parse runs) when accReq is nil. accClient (the client's own raw bytes) is always available by
// then, set in the same statement as accMeta (this method's own guard requires it); accForwardedRaw
// (the raw bytes that actually went upstream) is now set before Record runs, not after, so a panic
// inside Record still leaves it, and the fail-open panic-before-forward path (proxy.go, where
// accEndNow never ran at all) sets it explicitly to accClient's own bytes — the fail-open guarantee
// is that the original goes upstream unchanged, not a guess. Both re-parses are then exact: deterministic,
// and against the Recorder's own read-only Thinking.Lookup table, so they give the identical Body/
// breakpoints Record's own parse would have.
// (Sub-plan C6b) fills the H-sourced message-shape counts (StructureIn/StructureOut.Shape):
// accrec.BuildMessageShape parses c.accClient/c.accForwardedRaw a second time (independently of the
// Client/Forwarded fallback above, since accountant.Body carries no block-type information at all).
// Both sides are now present and real on every record this method sends, dropped or not, since
// accForwardedRaw is always set by the time this runs (the same fix above).
// (Sub-plan C6c) fills trigger.kind/trigger.basis (Host.Trigger): accrec.BuildTriggerInput reads
// the client body's own last transcript entry and the host's own already-known facts (hasInherit,
// RequestMeta.Compaction, accClientBody's own cumulative hash), and c.triggers.Classify applies
// events.md §6.5.1's ordered rule table, consulting and updating the thread's own small stored
// history (the previous client-body hash, whether the thread ever had tools, the previous
// response's stop_reason) along the way. (Sub-plan C6d) fills tools.decl/tools.decl_known
// (Host.ToolDecls/ToolDeclsKnown): accrec.BuildToolDecls reads the client body's own "tools"
// array, in order, then the forwarded body's for any entry the client did not name (state
// "added"); its Kind="builtin" and Search checks go through agent.Client and tooldefer's own
// search-tool names, never a second list of this host's own.
// BuildTriggerInput now also fills trigger.tool_results_by/.tool_errors/.tool_result_bytes/
// .parallel, keyed by the raw tool NAME its call_id resolves to — the events module's own
// encodeTrigger resolves that name to the real tool key against Host.ToolDecls, so this host
// never computes a tool key itself.
// (Sub-plan C7) fills StructureIn/StructureOut's remaining H-sourced fields, §6.5's per-section
// tokens and tokens_basis: accrec.BuildTokenCounts parses c.accClient/c.accForwardedRaw a third
// time (accountant.Body hashes bytes, never tokens; BuildMessageShape counts block types, never
// token counts of a whole section), using accwire.For(raw).Sections so the SAME tools/system/
// messages split as the A-sourced byte counts, not a second guess at the boundary. tokens_basis
// is always "estimate": this host makes no provider token-count call on the request path.
// (Sub-plan C8) fills resp.tool_use_by (Host.Response.ToolUseBy): accrec.BuildToolUseBy counts
// usage.ToolUseNames, the response's own tool-call names already read off the same (possibly
// sniffed, not exhaustive) response bytes StopReason comes from — computed independently by the
// keep-alive wait-cause tracker (waitcause.ClassifyWaitingFor), not by this method; this PR only
// counts the existing slice, it does not re-derive it.
// (the known gap this doc comment used to name) fills resp.bytes/resp.blk.thinking
// (Host.Response.Bytes/.BlkThinking): accrec.BuildResponseBlocks reads usage.Bytes (the sniffer's
// own running byte total on a streamed response — not limited to its bounded head+tail window,
// since the sniffer counts every byte it is given, only RETAINS a window; len(respBody) on a
// buffered one) and usage.Thinking.Opaques' own length (the same thinking-block table thinkcount
// already keeps). Both are filled only when usageOK, the same gate C9 uses, since the response-
// reading code path that computes them only runs alongside token usage today. resp.blk.text stays
// absent: counting text blocks by type needs a new, per-dialect read of the response's own content
// blocks, which nothing on the request path builds today — left for a later sub-plan.
// (Sub-plan C9) fills tokens.output/tokens.reasoning (Host.Cost.Output/.Reasoning): tokens.output
// is usage.Output as-is, tokens.reasoning is usage.Thinking.Tokens when the provider reported a
// thinking-token count at all (usage.Thinking.HasTokens) — the same table thinkcount already
// keeps to price a returned thinking block at its own count. Both are filled only when usageOK,
// matching req.Usage/req.UsagePresent's own gate: the module emits the whole tokens.* group only
// when usagePresent (unlike cost.*'s money fields, which it emits regardless).
// (Sub-plan C10) fills cost.amount/.estimated/.source/.provenance/.currency (Host.Cost, the rest
// of §6.7): accrec.BuildCostFacts calls modelinfo.PriceSourced(c.pricer, ...) for provenance and
// accountant.RequestCost (the same formula c.accFigure's own pricing reads) for the dollar amount
// and whether it is an estimate. cost.source is always "modelled": nothing in this host ever
// reads a literal dollar figure off a gateway's own response, so there is no "gateway" source to
// tell apart from it. cost.refused stays unfilled (E4): nothing here refuses a cost figure the
// way that field's enum describes — an unpriced model already leaves every field absent, which
// is "unknown", not "refused".
// parentThread is this request's own thread.parent: c.inherits only when c.hasInherit, "" for a
// nil capture or a request with no parent. The ONE place this rule is written (context-guru#1915
// review round 1): emitEvent below and the Touch closure (proxy.go) both call it, so a ping's own
// thread.parent always hashes to the same id_hash as its parent request's. Nil-safe like reqT0
// (proxy/reqtiming.go).
func (c *capture) parentThread() string {
	if c == nil || !c.hasInherit {
		return ""
	}
	return c.inherits
}

// rawProject is this request's own raw project, "" for a nil capture. Named "raw" because
// `project` is already c.project's own field name; a method cannot share it. Nil-safe like reqT0.
func (c *capture) rawProject() string {
	if c == nil {
		return ""
	}
	return c.project
}

// Ops.Calls holds the inline call spends (accCallSpend) and Ops.AppliedCalls names the call whose summary a splice applied (#1844).
func (c *capture) emitEvent(usage Usage, usageOK bool) {
	if c == nil || c.events == nil || c.evSent || c.accMeta.RequestID == "" {
		return
	}
	c.evSent = true
	parent := c.parentThread()
	// accThread is set, to "main" or a real id, only once the record ends (accEndNow) — never to ""
	// itself, since accrec.ThreadID never returns "". A record dropped before that falls back to the
	// tracker's own thread id, noted by noteThread earlier in the same Observed callback that opens
	// the record (proxy.go), so it is already set by the time accBegin — and so accMeta.RequestID —
	// is. c.thread is "" for the primary thread itself (thread.Primary's own value), so the fallback
	// must still normalize it through accrec.ThreadID rather than skip it as if unset.
	threadID := c.accThread
	if threadID == "" {
		threadID = accrec.ThreadID(c.thread)
	}
	var timing events.TimingPoints
	if tm := c.timing; tm != nil {
		timing = events.TimingPoints{
			Start: tm.t0, LastRequestByte: tm.lastReqByte, Forward: tm.forward,
			FirstByte: tm.firstByte, FirstToken: tm.firstToken, End: tm.end,
			Connect: tm.connect, ConnectReused: tm.connectReused,
		}
	}
	// wire is the response's own dialect (Chat Completions, Responses, or Anthropic Messages, the
	// last also covering Bedrock/Vertex and anything else that relays an Anthropic-shaped body),
	// the same call every dialect-aware reader on the request path makes (proxy.go, prefixask.go).
	wire := schema.WireFor(c.provider, c.route)
	var sseBuffered *bool
	if c.sseObserved {
		b := c.sseBuffered
		sseBuffered = &b
	}
	stopReason := accrec.StopReasonKind(wire, usage.StopReason)
	host := events.BuildHostFacts(events.RouteInput{
		Tenant: c.tenant, Project: c.project,
		Provider: c.provider, ModelRequested: c.model,
		ClientName: c.agent.Label, ClientVersion: c.agent.Version,
	}, events.ResponseInput{
		Status: c.status, Failure: c.upFailure,
		StopReason: stopReason, SSEBuffered: sseBuffered,
	}, timing)
	// model.context_window/.context_window_exact (§6.3): the window the library resolved this
	// request's apply call with (apply.Trace.Limits, the same figure accBegin's own Window arg
	// above reads through Limits.ForAccountant()). cgevents.SetContextWindow leaves both fields
	// absent when the window is unknown (0), matching Cortex's own gate in routeHostFields.
	cgevents.SetContextWindow(&host.Route, c.trace.Limits.Window, c.trace.Limits.WindowExact)
	// time.tz_offset_min: the same rule and the same start time as the dashboard's strategy meta
	// (dashcapture.go fillStrategyMeta), so the two never disagree (context-guru#1911).
	host.Timing.TZOffsetMin = accrec.TZOffsetMin(c.start, !c.hosted)
	// user_hash (section 6.2, context-guru#1908): the raw key is accrec.RawUserKey (session.UserKey of
	// c.agent.UserID(c.accClient), the SAME rule dashcapture.go own dashboard path already used,
	// now the one implementation). The accountant module hashes it; it is never sent raw.
	host.Identity.UserHash = accrec.RawUserKey(c.agent, c.accClient)
	// cache.host_phase (§6.8 H field, context-guru#1912): this host's own cold verdict, from
	// apply's cold decision on c.trace (noteTrace; the same Trace the dashboard and cg.* read),
	// not re-derived here — apply.HostCachePhase is the one mapping from (cold, known) to the
	// three strings cache.host_phase accepts. Left at "" (HostMissReason) is not this issue's
	// scope: see context-guru#1912 and its other follow-up PR. acct.estimate_held is filled
	// below, once c.accRes is known.
	host.Cache.HostPhase = apply.HostCachePhase(c.trace.ColdCache, c.trace.ColdCacheKnown)
	host.StructureIn.Shape = accrec.BuildMessageShape(wire, c.accClient)
	host.StructureOut.Shape = accrec.BuildMessageShape(wire, c.accForwardedRaw)
	host.StructureIn.ToolsTokens, host.StructureIn.SystemTokens, host.StructureIn.MessagesTokens, host.StructureIn.TokensBasis = accrec.BuildTokenCounts(c.accClient)
	host.StructureOut.ToolsTokens, host.StructureOut.SystemTokens, host.StructureOut.MessagesTokens, host.StructureOut.TokensBasis = accrec.BuildTokenCounts(c.accForwardedRaw)
	host.Response.ToolUseBy = accrec.BuildToolUseBy(usage.ToolUseNames)
	triggerKey := accrec.ThreadTriggerKey(c.tenant, c.accMeta.Session, threadID)
	var bodyHash uint64
	hasBodyHash := len(c.accClientBody.Pos) > 0
	if hasBodyHash {
		bodyHash = c.accClientBody.Pos[len(c.accClientBody.Pos)-1].Hash
	}
	triggerIn := accrec.BuildTriggerInput(wire, c.accClient, c.hasInherit, c.accMeta.Compaction != "", 0, bodyHash, hasBodyHash, c.agent)
	host.Trigger = c.triggers.Classify(triggerKey, triggerIn)
	c.triggers.RecordStopReason(triggerKey, stopReason)
	host.ToolDecls, host.ToolDeclsKnown = accrec.BuildToolDecls(wire, c.accClient, c.accForwardedRaw)
	// cache.host_miss_reason (§6.8, issue #1912): "" (no attribute sent) on a hit, and whenever the
	// dashboard is off -- c.accHostMissReason is set only by the dashboard-on path (dashcapture.go).
	host.Cache.HostMissReason = c.accHostMissReason
	// cg.* (accountant/events §6.9.1-§6.9.3, package cgevents): c.cg is nil only for a request the
	// engine never ran on at all (no session identity, or an empty body -- proxy.go's own early
	// returns before noteCGEngineFacts), the correct "no engine" answer (a nil *CGEngineFacts
	// means the whole cg.* group does not apply, events/cgengine.go's own doc comment), not a
	// zero value standing in for it.
	// noteCGExpand fills c.cg.Expand from this capture's own expandAcc here, right before host.CG
	// reads c.cg, so it runs for both capture modes this method itself runs on (dashboard on: the
	// finish path; dashboard off: finishAccountant's own call here).
	c.noteCGExpand()
	host.CG = c.cg
	host.Ops.AppliedCalls = c.accApplied // acct.ops[].applied_call: set by noteAppliedCalls, nil when none
	// acct.ops[].call of the call spends this request booked (accCallSpend), keyed by operation id: the same
	// ids as the call events (sendRunCalls), so a query counts each call once (§6.15.2).
	host.Ops.Calls = c.callFacts
	// accClientBody/accForwardedBody are the zero value when accEndNow never completed (a drop:
	// accReq went back to nil via accDrop; this method's own guard above already requires accBegin
	// to have run at all). A false "body was empty" (body.in/out.*.count all 0) is worse than one
	// extra parse re-deriving the real counts from the raw bytes this capture already has
	// (accrec.FallbackBody; Sub-plan C6a's known-gap fix) -- the same parse accEndNow's own Record
	// call would have run, just run here instead of never.
	clientBody, clientBP := c.accClientBody, c.accClientBP
	forwardedBody, forwardBP := c.accForwardedBody, c.accForwardedBP
	if c.accReq == nil {
		clientBody, clientBP = accrec.FallbackBody(c.accClient, c.savings.Thinking.Lookup)
		forwardedBody, forwardBP = accrec.FallbackBody(c.accForwardedRaw, c.savings.Thinking.Lookup)
	}
	req := events.Request{
		Meta:      c.accMeta,
		Thread:    accountant.Thread{ID: threadID, Parent: parent},
		Facts:     c.accFacts,
		Host:      host,
		Client:    clientBody,
		Forwarded: forwardedBody,
		ClientBP:  clientBP,
		ForwardBP: forwardBP,
		// x.thread_kind (context-guru#1916): threadID already carries "main" or this engine's own
		// "a:"/"p:" shape (accrec.ThreadID's own translation, a few lines up), so cgevents.ThreadKind
		// reads it directly.
		Extra: cgevents.ThreadKindExtraValue(threadID),
	}
	if usageOK {
		req.Usage, req.UsagePresent = usage.accrec().Accountant(), true
		req.Host.Cost.Output, req.Host.Cost.Reasoning = accrec.BuildTokensCost(usage.Output, usage.Thinking)
		cost := accrec.BuildCostFacts(c.pricer, c.model, c.start, req.Usage, usage.Output)
		req.Host.Cost.Amount, req.Host.Cost.Estimated = cost.Amount, cost.Estimated
		req.Host.Cost.Source, req.Host.Cost.Provenance, req.Host.Cost.Currency = cost.Source, cost.Provenance, cost.Currency
		req.Host.Response.Bytes, req.Host.Response.BlkThinking = accrec.BuildResponseBlocks(usage.Bytes, usage.Thinking)
	}
	if c.accRes != nil {
		res := *c.accRes
		req.Result = &res
		// acct.estimate_held (§6.8 H field, context-guru#1912): true when the library could not
		// rule out a break (penalty_unknown) and held its figure out of the books (issue #915).
		// accrec.Held reads only the Result, so the dashboard and this path agree.
		held := accrec.Held(res)
		req.Host.Cache.EstimateHeld = &held
	}
	c.events.Request(req)
}

// noteUpstreamErr keeps the failure class of an upstream call that got no response
// (events.FailureOf). clientGone is whether the client's own request context ended. The error text
// itself is never kept. Nil-safe.
func (c *capture) noteUpstreamErr(err error, clientGone bool) {
	if c != nil {
		c.upFailure = events.FailureOf(err, clientGone)
	}
}

// emitCalls sends one accountant.call event for each model call on the reports of the pipeline run: the calls
// the run's components made (inline) and the late calls an earlier request left (#1844). It runs once for a
// capture and needs no accountant record, so a request that books no figure still reports its calls. Nil-safe.
// Observe mode has no trace on the request path (applyMode gives the zero trace): its off-path run sends its calls
// itself (Handler.observe), with sendRunCalls.
func (c *capture) emitCalls(tr apply.Trace) {
	if c == nil || c.events == nil || c.callsSent || tr.Run == nil || tr.Session == "" {
		return
	}
	c.callsSent = true
	sendRunCalls(c.events, tr, c.tenant, c.project, accrec.RawUserKey(c.agent, c.accClient), c.start, c.pricer)
}

// sendRunCalls sends one accountant.call event for each model call of the run on tr, built by accrec.RunCalls
// (events.md section 6.15). It is the one send path, for the request path (capture.emitCalls) and for the off-path
// run of observe mode. The calls are metadata only: ids, a model name, token counts, a cost, a status and an error
// class. A late call that a run replays was cleared from the store when it was read (takeDeferredUsage), so no
// call is sent twice. A no-op when the stream is off (em nil) or the run has no session. Fails open: a panic loses
// the events and nothing else.
//
// userKey is the parent request's raw person key (accrec.RawUserKey), "" when the caller has none (context-guru#1908).
func sendRunCalls(em *events.Emitter, tr apply.Trace, tenant, project, userKey string, at time.Time, pricer modelinfo.Pricer) {
	if em == nil || tr.Run == nil || tr.Session == "" {
		return
	}
	failOpenAccountant("call events", func() {
		for _, call := range accrec.RunCalls(tr.Run, accrec.LateCallIn{
			Session: tr.Session, Tenant: tenant, Project: project, UserKey: userKey, ParentAt: at, Pricer: pricer,
		}) {
			// x.thread_kind (context-guru#1916): see accrec.CallEvent's own doc comment for why
			// accrec cannot set this itself. call.Thread.ID is the SAME id accrec.threadOf gave it.
			call.Extra = cgevents.ThreadKindExtraValue(call.Thread.ID)
			em.Call(call)
		}
	})
}

// noteAppliedCalls keeps the applied-call facts of the request for emitEvent. Nil-safe.
func (c *capture) noteAppliedCalls(applied map[string]string) {
	if c != nil {
		c.accApplied = applied
	}
}
