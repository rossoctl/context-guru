package tooldefer

import (
	"testing"

	"github.com/rossoctl/context-guru/internal/tokens"
	"github.com/tidwall/gjson"
)

// minProbeToolTokens is the smallest size the probe tool may have. The billing confirmation
// compares two calls' input tokens, and the gap is this one definition. The old probe tool was
// about 60 tokens, and Sonnet 5.5 billed a gap of 2 to 4 tokens for it, under minBillingDelta
// (context-guru#1861). A real saving must be far above that floor, not near it. The bound is
// 20 times minBillingDelta, with room under the actual size (a few hundred tokens).
const minProbeToolTokens = 20 * minBillingDelta

// TestProbeToolIsLargeEnough fails when the probe tool shrinks back toward the noise floor.
func TestProbeToolIsLargeEnough(t *testing.T) {
	body := ProbeBody("claude-x", "n")
	tool := gjson.GetBytes(body, "tools.1")
	if !tool.Get("defer_loading").Bool() || tool.Get("name").String() != "cg_probe_n" {
		t.Fatalf("tools.1 is not the deferred probe tool: %s", tool.Raw)
	}
	if n := tokens.Count(tool.Raw); n < minProbeToolTokens {
		t.Fatalf("probe tool is %d tokens, want at least %d: a smaller tool saves too little to pass minBillingDelta", n, minProbeToolTokens)
	}
	// The tool stays easy to call: only code is required, and it is an integer.
	if req := tool.Get("input_schema.required").Array(); len(req) != 1 || req[0].String() != "code" {
		t.Fatalf("required = %v, want [code]", tool.Get("input_schema.required").Raw)
	}
	if tool.Get("input_schema.properties.code.type").String() != "integer" {
		t.Fatal("code is not an integer")
	}
}
