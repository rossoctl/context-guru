package acadapter_test

import (
	"testing"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/accountant"
	hostusage "github.com/rossoctl/accountant/host/usage"
	"github.com/rossoctl/context-guru/acadapter"
	"github.com/rossoctl/context-guru/providerusage"
)

// For the dialects both parsers already read, FromProviderUsage(providerusage.Parse) must give the same
// counts as host/usage.Parse. This proves the host parser is a drop-in for context-guru's providerusage
// on the shared cases, so the conversion the adapter adds loses no count. Present is checked on its own:
// the adapter's bits must be a subset of host/usage.Parse's, because providerusage cannot record a
// reported zero.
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
		got := acadapter.FromProviderUsage(pu)
		if got.Present&^hu.Present != 0 {
			t.Errorf("Present for %s: adapter = %04b, not a subset of host/usage.Parse = %04b", b, got.Present, hu.Present)
		}
		got.Present, hu.Present = 0, 0
		if got != hu {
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

// FromProviderUsage sets a Present bit for each nonzero count and no other, because providerusage
// cannot tell a reported zero from a field that was not on the wire.
func TestUsagePresentFromNonzeroCounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		pu   providerusage.Tiers
		want hostusage.Kind
	}{
		{"none", providerusage.Tiers{}, 0},
		{"all", providerusage.Tiers{FreshInput: 1, CacheRead: 2, CacheWrite: 3, Output: 4},
			hostusage.KindFreshInput | hostusage.KindCacheRead | hostusage.KindCacheWrite | hostusage.KindOutput},
		{"output only", providerusage.Tiers{Output: 17}, hostusage.KindOutput},
		{"1h write rides on CacheWrite", providerusage.Tiers{CacheWrite: 5, CacheWrite1h: 5}, hostusage.KindCacheWrite},
		{"1h write alone sets no bit", providerusage.Tiers{CacheWrite1h: 5}, 0},
	} {
		if got := acadapter.FromProviderUsage(tc.pu).Present; got != tc.want {
			t.Errorf("%s: Present = %04b, want %04b", tc.name, got, tc.want)
		}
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

// host/usage drops a 1h cache-write count that its parent cache_creation_input_tokens does not cover
// (absent, or smaller than the 1h count). providerusage.Parse copies ephemeral_1h_input_tokens as is.
// So the two parsers differ on these malformed blocks, and the wiring step changes the 1h count there
// (to the stricter host value). The adapter's Present must still be a subset of host/usage's.
func TestUsageHostDropsMalformedOneHourWrite(t *testing.T) {
	for _, tc := range []struct {
		name           string
		block          string
		wantCacheWrite int64
	}{
		{"1h with no parent", `{"input_tokens":10,"cache_creation":{"ephemeral_1h_input_tokens":800},"output_tokens":5}`, 0},
		{"1h above its parent", `{"input_tokens":10,"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_1h_input_tokens":800},"output_tokens":5}`, 100},
	} {
		u := gjson.Parse(tc.block)
		pu, _ := providerusage.Parse(u)
		hu, _, _ := hostusage.Parse(u)
		if pu.CacheWrite1h != 800 {
			t.Errorf("%s: providerusage CacheWrite1h = %d, want 800 (copied as is)", tc.name, pu.CacheWrite1h)
		}
		if hu.CacheWrite1h != 0 || hu.CacheWrite != tc.wantCacheWrite {
			t.Errorf("%s: host/usage = %+v, want CacheWrite %d and CacheWrite1h 0", tc.name, hu, tc.wantCacheWrite)
		}
		if got := acadapter.FromProviderUsage(pu).Present; got&^hu.Present != 0 {
			t.Errorf("%s: adapter Present = %04b, not a subset of host/usage.Parse = %04b", tc.name, got, hu.Present)
		}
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
