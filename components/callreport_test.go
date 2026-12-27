package components

import (
	"strings"
	"testing"
)

func TestNewCallIDIsUniqueAndHoldsNoContent(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := NewCallID("r12", "cache_aware_summarizer")
		if seen[id] {
			t.Fatalf("id %q repeated", id)
		}
		seen[id] = true
		if !strings.HasPrefix(id, "call:r12:cache_aware_summarizer:") {
			t.Fatalf("id = %q", id)
		}
	}
	if id := NewCallID("", "summarize"); !strings.HasPrefix(id, "call:summarize:") {
		t.Errorf("id without a parent = %q", id)
	}
}

func TestPurposeOf(t *testing.T) {
	for comp, want := range map[string]string{
		"summarize": PurposeSummary, "cache_aware_summarizer": PurposeSummary,
		"extract_llm_sweep": PurposeSweepQuestion, "extract_llm": PurposeExtract, "something_else": PurposeOther, "": PurposeOther,
	} {
		if got := PurposeOf(comp); got != want {
			t.Errorf("PurposeOf(%q) = %q, want %q", comp, got, want)
		}
	}
}
