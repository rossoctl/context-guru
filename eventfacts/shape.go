package eventfacts

import (
	"strings"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/schema"
	"github.com/tidwall/gjson"
)

// BuildMessageShape counts the §6.5 message-shape breakdown (events.MessageShape, under
// StructureFacts.Shape) of one body copy: client or forwarded. The accountant's own accountant.Body
// hashes bytes and positions only, with no notion of block type (events/structure.go's own comment:
// "accountant hashes bytes only; it has no API that parses message JSON into block types"), so this
// is a second, new parse of the same bytes, for the events record alone -- never for pricing.
//
// wire is schema.WireFor(provider, route), the same dialect call every other reader on the request
// path makes. Anthropic Messages (and Bedrock/Vertex/gateway/other, which relay an Anthropic-shaped
// body) share one block vocabulary (text/tool_use/tool_result/thinking/image/document); Chat
// Completions (content parts, a separate tool_calls array, a role:"tool" message for each result)
// and Responses (input items, no nesting: a message item's own content parts, or a function_call/
// function_call_output/reasoning item) each have their own.
//
// raw with no transcript array (TranscriptField), or invalid JSON, gives Parsed=false: absent (E4),
// not a shape of all zeros. A transcript with no blocks of a kind gives a real 0 for that kind, once
// Parsed is true (events/structure.go's own rule for MessageShape).
func BuildMessageShape(wire string, raw []byte) events.MessageShape {
	transcript := gjson.GetBytes(raw, schema.TranscriptField(wire))
	if !transcript.IsArray() {
		return events.MessageShape{}
	}
	var s events.MessageShape
	s.Parsed = true
	switch wire {
	case schema.WireOpenAI:
		transcript.ForEach(func(_, m gjson.Result) bool { shapeChatMessage(&s, m); return true })
	case schema.WireResponses:
		transcript.ForEach(func(_, item gjson.Result) bool { shapeResponsesItem(&s, item); return true })
	default:
		transcript.ForEach(func(_, m gjson.Result) bool { shapeAnthropicMessage(&s, m); return true })
	}
	return s
}

// shapeAnthropicMessage counts one Anthropic Messages transcript message: user/assistant by role
// (system never reaches here -- it is a separate top-level field, not a transcript entry), then its
// content, a bare string (one text block, Anthropic's own shorthand for a single text turn) or an
// array of typed blocks.
func shapeAnthropicMessage(s *events.MessageShape, m gjson.Result) {
	countRole(s, m.Get("role").String())
	content := m.Get("content")
	if content.Type == gjson.String {
		if content.Str != "" {
			s.TextBlocks++
		}
		return
	}
	content.ForEach(func(_, b gjson.Result) bool { ShapeAnthropicBlock(s, b); return true })
}

// ShapeAnthropicBlock counts one Anthropic Messages content block's own type into s. Exported so a
// caller that classifies one entry rather than a whole transcript (accrec/trigger.go's
// lastEntryShape) can reuse the same per-block classification BuildMessageShape uses, rather than
// keep a second one that could drift from it.
func ShapeAnthropicBlock(s *events.MessageShape, b gjson.Result) {
	switch b.Get("type").String() {
	case "text":
		s.TextBlocks++
	case "tool_use", "server_tool_use":
		s.ToolUseBlocks++
	case "tool_result", "web_search_tool_result":
		s.ToolResultBlocks++
		countToolResultBytes(s, b.Get("content"))
	case "thinking":
		s.ThinkingBlocks++
		s.OpaqueBytes += len(b.Get("signature").Str)
	case "redacted_thinking":
		s.ThinkingBlocks++
		s.OpaqueBytes += len(b.Get("data").Str)
	case "image":
		shapeSourceType(b.Get("source.type").Str, &s.ImageBase64, &s.ImageURL, &s.ImageFile, nil)
	case "document":
		var text int
		shapeSourceType(b.Get("source.type").Str, &s.DocumentBase64, &s.DocumentURL, &s.DocumentFile, &text)
		s.DocumentText += text
	}
}

// shapeSourceType counts one Anthropic image/document source by its own "type": base64, url, file, and
// (document only) text. text is nil for an image block, which has no text source.
func shapeSourceType(kind string, base64, url, file, text *int) {
	switch kind {
	case "base64":
		*base64++
	case "url":
		*url++
	case "file":
		*file++
	case "text":
		if text != nil {
			*text++
		}
	}
}

