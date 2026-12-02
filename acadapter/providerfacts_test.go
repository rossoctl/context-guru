package acadapter_test

import (
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/context-guru/acadapter"
	"github.com/rossoctl/context-guru/accrec"
)

// For must return the same EntryFacts (TTL and Lifetime) accrec.EntryFacts builds today, with no ping
// folded in. accrec.EntryFacts is the real call path the proxy uses. If these agree, host/providerfacts
// is a drop-in for the dialect part of context-guru's facts, and acadapter.Provider classifies the
// bifrost provider the same way apply does.
func TestForMatchesAccrecEntryFacts(t *testing.T) {
	const anthMsgs = `"messages":[{"role":"user","content":"hi"}]`
	// Anthropic bodies: one 1h mark (all marks 1h), one 5m mark (default ttl), and no mark.
	all1h := []byte(`{"tools":[{"name":"a","input_schema":{},"cache_control":{"type":"ephemeral","ttl":"1h"}}],` + anthMsgs + `}`)
	all5m := []byte(`{"tools":[{"name":"a","input_schema":{},"cache_control":{"type":"ephemeral"}}],` + anthMsgs + `}`)
	noMark := []byte(`{"tools":[{"name":"a","input_schema":{}}],` + anthMsgs + `}`)

	cases := []struct {
		name     string
		provider bschemas.ModelProvider
		model    string
		body     []byte
	}{
		{"anthropic all-1h", bschemas.Anthropic, "claude-3-5-sonnet", all1h},
		{"anthropic all-5m", bschemas.Anthropic, "claude-3-5-sonnet", all5m},
		{"anthropic no-mark", bschemas.Anthropic, "claude-3-5-sonnet", noMark},
		{"bedrock all-1h", bschemas.Bedrock, "claude-3-5-sonnet", all1h},
		{"vertex all-5m", bschemas.Vertex, "claude-3-5-sonnet", all5m},
		{"openai gpt-5.6 (minimum)", bschemas.OpenAI, "gpt-5.6", noMark},
		{"openai gpt-4o (unknown)", bschemas.OpenAI, "gpt-4o", noMark},
		{"unknown provider", bschemas.ModelProvider("gemini"), "gemini-2.0", noMark},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := acadapter.For(c.provider, c.model, c.body)
			want := accrec.EntryFacts(c.provider, c.model, c.body, nil, "", accountant.Thread{})
			if got.Lifetime != want.Lifetime {
				t.Errorf("Lifetime = %v, want %v (accrec)", got.Lifetime, want.Lifetime)
			}
			if got.TTL != want.TTL {
				t.Errorf("TTL = %v, want %v (accrec)", got.TTL, want.TTL)
			}
		})
	}
}

// Provider classifies the bifrost providers the way apply's cache-lifetime rule does: the
// cache_control-honouring providers are the Anthropic dialect, OpenAI is its own, everything else is
// unknown.
func TestProviderClassification(t *testing.T) {
	for _, p := range []bschemas.ModelProvider{bschemas.Anthropic, bschemas.Bedrock, bschemas.BedrockMantle, bschemas.Vertex} {
		if got := acadapter.Provider(p); got != providerfacts.Anthropic {
			t.Errorf("Provider(%q) = %v, want Anthropic", p, got)
		}
	}
	if got := acadapter.Provider(bschemas.OpenAI); got != providerfacts.OpenAI {
		t.Errorf("Provider(OpenAI) = %v, want OpenAI", got)
	}
	if got := acadapter.Provider(bschemas.ModelProvider("gemini")); got != providerfacts.Unknown {
		t.Errorf("Provider(gemini) = %v, want Unknown", got)
	}
}
