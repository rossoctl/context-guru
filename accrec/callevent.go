package accrec

import (
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// LateCallIn is what a host knows, beside the call itself, when it reports one late call (LateCall).
type LateCallIn struct {
	// Session, Tenant and Project are the session, the raw tenant id and the raw project of the request that
	// reports the call. The events module hashes the tenant and the project.
	Session, Tenant, Project string
	// At is the time the call started, when the call itself does not say (ModelCall.StartedAt). The zero time
	// uses ParentAt.
	At time.Time
	// ParentAt is the parent request's At. It picks the rate (W6.10), so a late call gets the rates of an
	// inline call of its request.
	ParentAt time.Time
	// Pricer is the host's price chain, the one BuildCostFacts gets.
	Pricer modelinfo.Pricer
}

// IsLateCall says whether c is a late call: a model call that ran after the operations of its parent
// request were sealed (held until the response, run in the background, a retry after an error, or a call in
// place of a keep-alive ping). Its reason is set and is not ReasonInline. A late call is in no request's
// acct.ops: CallOps skips it, and its accountant.call event (LateCall) is its only record (events.md §6.15).
//
// An inline call (ReasonInline) or a call with no reason is not late: it is a spend operation of its request
// (CallOps).
//
// A committed keep-alive substitute (BilledElsewhere, reason substitute) is late too. It gets a call event,
// so a later rewrite that applies its summary (OpsHostFacts.AppliedCalls) names a call that has an event.
// Its cost stays on the ping it replaced, so its call event has no cost (LateCall).
func IsLateCall(c components.ModelCall) bool {
	return c.Reason != "" && c.Reason != components.ReasonInline
}

// LateCall builds the accountant.call event of one late call of a report (Report.Calls), with the shared
// path of W6.10: CallCostOf (accountant.CallCost at the parent request's At) and events.BuildLateCall. The
// host sends the result with Emitter.Call. ok is false when c is not a late call (IsLateCall).
//
// The event carries:
//
//   - the call id (ModelCall.ID, the same id a later rewrite names in OpsHostFacts.AppliedCalls), the parent
//     request id and the parent thread (ThreadID, so "" is "main" as on the request event);
//   - the model and the token tiers, the reason, the component, the purpose and the latency (absent when 0);
//   - the time the call was sent (ModelCall.StartedAt, else LateCallIn.At, else the parent's At);
//   - the outcome from the call's own record: call.status (ModelCall.Status), call.error_kind and outcome
//     "failed" for a transport failure (ModelCall.Failure) or a status of 400 or above, and call.error.* for
//     the provider error class of a 4xx (ErrorClassOf);
//   - the cost, except for a BilledElsewhere call: the ping it replaced already carries that cost, and each
//     dollar is counted once (§6.15.2). Its call.cost and call.currency are absent.
func LateCall(c components.ModelCall, in LateCallIn) (call events.Call, ok bool) {
	if !IsLateCall(c) {
		return events.Call{}, false
	}
	return CallEvent(c, in), true
}

// CallEvent builds the accountant.call event of any model call of a report, late or inline, by the rules of
// LateCall. An inline call (or a call with no reason) is not detached (call.detached false); a late call is. A
// host that books no spend operation for an inline call (CallOps) sends this event as its only record: no
// call is then counted twice (events.md §6.15.2). A host that books the spend operation sets CallFacts.ID to
// the same id (CallOps does).
func CallEvent(c components.ModelCall, in LateCallIn) events.Call {
	id := c.ID
	if id == "" {
		id = components.NewCallID(c.ParentRequestID, c.Component)
	}
	at := c.StartedAt
	if at.IsZero() {
		at = in.At
	}
	if at.IsZero() {
		at = in.ParentAt
	}
	mc := modelCallOf(c)
	var cost *float64
	currency := ""
	if !c.BilledElsewhere {
		cost, currency = CallCostOf(in.Pricer, mc, in.ParentAt)
	}
	var latency *int
	if lat := int(c.LatencyMs); lat > 0 {
		latency = &lat
	}
	call := events.BuildLateCall(events.LateCall{
		Session:         in.Session,
		Thread:          accountant.Thread{ID: ThreadID(c.ParentThread)},
		ID:              id,
		ParentRequestID: c.ParentRequestID,
		At:              at,
		Call:            mc,
		Cost:            cost,
		Currency:        currency,
		Reason:          c.Reason,
		Component:       c.Component,
		Purpose:         components.PurposeOf(c.Component),
		Status:          c.Status,
		Failure:         events.Failure(c.Failure),
		Error:           ErrorClassOf(c.ProviderError),
		LatencyMs:       latency,
		Identity:        events.IdentityFacts{TenantHash: in.Tenant, ProjectHash: in.Project},
	})
	call.Call.Detached = IsLateCall(c) // BuildLateCall sets it for a late call; an inline call is not detached
	return call
}

// RunCalls builds the accountant.call events of the model calls on the reports of one pipeline run
// (RunReport.Components[].Calls): the calls that the run's own components made (inline), and the late calls that
// an earlier request left and this run reports (takeDeferredUsage). Each call is in the result once. A call
// that billed nothing and did not fail is left out: it either never reached the provider, or it answered with no
// usage, and no record of it says more than "nothing happened" (the same rule as CallOps). The order is the
// order of the reports.
//
// This is the one path from a run to its call events. The proxy, the bifrost adapter and Cortex send each
// result with Emitter.Call; none of them builds a call event on its own. A reverted or skipped report still
// lists its calls: the call was made, and the provider billed it.
func RunCalls(run *components.RunReport, in LateCallIn) []events.Call {
	if run == nil {
		return nil
	}
	var out []events.Call
	for _, rep := range run.Components {
		for _, c := range rep.Calls {
			if c.PromptTokens+c.CompletionTokens+c.CacheRead+c.CacheWrite == 0 && !c.FailedUnbilled() {
				continue
			}
			out = append(out, CallEvent(c, in))
		}
	}
	return out
}

// ErrorClassOf maps the provider error class of a 4xx answer (providerfacts.ClassifyProviderError) to the
// resp.error.* and call.error.* facts (events.md §6.6.2). The zero ProviderError (no 4xx, or a body that is
// not an error document) is nil: absent, not an empty group. A number of 0 (the message did not state it) is
// absent too.
func ErrorClassOf(pe providerfacts.ProviderError) *events.ErrorClassFacts {
	if pe == (providerfacts.ProviderError{}) {
		return nil
	}
	return &events.ErrorClassFacts{
		ProviderType: pe.Type,
		Class:        pe.Class,
		PromptTokens: positiveInt(pe.PromptTokens),
		MaxTokens:    positiveInt(pe.MaxTokens),
		LimitTokens:  positiveInt(pe.Limit),
	}
}

// positiveInt is n as an optional int: nil when n is 0 or less (unknown).
func positiveInt(n int64) *int {
	if n <= 0 {
		return nil
	}
	v := int(n)
	return &v
}
