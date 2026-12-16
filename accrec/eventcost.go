package accrec

import (
	"context"
	"strings"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// BuildCostFacts fills §6.7's money fields on events.CostFacts (events.md §6.7): cost.amount,
// cost.estimated, cost.source and cost.currency, plus cost.provenance (modelinfo.PriceSourced).
//
// cost.source is always "modelled": nothing in this host ever reads a literal dollar figure off
// a gateway's own response (the way, say, a billing API might report one) — every cost anywhere
// in context-guru, this one included, is computed from token counts against a rate table. There
// is no "gateway" source to tell it apart from.
//
// cost.currency follows the answering Price's own unit (round-1 review, both reviewers): an
// operator's own MODEL_PRICES file can name any currency (modelinfo.Table's own `currency` key,
// e.g. "EUR"), and accountant.RequestCost multiplies that Price's rates as given, with no
// conversion — so the figure really is in that unit, not always USD. "usd" only when the
// answering Price's Unit() is USD; any other named unit maps to "other" (events.md §6.7's own
// enum), never mislabeled "usd".
//
// cost.refused stays unfilled (E4: absent is unknown, not a guess). Nothing in this host refuses
// a cost figure the way that field's enum describes (cost_implausible/usage_implausible/
// incomplete/other) — accountant.Withhold's own gates decide whether a SAVINGS figure is booked,
// a different question from whether this absolute request cost is trustworthy, and conflating
// the two would be inventing a meaning the schema does not ask for. A pricer that has no rate for
// model already leaves every field here absent (below), which is the honest answer for "unpriced
// model", not a refusal of a figure that was computed.
//
// Returns the zero CostFacts when pricer or model is unset, or when the pricer has no price for
// model at all: modelinfo.Rates.PriceAt's own "unknown model: no money, marked estimated" rule
// means calling accountant.RequestCost on an unpriced model would come back indistinguishable
// from a real $0 estimate, so the presence check (modelinfo.PriceSourced's found) must happen
// first.
func BuildCostFacts(pricer modelinfo.Pricer, model string, at time.Time, billed accountant.Usage, output int64) events.CostFacts {
	if pricer == nil || model == "" {
		return events.CostFacts{}
	}
	price, provenance, found := modelinfo.PriceSourced(pricer, context.Background(), model)
	if !found {
		return events.CostFacts{}
	}
	amount, estimated := accountant.RequestCost(accountant.RequestCostInput{
		Model: model, At: at, Billed: billed, Output: int(output),
	}, modelinfo.ChainRates(pricer))
	currency := "other"
	if strings.EqualFold(price.Unit(), modelinfo.USD) {
		currency = "usd"
	}
	return events.CostFacts{
		Amount:     &amount,
		Estimated:  &estimated,
		Source:     "modelled",
		Provenance: provenance,
		Currency:   currency,
	}
}
