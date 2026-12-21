package apply

import "testing"

// A cache_control mark nested inside a tool_result block's own content array must count the same
// way a block-level mark does: wireCacheControls (and the TTL readers built on it) must see it,
// the same way accwire's breakpoint list and hash already do (issue #1608, issue #1631).
func TestWireCacheControlsSeesNestedToolResultMark(t *testing.T) {
	nestedMark := func(cc string) []byte {
		return []byte(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"x",` +
			`"content":[{"type":"text","text":"r","cache_control":` + cc + `}]}]}]}`)
	}

	t.Run("a nested 1h mark asks for the extended TTL", func(t *testing.T) {
		body := nestedMark(`{"type":"ephemeral","ttl":"1h"}`)
		if !AllBreakpointsAskExtendedTTL(body) {
			t.Error("AllBreakpointsAskExtendedTTL = false, want true for a lone nested 1h mark")
		}
		if !bodyAsksExtendedTTL(body) {
			t.Error("bodyAsksExtendedTTL = false, want true for a lone nested 1h mark")
		}
	})

	t.Run("a nested 5m mark does not ask for the extended TTL", func(t *testing.T) {
		body := nestedMark(`{"type":"ephemeral"}`)
		if AllBreakpointsAskExtendedTTL(body) {
			t.Error("AllBreakpointsAskExtendedTTL = true, want false for a lone nested 5m mark")
		}
		if bodyAsksExtendedTTL(body) {
			t.Error("bodyAsksExtendedTTL = true, want false for a lone nested 5m mark")
		}
	})

	t.Run("a 1h tools mark plus a nested 5m mark is not all-1h", func(t *testing.T) {
		mixed := []byte(`{"tools":[{"name":"a","input_schema":{},"cache_control":{"type":"ephemeral","ttl":"1h"}}],` +
			`"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"x",` +
			`"content":[{"type":"text","text":"r","cache_control":{"type":"ephemeral"}}]}]}]}`)
		if AllBreakpointsAskExtendedTTL(mixed) {
			t.Error("AllBreakpointsAskExtendedTTL = true, want false: the nested mark asks only 5m")
		}
		if !bodyAsksExtendedTTL(mixed) {
			t.Error("bodyAsksExtendedTTL = false, want true: the tools mark asks 1h")
		}
	})
}
