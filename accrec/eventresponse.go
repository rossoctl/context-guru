package accrec

import "github.com/rossoctl/context-guru/schema"

// chatStopReasons maps OpenAI Chat Completions' finish_reason vocabulary to events.md §6.6's
// resp.stop_reason enum. function_call is the pre-tool_calls form of the same thing (older models,
// legacy function-calling); both name a tool call.
var chatStopReasons = map[string]string{
	"stop":           "end_turn",
	"length":         "max_tokens",
	"tool_calls":     "tool_use",
	"function_call":  "tool_use",
	"content_filter": "refusal",
}

// responsesStopReasons maps OpenAI Responses' incomplete_details.reason vocabulary. A Responses
// call that finishes normally has no stop reason at all (respfacts.StopReason's own doc: "the
// status is not read"), so raw is "" for that case, left absent by StopReasonKind below -- it is
// not guessed as end_turn.
var responsesStopReasons = map[string]string{
	"max_output_tokens": "max_tokens",
	"content_filter":    "refusal",
}

// StopReasonKind maps raw, the provider's own stop-reason text (respfacts.StopReason's return
// value), onto events.md §6.6's resp.stop_reason enum (end_turn/tool_use/max_tokens/stop_sequence/
// pause_turn/refusal/other). wire is the response's own dialect (schema.WireFor(provider, route)):
// Anthropic Messages already speaks this exact vocabulary (end_turn/max_tokens/stop_sequence/
// tool_use/pause_turn/refusal), so it passes through unmapped -- a value the dialect does not
// recognize still reaches the events module, which resolves anything outside its own allowlist to
// "other" (E1), so passing it through is never wrong, only non-authoritative.
//
// Returns "" (absent, E4) for an empty raw: a response with no terminal reason the host could
// read, not a guessed "other".
func StopReasonKind(wire, raw string) string {
	if raw == "" {
		return ""
	}
	table := map[string]string(nil)
	switch wire {
	case schema.WireOpenAI:
		table = chatStopReasons
	case schema.WireResponses:
		table = responsesStopReasons
	}
	if mapped, ok := table[raw]; ok {
		return mapped
	}
	return raw
}
