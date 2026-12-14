package accrec

import (
	"testing"

	"github.com/rossoctl/context-guru/schema"
)

func TestStopReasonKindEmptyIsAbsent(t *testing.T) {
	for _, wire := range []string{schema.WireAnthropic, schema.WireOpenAI, schema.WireResponses, "bedrock", "vertex", ""} {
		if got := StopReasonKind(wire, ""); got != "" {
			t.Errorf("StopReasonKind(%q, \"\") = %q, want \"\" (absent, E4)", wire, got)
		}
	}
}

func TestStopReasonKindAnthropicPassesThrough(t *testing.T) {
	for _, wire := range []string{schema.WireAnthropic, "bedrock", "vertex", "gateway", "other"} {
		for _, raw := range []string{"end_turn", "max_tokens", "stop_sequence", "tool_use", "pause_turn", "refusal", "something_new"} {
			if got := StopReasonKind(wire, raw); got != raw {
				t.Errorf("StopReasonKind(%q, %q) = %q, want %q unchanged (Anthropic vocabulary already matches §6.6)", wire, raw, got, raw)
			}
		}
	}
}

func TestStopReasonKindChatCompletions(t *testing.T) {
	cases := map[string]string{
		"stop": "end_turn", "length": "max_tokens", "tool_calls": "tool_use",
		"function_call": "tool_use", "content_filter": "refusal",
	}
	for raw, want := range cases {
		if got := StopReasonKind(schema.WireOpenAI, raw); got != want {
			t.Errorf("StopReasonKind(openai, %q) = %q, want %q", raw, got, want)
		}
	}
	if got := StopReasonKind(schema.WireOpenAI, "something_new"); got != "something_new" {
		t.Errorf("StopReasonKind(openai, unmapped) = %q, want the raw value passed through to the module's own other-fallback", got)
	}
}

func TestStopReasonKindResponses(t *testing.T) {
	cases := map[string]string{"max_output_tokens": "max_tokens", "content_filter": "refusal"}
	for raw, want := range cases {
		if got := StopReasonKind(schema.WireResponses, raw); got != want {
			t.Errorf("StopReasonKind(responses, %q) = %q, want %q", raw, got, want)
		}
	}
}
