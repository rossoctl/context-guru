package proxy

import "testing"

// #1350. A miss is judged against the lifetime of the tier the last write was billed at: 5 minutes, or 1 hour for
// a write billed at 1 hour.
func TestAttributionTTLFollowsTheBilledTier(t *testing.T) {
	const prov, model = "anthropic", "claude-sonnet-5"
	c := &capture{}
	if got := c.attributionTTLMs(prov, model, false); got != 300_000 {
		t.Fatalf("billed at 5 minutes: ttl = %d ms, want 300000", got)
	}
	if got := c.attributionTTLMs(prov, model, true); got != 3_600_000 {
		t.Errorf("billed at 1 hour: ttl = %d ms, want 3600000", got)
	}
	// OpenAI GPT-5.6+: the minimum is 30 minutes whatever tier a touch names, and it is not an exact lifetime.
	if got := c.attributionTTLMs("openai", "gpt-5.6", false); got != 0 {
		t.Errorf("a minimum lifetime must not be attributed as an expiry: got %d", got)
	}
}
