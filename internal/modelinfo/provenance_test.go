package modelinfo

import (
	"context"
	"testing"
)

// stubPricer is a bare Pricer with no SourcedPricer capability, so Provenance/PriceSourced must
// answer "" for it rather than guess.
type stubPricer struct {
	price Price
	ok    bool
}

func (s stubPricer) Price(context.Context, string) (Price, bool) { return s.price, s.ok }

// Window makes stubPricer a Resolver too, so it fits in a Chain (which holds Resolver, not Pricer).
func (s stubPricer) Window(context.Context, string) (int, bool) { return 0, false }

// sourcedStubPricer additionally implements SourcedPricer, with a fixed answer.
type sourcedStubPricer struct {
	stubPricer
	provenance string
}

func (s sourcedStubPricer) PriceProvenance() string { return s.provenance }

func TestProvenanceAbsentWithoutCapability(t *testing.T) {
	if got := Provenance(stubPricer{ok: true}); got != "" {
		t.Errorf("Provenance = %q, want \"\" for a Pricer with no SourcedPricer capability", got)
	}
}

func TestProvenanceFromCapability(t *testing.T) {
	p := sourcedStubPricer{stubPricer: stubPricer{ok: true}, provenance: "bundled"}
	if got := Provenance(p); got != "bundled" {
		t.Errorf("Provenance = %q, want %q", got, "bundled")
	}
}

func TestPriceSourcedOnBarePricer(t *testing.T) {
	want := Price{Input: 1e-6}
	p := sourcedStubPricer{stubPricer: stubPricer{price: want, ok: true}, provenance: "configured"}
	got, prov, found := PriceSourced(p, context.Background(), "m")
	if !found || got != want || prov != "configured" {
		t.Errorf("PriceSourced = %+v, %q, %v; want %+v, configured, true", got, prov, found, want)
	}
}

func TestPriceSourcedUnknownModelIsAbsent(t *testing.T) {
	_, prov, found := PriceSourced(stubPricer{ok: false}, context.Background(), "m")
	if found || prov != "" {
		t.Errorf("PriceSourced = %q, %v; want \"\", false for an unknown model", prov, found)
	}
}

func TestChainPriceSourcedPicksTheWinningElementsProvenance(t *testing.T) {
	// The Table answers "aws/claude-sonnet-5"; the chain must report ITS provenance
	// ("configured"), not the next element's, even though both are in the chain.
	c := Chain{
		table(t),
		sourcedStubPricer{stubPricer: stubPricer{price: Price{Input: 9}, ok: true}, provenance: "discovered"},
	}
	p, prov, found := c.PriceSourced(context.Background(), "aws/claude-sonnet-5")
	if !found || prov != "configured" || p.Input == 9 {
		t.Errorf("PriceSourced = %+v, %q, %v; want the Table's own price and \"configured\"", p, prov, found)
	}
}

func TestChainPriceSourcedFallsThroughToNextElement(t *testing.T) {
	// No entry for this model in the Table: the chain's SECOND element answers, and its own
	// provenance, not the Table's, must come back.
	c := Chain{
		table(t),
		sourcedStubPricer{stubPricer: stubPricer{price: Price{Input: 9}, ok: true}, provenance: "discovered"},
	}
	p, prov, found := c.PriceSourced(context.Background(), "some-model-not-in-the-table")
	if !found || prov != "discovered" || p.Input != 9 {
		t.Errorf("PriceSourced = %+v, %q, %v; want the stub's price and \"discovered\"", p, prov, found)
	}
}

func TestChainPriceSourcedAbsentWhenNothingAnswers(t *testing.T) {
	c := Chain{stubPricer{ok: false}}
	_, prov, found := c.PriceSourced(context.Background(), "m")
	if found || prov != "" {
		t.Errorf("PriceSourced = %q, %v; want \"\", false when no element in the chain answers", prov, found)
	}
}

func TestTablePriceProvenanceIsAlwaysConfigured(t *testing.T) {
	if got := table(t).PriceProvenance(); got != "configured" {
		t.Errorf("Table.PriceProvenance = %q, want \"configured\"", got)
	}
}
