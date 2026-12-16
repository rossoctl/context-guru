package proxy

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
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
// The fill is Sub-plan C2's partial HostFacts (docs/accountant/events-integration-plan.md):
// Identity.Tenant/Project, Route.Provider/Model/ClientName/Version, the full Timing group,
// Response.Status, plus resp.error_kind for a known failure (Sub-plan C4), and resp.stop_reason/
// resp.sse_buffered (Sub-plan C5). Everything else on HostFacts, and
// Request.Client/Forwarded/ClientBP/ForwardBP/Ops, stays at its zero value — absent, unknown —
// until a later sub-plan fills it.
func (c *capture) emitEvent(usage Usage, usageOK bool) {
	if c == nil || c.events == nil || c.evSent || c.accMeta.RequestID == "" {
		return
	}
	c.evSent = true
	parent := ""
	if c.hasInherit {
		parent = c.inherits
	}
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
	var timing accrec.TimingIn
	if tm := c.timing; tm != nil {
		timing = accrec.TimingIn{
			T0: tm.t0, LastReqByte: tm.lastReqByte, Forward: tm.forward,
			FirstByte: tm.firstByte, FirstToken: tm.firstToken, End: tm.end,
			Connect: tm.connect, ConnectReused: tm.connectReused,
		}
	}
	errKind := c.upErrKind
	if errKind == "" {
		errKind = accrec.StatusErrorKind(c.status)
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
	host := accrec.BuildHostFacts(accrec.RouteIn{
		Tenant: c.tenant, Project: c.project,
		Provider: c.provider, ModelRequested: c.model,
		ClientName: c.agent.Label, ClientVersion: c.agent.Version,
	}, accrec.ResponseIn{
		Status: c.status, ErrorKind: errKind,
		StopReason: accrec.StopReasonKind(wire, usage.StopReason), SSEBuffered: sseBuffered,
	}, timing)
	req := events.Request{
		Meta:   c.accMeta,
		Thread: accountant.Thread{ID: threadID, Parent: parent},
		Facts:  c.accFacts,
		Host:   host,
	}
	if usageOK {
		req.Usage, req.UsagePresent = usage.accrec().Accountant(), true
	}
	if c.accRes != nil {
		res := *c.accRes
		req.Result = &res
	}
	c.events.Request(req)
}

// noteUpstreamErr keeps the resp.error_kind of an upstream call that got no response
// (accrec.UpstreamErrorKind). clientGone is whether the client's own request context ended. The
// error text itself is never kept. Nil-safe.
func (c *capture) noteUpstreamErr(err error, clientGone bool) {
	if c != nil {
		c.upErrKind = accrec.UpstreamErrorKind(err, clientGone)
	}
}
