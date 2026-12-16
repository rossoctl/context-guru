package litellm

import "testing"

func TestPriceProvenanceDiscoveredOnDefaultURL(t *testing.T) {
	l := NewLiteLLM("", nil, 0) // empty URL: NewLiteLLM defaults it to LiteLLMPricesURL itself.
	if got := l.PriceProvenance(); got != "discovered" {
		t.Errorf("PriceProvenance = %q, want \"discovered\" for the default public catalog", got)
	}
}

func TestPriceProvenanceAuthoritativeOnOperatorURL(t *testing.T) {
	l := NewLiteLLM("https://operator.example/prices.json", nil, 0)
	if got := l.PriceProvenance(); got != "authoritative" {
		t.Errorf("PriceProvenance = %q, want \"authoritative\" for an operator-named MODEL_INFO_URL", got)
	}
}
