package proxy

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
)

// emitEvent sends the structural event stream's accountant.request record (accountant/events,
// accountant#85), once per request that accCompute prices. Nil-safe: a no-op when the stream is
// off (c.events nil). Called from accCompute's AfterCompute hook, so it runs exactly once per
// request, at the same point c.observeMetrics already books the push metrics.
//
// This is Sub-plan C2 of the events integration (docs/accountant/events-integration-plan.md): it
// fills what a request-path capture already has — Meta/Thread/Facts/Usage/Result in full, and a
// first, partial HostFacts (Identity.Tenant/Project, Route.Provider/Model/ClientName/Version, the
// full Timing group, Response.Status). Everything else on HostFacts, and Request.Client/Forwarded
// (the body fingerprints)/ClientBP/ForwardBP/Ops, is left at its zero value — the events module's
// E4 rule treats that as "absent, unknown", not wrong data. A later sub-plan fills the rest.
func (c *capture) emitEvent(res accountant.Result, usage Usage) {
	if c == nil || c.events == nil || c.accReq == nil {
		return
	}
	parent := ""
	if c.hasInherit {
		parent = c.inherits
	}
	var timing accrec.TimingIn
	if tm := c.timing; tm != nil {
		timing = accrec.TimingIn{
			T0: tm.t0, LastReqByte: tm.lastReqByte, Forward: tm.forward,
			FirstByte: tm.firstByte, FirstToken: tm.firstToken, End: tm.end,
			Connect: tm.connect, ConnectReused: tm.connectReused,
		}
	}
	host := accrec.BuildHostFacts(accrec.RouteIn{
		Tenant: c.tenant, Project: c.project,
		Provider: c.provider, ModelRequested: c.model,
		ClientName: c.agent.Label, ClientVersion: c.agent.Version,
	}, c.status, timing)
	c.events.Request(events.Request{
		Meta:         c.accMeta,
		Thread:       accountant.Thread{ID: c.accThread, Parent: parent},
		Facts:        c.accFacts,
		Usage:        usage.accrec().Accountant(),
		UsagePresent: true,
		Result:       &res,
		Host:         host,
	})
}
