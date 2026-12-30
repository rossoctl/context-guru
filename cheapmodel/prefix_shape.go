package cheapmodel

import (
	"strings"

	"github.com/rossoctl/context-guru/adjudicate"
)

// prefixReplyShape turns a prefix-ask reply's content blocks, each already described as its block
// type, or "<call-kind>:<name>" for a tool or function call (Anthropic's "tool_use:<name>", the
// Responses API's "function_call:<name>"), into the two context-guru#164 diagnostics every
// CompletePrefixed* method fills into its PrefixUsage:
//
//   - blocks: the block types in order, joined with commas (for example
//     "thinking,text,tool_use:Bash"), capped at maxPrefixUsageBlocks entries so a log line built
//     from it stays small.
//   - otherTool: the name of the FIRST call block that does not name adjudicate.ToolName, or "" when
//     the reply made no other call. This is what lets a caller tell "the model called somebody
//     else's tool" from "a genuine thinking-only reply with no text and no tool call" -- both read
//     as an empty or unusable reply today, and both are filed under the same counter
//     (sweep_unparseable) even though they need different fixes.
func prefixReplyShape(descs []string) (blocks string, otherTool string) {
	capped := descs
	if len(capped) > maxPrefixUsageBlocks {
		capped = capped[:maxPrefixUsageBlocks]
	}
	blocks = strings.Join(capped, ",")
	if len(descs) > len(capped) {
		blocks += ",…"
	}
	for _, d := range descs {
		_, name, isCall := strings.Cut(d, ":")
		// An empty name is not a real tool: skip it and keep scanning, rather than returning it as
		// OtherTool. No provider sends a nameless call today, but returning "" here would file the
		// reply as sweep_reply_empty and hide a REAL foreign call that follows it in the list.
		if isCall && name != "" && name != adjudicate.ToolName {
			return blocks, name
		}
	}
	return blocks, ""
}
