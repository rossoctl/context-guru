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
// folded in, FOR THE BODY SHAPES THIS TEST COVERS. apply.AllBreakpointsAskExtendedTTL reads marks
// through 4 fixed gjson paths that reach only one level of "content" (apply/apply.go:1247-1252); it
// never sees a cache_control mark nested inside a tool_result's own content array.
// wire.AllMarksAsk1h recurses through "content" to depth 8 and does see it. So on a body with a
// nested mark, acadapter.For and accrec.EntryFacts give DIFFERENT TTLs -- see
// TestForDivergesFromAccrecOnNestedToolResultMark. Filed as context-guru#1631. Not fixed here:
// this PR is the adapter library only, and the divergence is in context-guru's own apply package,
// not in the adapter.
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

// This documents, instead of hiding, the real divergence: a cache_control mark nested inside a
// tool_result's own content array is invisible to apply.AllBreakpointsAskExtendedTTL (4 fixed gjson
// paths, one level of content) but visible to wire.AllMarksAsk1h (recurses to depth 8). Filed as
// context-guru#1631. Not fixed here -- out of scope for an adapter-library-only PR, and the bug is
// in context-guru's own apply package, not in acadapter or host/wire.
func TestForDivergesFromAccrecOnNestedToolResultMark(t *testing.T) {
	nestedMark := func(cc string) string {
		return `"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"x",` +
			`"content":[{"type":"text","text":"r","cache_control":` + cc + `}]}]}]`
	}
	mixed := []byte(`{"tools":[{"name":"a","input_schema":{},"cache_control":{"type":"ephemeral","ttl":"1h"}}],` +
		nestedMark(`{"type":"ephemeral"}`) + `}`)
	onlyNested1h := []byte(`{"tools":[{"name":"a","input_schema":{}}],` +
		nestedMark(`{"type":"ephemeral","ttl":"1h"}`) + `}`)

	cases := []struct {
		name          string
		body          []byte
		wantAcadapter time.Duration
		wantAccrec    time.Duration
	}{
		// A tools mark asking 1h, plus a 5m mark accrec never sees: accrec sees only the 1h mark
		// (every mark it saw asked 1h) and gives 1h; acadapter sees both and gives 5m.
		{"tools 1h plus nested 5m accrec cannot see", mixed, 5 * time.Minute, 1 * time.Hour},
		// Only a nested 1h mark: accrec sees zero marks at all and gives 5m; acadapter sees the
		// nested 1h mark and gives 1h.
		{"only a nested 1h mark accrec cannot see", onlyNested1h, 1 * time.Hour, 5 * time.Minute},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := acadapter.For(bschemas.Anthropic, "claude-3-5-sonnet", c.body)
			want := accrec.EntryFacts(bschemas.Anthropic, "claude-3-5-sonnet", c.body, nil, "", accountant.Thread{})
			if got.TTL != c.wantAcadapter {
				t.Fatalf("acadapter TTL = %v, want %v", got.TTL, c.wantAcadapter)
			}
			if want.TTL != c.wantAccrec {
				t.Fatalf("accrec TTL = %v, want %v (if this changes, context-guru#1631 may be fixed; update or remove this test)", want.TTL, c.wantAccrec)
			}
			if got.TTL == want.TTL {
				t.Fatalf("expected a documented divergence, got the same TTL on both sides: %v", got.TTL)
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
