package accrec

import (
	"testing"

	"github.com/rossoctl/accountant/host/thinkcount"
)

func TestBuildTokensCostOutputAlwaysFilled(t *testing.T) {
	output, reasoning := BuildTokensCost(0, thinkcount.Response{})
	if output == nil || *output != 0 {
		t.Errorf("output = %v, want a real 0, not absent", output)
	}
	if reasoning != nil {
		t.Errorf("reasoning = %v, want nil when the provider reported no thinking tokens", *reasoning)
	}
}

func TestBuildTokensCostOutputNonZero(t *testing.T) {
	output, _ := BuildTokensCost(1234, thinkcount.Response{})
	if output == nil || *output != 1234 {
		t.Errorf("output = %v, want 1234", output)
	}
}

func TestBuildTokensCostReasoningPresentWhenProviderSays(t *testing.T) {
	_, reasoning := BuildTokensCost(500, thinkcount.Response{Tokens: 120, HasTokens: true})
	if reasoning == nil || *reasoning != 120 {
		t.Errorf("reasoning = %v, want 120", reasoning)
	}
}

func TestBuildTokensCostReasoningAbsentWhenNotHasTokens(t *testing.T) {
	// Tokens is nonzero but HasTokens is false: the provider never reported a real count, so this
	// must still be absent (E4), not a guessed 0 or a leaked stale value.
	_, reasoning := BuildTokensCost(500, thinkcount.Response{Tokens: 7, HasTokens: false})
	if reasoning != nil {
		t.Errorf("reasoning = %v, want nil when HasTokens is false", *reasoning)
	}
}