// shapeChatMessage counts one Chat Completions message: user/assistant/tool by role (system and
// developer are not in events.md's msg.* pair, so they count no message here, though their own
// text still counts as a blk.text -- msg.* and blk.* are separate counts, and a system message is
// still one content block), the role:"tool" result's own bytes, the content parts (string, or an
// array of typed parts) of a user/assistant turn, and the assistant's own tool_calls array (a
// sibling field, not a content block).
func shapeChatMessage(s *events.MessageShape, m gjson.Result) {
	role := m.Get("role").Str
	if role == "tool" {
		s.ToolResultBlocks++
		countToolResultBytes(s, m.Get("content"))
		return
	}
	countRole(s, role)
	content := m.Get("content")
	if content.Type == gjson.String {
		if content.Str != "" {
			s.TextBlocks++
		}
	} else {
		content.ForEach(func(_, part gjson.Result) bool { ShapeChatPart(s, part); return true })
	}
	if tc := m.Get("tool_calls"); tc.IsArray() {
		s.ToolUseBlocks += len(tc.Array())
	}
}

// ShapeChatPart counts one Chat Completions content part's own type into s. Exported for the same
// reason as ShapeAnthropicBlock: accrec/trigger.go's lastEntryShape reuses it.
func ShapeChatPart(s *events.MessageShape, part gjson.Result) {
	switch part.Get("type").Str {
	case "text":
		s.TextBlocks++
	case "image_url":
		if isDataURL(part.Get("image_url.url").Str) {
			s.ImageBase64++
		} else {
			s.ImageURL++
		}
	case "file":
		if part.Get("file.file_data").Exists() {
			s.DocumentBase64++
		} else {
			s.DocumentFile++
		}
	}
	// input_audio and any other part type: events.md's enum has no audio category (§6.5), so an
	// audio part is not counted anywhere -- under-reporting, never a wrong count (E1).
}

// shapeResponsesItem counts one Responses input item: a message item (its own "role", content parts
// the same shape as a Chat Completions part but with input_/output_ prefixes), a function/custom
// tool call or its output (no "role" field at all, a flat item), or a reasoning item (OpenAI's own
// opaque chain-of-thought, encrypted_content is its signature-equivalent: §6.5's opaque_bytes).
func shapeResponsesItem(s *events.MessageShape, item gjson.Result) {
	if role := item.Get("role"); role.Exists() {
		countRole(s, role.Str)
		content := item.Get("content")
		if content.Type == gjson.String {
			if content.Str != "" {
				s.TextBlocks++
			}
		} else {
			content.ForEach(func(_, part gjson.Result) bool { ShapeResponsesPart(s, part); return true })
		}
		return
	}
	switch item.Get("type").Str {
	case "function_call", "custom_tool_call":
		s.ToolUseBlocks++
	case "function_call_output", "custom_tool_call_output":
		s.ToolResultBlocks++
		countToolResultBytes(s, item.Get("output"))
	case "reasoning":
		s.ThinkingBlocks++
		s.OpaqueBytes += len(item.Get("encrypted_content").Str)
	}
}

// ShapeResponsesPart counts one Responses content part's own type into s. Exported for the same
// reason as ShapeAnthropicBlock: accrec/trigger.go's lastEntryShape reuses it.
func ShapeResponsesPart(s *events.MessageShape, part gjson.Result) {
	switch part.Get("type").Str {
	case "input_text", "output_text":
		s.TextBlocks++
	case "input_image":
		switch {
		case isDataURL(part.Get("image_url").Str):
			s.ImageBase64++
		case part.Get("file_id").Exists():
			s.ImageFile++
		default:
			s.ImageURL++
		}
	case "input_file":
		switch {
		case part.Get("file_data").Exists():
			s.DocumentBase64++
		case part.Get("file_url").Exists():
			s.DocumentURL++
		case part.Get("file_id").Exists():
			s.DocumentFile++
		}
	}
}

// countRole increments msg.user or msg.assistant; any other role (system, developer, tool -- the
// last handled by its own caller before this runs) counts neither, matching events.md §6.5's pair.
func countRole(s *events.MessageShape, role string) {
	switch role {
	case "user":
		s.UserMessages++
	case "assistant":
		s.AssistantMessages++
	}
}

// countToolResultBytes adds one tool result's own byte size to tool_result.bytes/.max_bytes: a
// string payload's own length, or the raw JSON of a structured one (Anthropic's block array, a
// Responses function_call_output's typed output). It does not recurse into a nested block's own
// type (an image inside a tool_result is not separately counted in blk.image): events.md's own
// example measures only the result's size, not a second level of block-type shape.
func countToolResultBytes(s *events.MessageShape, content gjson.Result) {
	n := len(content.Raw)
	if content.Type == gjson.String {
		n = len(content.Str)
	}
	s.ToolResultBytes += n
	if n > s.ToolResultMaxBytes {
		s.ToolResultMaxBytes = n
	}
}

func isDataURL(s string) bool { return strings.HasPrefix(s, "data:") }
