package accrec

import (
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// CallOps turns the model calls a component made into accountant spend operations, with the host facts of
// acct.ops[].call (events.OpsHostFacts.Calls), keyed by each operation's id (#1844). Every host gets the same
// ops and the same facts from the same calls: Cortex calls this function, it does not copy it.
//
// Each operation:
//
//   - has the call's own id (ModelCall.ID, from components.NewCallID) as its op id, so a call fact joins to its
//     operation. A call with no id gets a new one here.
//   - is a spend on the operator of the component that made the call (accwire.Operator).
//   - carries the model and the four token tiers as the provider billed them, and Detached when the call
//     ran after its parent request (any reason except inline).
//   - has no ChangeID: a spend is booked once, on the entry that paid it.
//
// Each host fact has the component, the purpose (summary, sweep_question, extract or other), the latency, and the
// cost. The cost comes from the accountant's own price path (BuildCostFacts, accountant.RequestCost), not from
// ModelCall.CostUSD, so all hosts price a call the same way. A call on a model the pricer does not know has no
// cost field: absent means unknown, not 0.
//
// A call that billed nothing (all four tiers and the output are 0) makes no operation: the library marks a spend
// with no usage as unpriced. at is when the call started, for a price that changes with time; the zero time uses
// the price now.
//
// The reason, the parent request id and the parent thread of each call stay on components.ModelCall. The
// events module (accountant v0.26.0) has no field for them yet, so they do not reach acct.ops. Use ParentOf
// to read them by op id. When the accountant adds the fields, this function fills them.
func CallOps(calls []components.ModelCall, pricer modelinfo.Pricer, at time.Time) ([]accountant.Operation, events.OpsHostFacts) {
	var ops []accountant.Operation
	var facts events.OpsHostFacts
	for _, c := range calls {
		if c.PromptTokens+c.CompletionTokens+c.CacheRead+c.CacheWrite == 0 {
			continue
		}
		id := c.ID
		if id == "" {
			id = components.NewCallID(c.ParentRequestID, c.Component)
		}
		u := accountant.Usage{Input: int(c.PromptTokens), CacheRead: int(c.CacheRead),
			CacheWrite: int(c.CacheWrite), CacheWrite1h: int(c.CacheWrite1h)}
		ops = append(ops, accountant.Operation{
			ID: id, Kind: accountant.KindSpend, Operator: accwire.Operator(c.Component),
			Call: &accountant.ModelCall{
				Model: c.Model, Usage: accountant.CallUsage{Usage: u, Output: int(c.CompletionTokens)},
				Detached: c.Reason != "" && c.Reason != components.ReasonInline,
			},
		})
		lat := int(c.LatencyMs)
		cf := events.CallFacts{Component: c.Component, Purpose: components.PurposeOf(c.Component), LatencyMs: &lat}
		if cost := BuildCostFacts(pricer, c.Model, at, u, c.CompletionTokens); cost.Amount != nil {
			cf.Cost = cost.Amount
		}
		if facts.Calls == nil {
			facts.Calls = map[string]events.CallFacts{}
		}
		facts.Calls[id] = cf
	}
	return ops, facts
}

// CallParent is what a call records of the request that caused it.
type CallParent struct {
	// RequestID and Thread name the parent request and its thread ("" is the primary thread).
	RequestID, Thread string
	// Reason is one of components.Reason*.
	Reason string
}

// ParentOf maps the op id of each call to its parent facts. Use it for the fields the events module cannot carry
// yet (see CallOps): a host can join a late call to its parent request with them.
func ParentOf(calls []components.ModelCall) map[string]CallParent {
	m := map[string]CallParent{}
	for _, c := range calls {
		if c.ID != "" {
			m[c.ID] = CallParent{RequestID: c.ParentRequestID, Thread: c.ParentThread, Reason: c.Reason}
		}
	}
	return m
}
