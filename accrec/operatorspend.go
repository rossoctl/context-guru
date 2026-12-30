package accrec

import (
	"context"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// OperatorSpend is one context operator's own model-call cost this request's ledger books, for a
// host's llm.plugin.* metrics (context-guru#1894, cortex#2635): every call CallOps and LateSpendOps
// add as a spend operation -- an inline or a late/detached call a component made on its own -- beyond
// the agent's own call, which is priced from the response's own billed usage and never becomes a
// ledger op, so it never reaches here, and beyond a keep-alive's sweep share, which
// KeepAlivePluginSpend pushes instead (#1888): a keep-alive's calls never reach a request's own ops,
// so the two never overlap. A BilledElsewhere call never becomes a spend op either (CallOps and
// LateSpendOps both skip it): its cost already lives on the row it replaced, so it is never counted
// here. Nor is a spend op that names no model (accrec.DeferSpendOps's tooldefer search-turn spend,
// round-1 review): it is not a model call, so it does not reach here either -- it stays in
// llm.savings.* only, as before this PR.
//
// Model is the call's own model, which a component's call can run on a cheaper model than the
// request's: a host attributes the spend to the model that actually ran, not to the request's model.
type OperatorSpend struct {
	Operator, Model           string
	CostUSD, EstimatedCostUSD float64
	Usage                     accountant.CallUsage
}

// opModel keys the sums in CallOperatorSpends: one operator can run calls on more than one model in
// the same request (for example a component that falls back to a pricier model mid-run).
type opModel struct{ operator, model string }

// CallOperatorSpends sums, by operator and model, every spend operation res.Ops carries that names a
// model: not a dry run (op.DryRun), not refused (an id in res.Unpriced), not a spend with no model
// (accrec.DeferSpendOps's search-turn spends carry no Call.Model by design -- the library prices them
// on the request's own model instead -- so they are not a context operator's own model call and do not
// belong here; round-1 review). Each call is priced at its own size (CallCostOf, the same helper
// CallOps and LateSpendOps use to fill events.CallFacts -- a detached call is its own request, unlike
// a ping's sweep, which takes the whole ping's size). mode gates the dollar figures only, the rule the
// accountant's own savings sink follows (design §7.1, metrics.Sink.Observe): only BillingAPI books
// money; tokens count either way. The gate lives here, in accrec, not in a host package, so a host
// never copies the rule (round-1 review). at is the time that picks the rate (W6.10).
func CallOperatorSpends(res accountant.Result, pricer modelinfo.Pricer, at time.Time, mode accountant.BillingMode) []OperatorSpend {
	money := mode == accountant.BillingAPI
	refused := map[string]bool{}
	for _, u := range res.Unpriced {
		if u.OpID != "" {
			refused[u.OpID] = true
		}
	}
	order := make([]opModel, 0, 4)
	by := map[opModel]*OperatorSpend{}
	for _, op := range res.Ops {
		if op.DryRun || op.Kind != accountant.KindSpend || op.Call == nil || op.Call.Model == "" || refused[op.OpID] {
			continue
		}
		key := opModel{operator: op.Operator, model: op.Call.Model}
		s := by[key]
		if s == nil {
			s = &OperatorSpend{Operator: op.Operator, Model: op.Call.Model}
			by[key] = s
			order = append(order, key)
		}
		u := op.Call.Usage
		s.Usage.Input += u.Input
		s.Usage.CacheRead += u.CacheRead
		s.Usage.CacheWrite += u.CacheWrite
		s.Usage.CacheWrite1h += u.CacheWrite1h
		s.Usage.Output += u.Output
		if !money {
			continue
		}
		cost, _ := CallCostOf(pricer, *op.Call, at)
		if cost == nil {
			continue
		}
		s.CostUSD += *cost
		price, _, found := modelinfo.PriceSourced(pricer, context.Background(), op.Call.Model)
		if !found {
			continue
		}
		size := op.Call.PromptTokens
		if size <= 0 {
			size = int64(u.Input + u.CacheRead + u.CacheWrite)
		}
		// The same tier FallbackCost uses as CostUSD above (#1888 round-1 review): a tiered model's
		// cache-read rate above its line can differ from the base rate.
		est := price.At(size).FallbackCost(int64(u.CacheRead))
		if est > *cost {
			est = *cost // a part of this call's own cost, never more
		}
		s.EstimatedCostUSD += est
	}
	out := make([]OperatorSpend, 0, len(order))
	for _, k := range order {
		out = append(out, *by[k])
	}
	return out
}
