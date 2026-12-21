package acadapter_test

import (
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/context-guru/acadapter"
	"github.com/rossoctl/context-guru/accrec"
)

// For must return the same EntryFacts (TTL and Lifetime) accrec.EntryFacts builds today, with no ping
// folded in, FOR THE BODY SHAPES THIS TEST COVERS.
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

// Regression test for context-guru#1631: a cache_control mark nested inside a tool_result's own
// content array must give acadapter.For and accrec.EntryFacts the SAME TTL. Before the fix,
// apply.wireCacheControls (which backs accrec.EntryFacts) read only one level of "content" and
// never saw a mark nested this deep, while wire.AllMarksAsk1h (which backs acadapter.For) already
// recursed and did see it, so the two sides disagreed.
func TestForMatchesAccrecOnNestedToolResultMark(t *testing.T) {
	nestedMark := func(cc string) string {
		return `"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"x",` +
			`"content":[{"type":"text","text":"r","cache_control":` + cc + `}]}]}]`
	}
	mixed := []byte(`{"tools":[{"name":"a","input_schema":{},"cache_control":{"type":"ephemeral","ttl":"1h"}}],` +
		nestedMark(`{"type":"ephemeral"}`) + `}`)
	onlyNested1h := []byte(`{"tools":[{"name":"a","input_schema":{}}],` +
		nestedMark(`{"type":"ephemeral","ttl":"1h"}`) + `}`)

	cases := []struct {
		name    string
		body    []byte
		wantTTL time.Duration
	}{
		// A tools mark asking 1h, plus a nested 5m mark: not every mark asks 1h, so 5m.
		{"tools 1h plus nested 5m mark", mixed, 5 * time.Minute},
		// Only a nested 1h mark: the one mark present asks 1h, so 1h.
		{"only a nested 1h mark", onlyNested1h, 1 * time.Hour},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := acadapter.For(bschemas.Anthropic, "claude-3-5-sonnet", c.body)
			want := accrec.EntryFacts(bschemas.Anthropic, "claude-3-5-sonnet", c.body, nil, "", accountant.Thread{})
			if got.TTL != c.wantTTL {
				t.Errorf("acadapter TTL = %v, want %v", got.TTL, c.wantTTL)
			}
			if want.TTL != c.wantTTL {
				t.Errorf("accrec TTL = %v, want %v", want.TTL, c.wantTTL)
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
