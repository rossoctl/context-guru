package acadapter_test

import (
	"testing"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/accountant"
	hostusage "github.com/rossoctl/accountant/host/usage"
	"github.com/rossoctl/context-guru/acadapter"
	"github.com/rossoctl/context-guru/providerusage"
)

// For the dialects both parsers already read, FromProviderUsage(providerusage.Parse) must equal
// host/usage.Parse. This proves the host parser is a drop-in for context-guru's providerusage on the
// shared cases, so the conversion the adapter adds loses nothing.
func TestUsageParseAgreesWithProviderusage(t *testing.T) {
	blocks := []string{
		// Anthropic, plain path.
		`{"input_tokens":120,"cache_read_input_tokens":4000,"cache_creation_input_tokens":500,"output_tokens":30}`,
		// Anthropic with the 1h split.
		`{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":800,"cache_creation":{"ephemeral_1h_input_tokens":800},"output_tokens":5}`,
		// OpenAI Responses: cache inside input_tokens.
		`{"input_tokens":5000,"input_tokens_details":{"cached_tokens":4800},"output_tokens":40}`,
		// OpenAI chat: cache inside prompt_tokens.
		`{"prompt_tokens":3000,"prompt_tokens_details":{"cached_tokens":2900},"completion_tokens":12}`,
		// Output only.
		`{"output_tokens":17}`,
	}
	for _, b := range blocks {
		u := gjson.Parse(b)
		pu, puOK := providerusage.Parse(u)
		hu, _, huOK := hostusage.Parse(u)
		if puOK != huOK {
			t.Errorf("ok mismatch for %s: providerusage=%v host=%v", b, puOK, huOK)
			continue
		}
		if !puOK {
			continue
		}
		// host/usage (since v0.19.0) sets Present (field-presence bits). providerusage has no such
		// bits, so FromProviderUsage cannot set it. Compare the five counts only.
		hu.Present = 0
		if got := acadapter.FromProviderUsage(pu); got != hu {
			t.Errorf("tiers mismatch for %s:\n  providerusage->host = %+v\n  host/usage.Parse    = %+v", b, got, hu)
		}
	}
}

// RoundTrip: FromProviderUsage then ToProviderUsage is identity.
func TestUsageRoundTrip(t *testing.T) {
	pu := providerusage.Tiers{FreshInput: 1, CacheRead: 2, CacheWrite: 3, CacheWrite1h: 1, Output: 4}
	if got := acadapter.ToProviderUsage(acadapter.FromProviderUsage(pu)); got != pu {
		t.Errorf("round trip = %+v, want %+v", got, pu)
	}
}

// Accountant must drop Output and keep the four priced tiers, the same shape accrec.Usage.Accountant
// produces.
func TestUsageAccountant(t *testing.T) {
	ht := hostusage.Tiers{FreshInput: 7, CacheRead: 8, CacheWrite: 9, CacheWrite1h: 2, Output: 99}
	got := acadapter.Accountant(ht)
	want := accountant.Usage{Input: 7, CacheRead: 8, CacheWrite: 9, CacheWrite1h: 2}
	if got != want {
		t.Errorf("Accountant = %+v, want %+v", got, want)
	}
}

// host/usage fixes a real providerusage gap (context-guru#1610): the Anthropic ?beta=true path defers
// the cache split to a later event that repeats no input_tokens. providerusage.Parse reads that event
// as output-only and drops the cache counts; host/usage reads them. This documents why the two are NOT
// always equal, and why the host parser is the one a future wiring step should keep.
func TestUsageHostReadsDeferredCacheSplit(t *testing.T) {
	deferred := `{"cache_read_input_tokens":4000,"cache_creation_input_tokens":500,"output_tokens":0}`
	u := gjson.Parse(deferred)
	pu, _ := providerusage.Parse(u)
	hu, _, _ := hostusage.Parse(u)
	if pu.CacheRead != 0 || pu.CacheWrite != 0 {
		t.Fatalf("expected providerusage to drop the deferred split, got %+v", pu)
	}
	if hu.CacheRead != 4000 || hu.CacheWrite != 500 {
		t.Fatalf("expected host/usage to read the deferred split, got %+v", hu)
	}
}
