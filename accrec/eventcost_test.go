package accrec

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

const costTableSample = `
models:
  - {match: "aws/claude-sonnet-5", in: 1.52, out: 7.60}
`

func costTable(t *testing.T) *modelinfo.Table {
	t.Helper()
	tb, err := modelinfo.ParseTable([]byte(costTableSample))
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

func TestBuildCostFactsFillsAmountSourceProvenanceCurrency(t *testing.T) {
	cf := BuildCostFacts(costTable(t), "aws/claude-sonnet-5", time.Now(),
		accountant.Usage{Input: 1_000_000}, 0)
	if cf.Amount == nil || *cf.Amount <= 0 {
		t.Errorf("Amount = %v, want a positive figure", cf.Amount)
	}
	if cf.Estimated == nil {
		t.Error("Estimated is nil, want a real bool (true or false), not absent, once a price was found")
	}
	if cf.Source != "modelled" {
		t.Errorf("Source = %q, want \"modelled\": nothing here ever reads a literal gateway-reported cost", cf.Source)
	}
	if cf.Provenance != "configured" {
		t.Errorf("Provenance = %q, want \"configured\" for an operator price Table", cf.Provenance)
	}
	if cf.Currency != "usd" {
		t.Errorf("Currency = %q, want \"usd\"", cf.Currency)
	}
	if cf.Refused != "" {
		t.Errorf("Refused = %q, want \"\": nothing refuses a figure here", cf.Refused)
	}
}

// TestBuildCostFactsCurrencyFollowsTheTablesOwnUnit is the round-1 review fix: cost.currency must
// not be hardcoded "usd" when the operator's own price file names another unit. accountant.
// RequestCost multiplies the table's rates as given, with no conversion, so the figure really is
// in that unit — "other" (events.md §6.7's own enum), never a false "usd" label.
func TestBuildCostFactsCurrencyFollowsTheTablesOwnUnit(t *testing.T) {
	tb, err := modelinfo.ParseTable([]byte("currency: EUR\nmodels:\n  - {match: \"aws/claude-sonnet-5\", in: 1.52, out: 7.60}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cf := BuildCostFacts(tb, "aws/claude-sonnet-5", time.Now(), accountant.Usage{Input: 1_000_000}, 0)
	if cf.Currency != "other" {
		t.Errorf("Currency = %q, want \"other\" for a EUR-priced table, not a false \"usd\"", cf.Currency)
	}
	if cf.Amount == nil || *cf.Amount <= 0 {
		t.Errorf("Amount = %v, want a positive figure (still computed, just in the table's own unit)", cf.Amount)
	}
}

func TestBuildCostFactsAbsentForAnUnpricedModel(t *testing.T) {
	cf := BuildCostFacts(costTable(t), "some-model-not-in-the-table", time.Now(), accountant.Usage{Input: 100}, 0)
	if cf != (events.CostFacts{}) {
		t.Errorf("CostFacts = %+v, want every field absent for an unpriced model", cf)
	}
}

func TestBuildCostFactsAbsentWithNoPricer(t *testing.T) {
	cf := BuildCostFacts(nil, "aws/claude-sonnet-5", time.Now(), accountant.Usage{Input: 100}, 0)
	if cf != (events.CostFacts{}) {
		t.Errorf("CostFacts = %+v, want every field absent with no pricer", cf)
	}
}

func TestBuildCostFactsAbsentWithNoModel(t *testing.T) {
	cf := BuildCostFacts(costTable(t), "", time.Now(), accountant.Usage{Input: 100}, 0)
	if cf != (events.CostFacts{}) {
		t.Errorf("CostFacts = %+v, want every field absent with no model", cf)
	}
}
