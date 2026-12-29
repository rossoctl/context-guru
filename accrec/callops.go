package accrec

import (
	"context"
	"strings"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// CallOps turns the model calls of a report into accountant spend operations, with the host facts of
// acct.ops[].call (events.OpsHostFacts.Calls) keyed by each operation's id, and the parent facts of every call
// keyed by the same ids (#1844). Every host gets the same ops and the same facts from the same calls: Cortex
// calls this function, it does not copy it.
//
// Each call is counted once (events.md §6.15.2). The split, for every host:
//
//   - A late call (IsLateCall: any reason except inline) makes no operation and no facts here. Its spend is
//     LateSpendOps (a detached spend), and its event LateCall, both with the call's id. So CallOps and
//     LateSpendOps never book one call twice.
//   - Every call of a run except a BilledElsewhere one also has one accountant.call event (RunCalls; LateCall
//     from a record hook) with the id of its spend, so a query counts it once, from the event (events.md
//     §6.15.2).
//   - A call with BilledElsewhere makes no operation and no facts, and no event either (#1878): the keeper
//     already books its cost on the ping it replaced (KeepAliveEntries), and its event, when one exists, is
//     the ping's own.
//   - Every other call (inline, or with no reason) is a spend operation here.
//
// The id of a skipped call is still in parents.
// A call that billed nothing (all four tiers and the output are 0) makes no operation either: the library marks
// a spend with no usage as unpriced.
//
// A host that registers a billed-elsewhere callback (components.WithBilledElsewhereCallback, #1590) must not
// also book these operations for the same calls. The callback and CallOps are two ways to book a call that no
// other record books. A host that uses CallOps drops the callback first (it is deprecated), and stops booking
// calls at its own transport: its own model writes each call to the call's sink (cheapmodel.BeginCall), so the
// tokens reach Report.Calls.
//
// Each operation:
//
//   - has the call's own id (ModelCall.ID, from components.NewCallID) as its op id, so a call fact joins to its
//     operation. A call with no id gets a new one here, and the id is in parents.
//   - is a spend on the operator of the component that made the call (accwire.Operator).
//   - carries the model and the four token tiers as the provider billed them (modelCallOf).
//   - has no ChangeID.
//
// Each host fact has the component, the purpose (summary, sweep_question, extract or other), the call id
// (CallFacts.ID, so acct.ops[].call.id equals the call.id of the call's own accountant.call event: the
// double-count rule of events.md §6.15.2), the reason (CallFacts.Reason, from Names.Enums["call.reason"],
// cgevents.CallReasonValues), the latency (absent when 0: unknown) and the cost. The cost comes from
// CallCostOf (accountant.CallCost and events.CallCostOf, W6.10), not from ModelCall.CostUSD, so all hosts
// price a call the same way, and an inline call and a late call (LateCall) of the same usage cost the same.
// A call on a model the pricer does not know has no cost field: absent means unknown, not 0. at is the
// parent request's At, the time that picks the rate (W6.10); the zero time uses the price now.
//
// parents holds the parent request id, the parent thread and the reason of each call that has an id (after
// minting), also a call that makes no operation. acct.ops has no field for the parent request or thread: the
// call's own accountant.call event carries them (LateCall for a late call).
//
// THE HOST SETS Call.Host. The library does not know the upstream a call went to, so it leaves
// accountant.ModelCall.Host empty. A host whose rates or route.host_hash depend on the upstream sets it on
// each result (op.Call.Host, event.Call.Host) before it books or sends it. The context-guru proxy leaves it
// empty: its rates depend on the model only.
func CallOps(calls []components.ModelCall, pricer modelinfo.Pricer, at time.Time) (ops []accountant.Operation, facts events.OpsHostFacts, parents map[string]CallParent) {
	parents = map[string]CallParent{}
	for _, c := range calls {
		id := c.ID
		if id == "" {
			id = components.CallIDOf(c)
		}
		if _, seen := parents[id]; seen {
			continue // one operation per call id, as RunCalls sends one event per call id
		}
		parents[id] = CallParent{RequestID: c.ParentRequestID, Thread: c.ParentThread, Reason: c.Reason}
		if IsLateCall(c) || c.BilledElsewhere || c.PromptTokens+c.CompletionTokens+c.CacheRead+c.CacheWrite == 0 {
			continue
		}
		mc := modelCallOf(c)
		ops = append(ops, accountant.Operation{
			ID: id, Kind: accountant.KindSpend, Operator: accwire.Operator(c.Component), Call: &mc,
		})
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
	return ops, facts, parents
}

// modelCallOf is the call as the accountant sees it: the model and the four token tiers as the provider billed
// them, and Detached when the call ran after its parent request (any reason except inline). CostUSD stays 0:
// ModelCall.CostUSD is context-guru's own price, not a cost that the response stated, so it must not win over
// the accountant's price in events.CallCostOf.
func modelCallOf(c components.ModelCall) accountant.ModelCall {
	return accountant.ModelCall{
		Model: c.Model,
		Usage: accountant.CallUsage{Usage: accountant.Usage{Input: int(c.PromptTokens), CacheRead: int(c.CacheRead),
			CacheWrite: int(c.CacheWrite), CacheWrite1h: int(c.CacheWrite1h)}, Output: int(c.CompletionTokens)},
		Detached: c.Reason != "" && c.Reason != components.ReasonInline,
	}
}

// CallCostOf prices one model call that context-guru made, by the shared rule of W6.10: accountant.CallCost
// with the host's pricer (modelinfo.ChainRates), at the parent request's at, then events.CallCostOf. Endpoint
// is "": context-guru prices by model and size, not by endpoint (W7.5).
//
// cost is nil when the call is unpriced: no pricer, no model, a model the pricer does not know, no usage, or
// a usage the accountant refuses. currency is the unit of the answering price, "usd" or "other" (the rule of
// BuildCostFacts, #1751), and "" when the pricer knows no price for the model.
func CallCostOf(pricer modelinfo.Pricer, mc accountant.ModelCall, at time.Time) (cost *float64, currency string) {
	if pricer == nil || mc.Model == "" {
		return nil, ""
	}
	price, _, found := modelinfo.PriceSourced(pricer, context.Background(), mc.Model)
	if !found {
		return nil, ""
	}
	currency = "other"
	if strings.EqualFold(price.Unit(), modelinfo.USD) {
		currency = "usd"
	}
	p := accountant.CallCost(accountant.CallPriceInput{Call: mc, At: at}, modelinfo.ChainRates(pricer))
	return events.CallCostOf(mc, p.Cost(), currency), currency
}

// CallParent is what a call records of the request that caused it.
type CallParent struct {
	// RequestID and Thread name the parent request and its thread ("" is the primary thread).
	RequestID, Thread string
	// Reason is one of components.Reason*.
	Reason string
}
