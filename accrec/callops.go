package accrec

import (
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
// A spend is booked once, on the entry that paid it. So a call with BilledElsewhere makes no operation and no
// facts: the keeper already books it on the ping it replaced (KeepAliveEntries). Its id is still in parents.
// A call that billed nothing (all four tiers and the output are 0) makes no operation either: the library marks
// a spend with no usage as unpriced.
//
// A host that registers a billed-elsewhere callback (components.WithBilledElsewhereCallback, #1590) must not
// also book these operations for the same calls. The callback and CallOps are two ways to book a call that no
// other record books. A host that uses CallOps drops the callback first.
//
// Each operation:
//
//   - has the call's own id (ModelCall.ID, from components.NewCallID) as its op id, so a call fact joins to its
//     operation. A call with no id gets a new one here, and the id is in parents.
//   - is a spend on the operator of the component that made the call (accwire.Operator).
//   - carries the model and the four token tiers as the provider billed them, and Detached when the call
//     ran after its parent request (any reason except inline).
//   - has no ChangeID.
//
// Each host fact has the component, the purpose (summary, sweep_question, extract or other), the latency (absent
// when 0: unknown) and the cost. The cost comes from the accountant's own price path (BuildCostFacts,
// accountant.RequestCost), not from ModelCall.CostUSD, so all hosts price a call the same way. A call on a
// model the pricer does not know has no cost field: absent means unknown, not 0. at is when the call started,
// for a price that changes with time; the zero time uses the price now.
//
// parents holds the parent request id, the parent thread and the reason of each call that has an id (after
// minting), also a call that makes no operation. The events module (accountant v0.27.0) has no field for them
// yet, so they do not reach acct.ops. When the accountant adds the fields, this function fills them.
func CallOps(calls []components.ModelCall, pricer modelinfo.Pricer, at time.Time) (ops []accountant.Operation, facts events.OpsHostFacts, parents map[string]CallParent) {
	parents = map[string]CallParent{}
	for _, c := range calls {
		id := c.ID
		if id == "" {
			id = components.NewCallID(c.ParentRequestID, c.Component)
		}
		parents[id] = CallParent{RequestID: c.ParentRequestID, Thread: c.ParentThread, Reason: c.Reason}
		if c.BilledElsewhere || c.PromptTokens+c.CompletionTokens+c.CacheRead+c.CacheWrite == 0 {
			continue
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
		cf := events.CallFacts{Component: c.Component, Purpose: components.PurposeOf(c.Component)}
		if lat := int(c.LatencyMs); lat > 0 {
			cf.LatencyMs = &lat
		}
		if cost := BuildCostFacts(pricer, c.Model, at, u, c.CompletionTokens); cost.Amount != nil {
			cf.Cost = cost.Amount
		}
		if facts.Calls == nil {
			facts.Calls = map[string]events.CallFacts{}
		}
		facts.Calls[id] = cf
	}
	return ops, facts, parents
}

// CallParent is what a call records of the request that caused it.
type CallParent struct {
	// RequestID and Thread name the parent request and its thread ("" is the primary thread).
	RequestID, Thread string
	// Reason is one of components.Reason*.
	Reason string
}
