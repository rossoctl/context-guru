package accrec

import (
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// LateCallIn is what a host knows, beside the call itself, when it reports one late call (LateCall).
type LateCallIn struct {
	// Session, Tenant and Project are the session, the raw tenant id and the raw project of the request that
	// reports the call. The events module hashes the tenant and the project. (Project: from #1859.)
	Session, Tenant, Project string
	// UserKey is the parent request's raw person key (accrec.RawUserKey), "" when the host has none for
	// this call (for example a late call with no parent request body at hand). The events module hashes
	// it (context-guru#1908).
	UserKey string
	// At is the time the call started, when the call itself does not say (ModelCall.StartedAt). The zero time
	// uses ParentAt.
	At time.Time
	// ParentAt is the parent request's At. It picks the rate (W6.10), so a late call gets the rates of an
	// inline call of its request. The zero time uses the call's own start (ModelCall.StartedAt), then At:
	// a deferred record keeps no parent time, and the call starts close to it.
	ParentAt time.Time
	// Pricer is the host's price chain, the one BuildCostFacts gets.
	Pricer modelinfo.Pricer
	// ThreadOf maps the engine's thread id of a call (ModelCall.ParentThread, "" for the primary thread) to the
	// thread id the host's request events carry, when the two differ (Cortex names a header-named agent's
	// thread "a:<id>" in the engine and "<id>" in its accounting). nil uses ThreadID, the proxy's mapping.
	ThreadOf func(engineThread string) string
}

// IsLateCall says whether c is a late call: a model call that ran after the operations of its parent
// request were sealed (held until the response, run in the background, a retry after an error, or a call in
// place of a keep-alive ping). Its reason is set and is not ReasonInline. A late call is in no request's
// acct.ops: CallOps skips it, and its accountant.call event (LateCall) is its only record (events.md §6.15).
//
// An inline call (ReasonInline) or a call with no reason is not late: it is a spend operation of its request
// (CallOps).
//
// A committed keep-alive substitute (BilledElsewhere, reason substitute) is late too, by this rule: CallOps
// and LateSpendOps still skip it (its cost stays on the ping it replaced). But it gets no call event of its
// own (LateCall, owner decision, #1844): the ping's own event already is that call. Before this decision, a
// BilledElsewhere call got a costless call event; a live cloud test showed that event re-sent at the next
// request that replays the record (takeDeferredUsage), doubling the call count though never the cost.
func IsLateCall(c components.ModelCall) bool {
	return c.Reason != "" && c.Reason != components.ReasonInline
}

// LateCall builds the accountant.call event of one late call of a report (Report.Calls), with the shared
// path of W6.10: CallCostOf (accountant.CallCost at the parent request's At) and events.BuildLateCall. The
// host sends the result with Emitter.Call. ok is false when c is not a late call (IsLateCall), and also false
// for a BilledElsewhere call: the ping it replaced already has the one event for it (IsLateCall's own
// comment, #1844).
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
//   - the cost: CallCostOf, priced at the parent request's At. (A BilledElsewhere call never reaches here:
//     LateCall gives it no event at all, so it never needs a cost field.)
//
// THE HOST SETS Call.Host. The library does not know the upstream a call went to, so it leaves
// accountant.ModelCall.Host empty. A host whose rates or route.host_hash depend on the upstream sets it on
// each result (op.Call.Host, event.Call.Host) before it books or sends it. The context-guru proxy leaves it
// empty: its rates depend on the model only.
func LateCall(c components.ModelCall, in LateCallIn) (call events.Call, ok bool) {
	if !IsLateCall(c) || c.BilledElsewhere {
		return events.Call{}, false
	}
	return CallEvent(c, in), true
}

// CallEvent builds the accountant.call event of any model call of a report, late or inline, by the rules of
// LateCall (#1859). An inline call (or a call with no reason) is not detached (call.detached false); a late
// call is. Its call.id is components.CallIDOf, the id CallOps gives the call's spend operation, so a host that
// books the spend (CallFacts.ID) and sends the event counts the call once (events.md §6.15.2).
//
// CallEvent itself leaves the cost absent for a BilledElsewhere call, but RunCalls and LateCall never call it
// for one (#1844): each gives that call no event at all, not merely a costless one.
//
// THE HOST SETS Call.Host on the result, as for LateCall.
func CallEvent(c components.ModelCall, in LateCallIn) events.Call {
	id := c.ID
	if id == "" {
		id = components.CallIDOf(c)
	}
	at := c.StartedAt
	if at.IsZero() {
		at = in.At
	}
	if at.IsZero() {
		at = in.ParentAt
	}
	mc := modelCallOf(c)
	priceAt := in.ParentAt
	if priceAt.IsZero() {
		priceAt = at
	}
	var cost *float64
	currency := ""
	if !c.BilledElsewhere {
		cost, currency = CallCostOf(in.Pricer, mc, priceAt)
	}
	var latency *int
	if lat := int(c.LatencyMs); lat > 0 {
		latency = &lat
	}
	// x.thread_kind (context-guru#1916) is NOT set here: accrec sits below components/offload in
	// the import graph (components/offload's own tests import accrec), and cgevents -- the one
	// function that classifies a thread id into a kind -- imports components/offload itself
	// (cgevents/expand.go), so accrec cannot import cgevents without a cycle. The caller (this
	// engine's own em.Call call sites, proxy/eventsemit.go and proxy/accountant_wire.go) sets
	// Call.Extra on the result instead, from the SAME threadOf(in, c.ParentThread) id this
	// function already gives call.Thread.ID.
	call := events.BuildLateCall(events.LateCall{
		Session:         in.Session,
		Thread:          accountant.Thread{ID: threadOf(in, c.ParentThread)},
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
		Identity:        events.IdentityFacts{TenantHash: in.Tenant, ProjectHash: in.Project, UserHash: in.UserKey},
	})
	call.Call.Detached = IsLateCall(c) // BuildLateCall sets it for a late call; an inline call is not detached
	return call
}

// ErrorClassOf maps the provider error class of a 4xx answer (providerfacts.ClassifyProviderError) to the
// resp.error.* and call.error.* facts (events.md §6.6.2), with the accountant's shared rule (events.ErrorClass):
// nil when the class names nothing (no type, no class, no number kept), so the group is absent, not empty; a
// number of 0 or less, or above math.MaxInt, is absent.
func ErrorClassOf(pe providerfacts.ProviderError) *events.ErrorClassFacts {
	return events.ErrorClass(pe.Type, pe.Class, pe.PromptTokens, pe.MaxTokens, pe.Limit)
}

// RunModelCalls is every model call of a run, in report order: the calls each component made on this request
// (inline) and the late calls a component took from an earlier request's deferred record. A call with no id
// gets components.CallIDOf, the same id CallOps, LateSpendOps, CallEvent and LateCall give it. nil for a nil run.
func RunModelCalls(rr *components.RunReport) []components.ModelCall {
	if rr == nil {
		return nil
	}
	var out []components.ModelCall
	for _, r := range rr.Components {
		for _, c := range r.Calls {
			if c.ID == "" {
				c.ID = components.CallIDOf(c)
			}
			out = append(out, c)
		}
	}
	return out
}

// RunCalls builds the accountant.call events of the model calls on the reports of one pipeline run
// (RunReport.Components[].Calls, RunModelCalls): the calls that the run's own components made (inline), and
// the late calls that an earlier request left and this run reports (takeDeferredUsage). The order is the order
// of the reports. Each call id is in the result once (#1859):
//
//   - A call that billed nothing and did not fail is left out: it either never reached the provider, or it
//     answered with no usage (the same rule as CallOps).
//   - A late call with EventSent set is left out: the host already sent it when its record was written
//     (components.CallRecordHook).
//   - A BilledElsewhere call is left out: the ping it replaced already has the one event for it (IsLateCall's
//     own comment, #1844).
//
// This is the one path from a run to its call events. The proxy, the bifrost adapter and Cortex send each
// result with Emitter.Call; none of them builds a call event on its own. A reverted or skipped report still
// lists its calls: the call was made, and the provider billed it.
func RunCalls(run *components.RunReport, in LateCallIn) []events.Call {
	return eachOnce(RunModelCalls(run), in, func(c components.ModelCall, in LateCallIn) (events.Call, bool) {
		if c.EventSent || c.BilledElsewhere || (c.PromptTokens+c.CompletionTokens+c.CacheRead+c.CacheWrite == 0 && !c.FailedUnbilled()) {
			return events.Call{}, false
		}
		return CallEvent(c, in), true
	})
}

// LateSpendOps maps the late calls of calls to the spend operation a host books for each: the call's id, the
// operator of its component (accwire.Operator), the model, the four tiers and the output, Detached true. A call
// with BilledElsewhere (its cost is on the ping it replaced), with no usage, or SpendBooked (the host booked it when
// its record was written) makes none, and an id makes one operation only. facts are the operations' acct.ops[].call facts, with CallFacts.ID equal to the call event's
// call.id, so a query counts the call once, from its event (§6.15.2 rule 2). at is the price time, as CallOps.
//
// A host with a detached ledger books them as detached spends. A host that books them on the request that took
// the record (the context-guru proxy) adds them to that request before Compute.
//
// THE HOST SETS Call.Host. The library does not know the upstream a call went to, so it leaves
// accountant.ModelCall.Host empty. A host whose rates or route.host_hash depend on the upstream sets it on
// each result (op.Call.Host, event.Call.Host) before it books or sends it. The context-guru proxy leaves it
// empty: its rates depend on the model only.
func LateSpendOps(calls []components.ModelCall, pricer modelinfo.Pricer, at time.Time) (ops []accountant.Operation, facts events.OpsHostFacts) {
	seen := map[string]bool{}
	for _, c := range calls {
		if !IsLateCall(c) || c.SpendBooked || c.BilledElsewhere || c.PromptTokens+c.CompletionTokens+c.CacheRead+c.CacheWrite == 0 {
			continue
		}
		id := c.ID
		if id == "" {
			id = components.CallIDOf(c)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		mc := modelCallOf(c)
		mc.Detached = true
		ops = append(ops, accountant.Operation{ID: id, Kind: accountant.KindSpend, Operator: accwire.Operator(c.Component), Call: &mc})
		cf := events.CallFacts{Component: c.Component, Purpose: components.PurposeOf(c.Component), ID: id, Reason: c.Reason}
		if lat := int(c.LatencyMs); lat > 0 {
			cf.LatencyMs = &lat
		}
		cf.Cost, _ = CallCostOf(pricer, mc, at)
		if facts.Calls == nil {
			facts.Calls = map[string]events.CallFacts{}
		}
		facts.Calls[id] = cf
	}
	return ops, facts
}

// eachOnce applies build to each call of calls, once per call id, and keeps the events it gives.
func eachOnce(calls []components.ModelCall, in LateCallIn, build func(components.ModelCall, LateCallIn) (events.Call, bool)) []events.Call {
	var out []events.Call
	seen := map[string]bool{}
	for _, c := range calls {
		if c.ID != "" {
			if seen[c.ID] {
				continue
			}
			seen[c.ID] = true
		}
		if ev, ok := build(c, in); ok {
			out = append(out, ev)
		}
	}
	return out
}

// LateCalls builds the accountant.call event of each late call of calls (IsLateCall, LateCall), once per call
// id: a second call with the same id is dropped, so a host that sends the result sends each call once. A call
// with no id gets one (LateCall), and is never a repeat.
//
// A call with EventSent set is skipped: the host already sent its event when its record was written
// (components.CallRecordHook).
func LateCalls(calls []components.ModelCall, in LateCallIn) []events.Call {
	return eachOnce(calls, in, func(c components.ModelCall, in LateCallIn) (events.Call, bool) {
		if c.EventSent {
			return events.Call{}, false
		}
		return LateCall(c, in)
	})
}

// threadOf is the thread id of a call's event: in.ThreadOf of the engine's thread, else ThreadID.
func threadOf(in LateCallIn, engineThread string) string {
	if in.ThreadOf != nil {
		return in.ThreadOf(engineThread)
	}
	return ThreadID(engineThread)
}
