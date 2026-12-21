package eventfacts

import (
	"strings"
	"testing"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/schema"
)

func TestBuildMessageShapeAbsentWhenNoTranscript(t *testing.T) {
	for _, wire := range []string{schema.WireAnthropic, schema.WireOpenAI, schema.WireResponses} {
		for _, raw := range [][]byte{nil, []byte(``), []byte(`{}`), []byte(`not json`), []byte(`{"messages":"nope"}`)} {
			got := BuildMessageShape(wire, raw)
			if got.Parsed {
				t.Errorf("wire=%q raw=%q: Parsed = true, want false (absent, E4)", wire, raw)
			}
			if (got != events.MessageShape{}) {
				t.Errorf("wire=%q raw=%q: shape = %+v, want the zero value", wire, raw, got)
			}
		}
	}
}

func TestBuildMessageShapeAnthropic(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":[
			{"type":"text","text":"fix the bug"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"xx"}}
		]},
		{"role":"assistant","content":[
			{"type":"thinking","thinking":"let me see","signature":"abcdefghij"},
			{"type":"text","text":"ok"},
			{"type":"tool_use","id":"tu_1","name":"Read","input":{}},
			{"type":"tool_use","id":"tu_2","name":"Bash","input":{}}
		]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"tu_1","content":"short"},
			{"type":"tool_result","tool_use_id":"tu_2","content":"a much longer tool result body"}
		]},
		{"role":"assistant","content":"plain string reply"},
		{"role":"user","content":[{"type":"document","source":{"type":"url","url":"https://x/doc.pdf"}}]}
	]}`)
	s := BuildMessageShape(schema.WireAnthropic, body)
	if !s.Parsed {
		t.Fatal("Parsed = false, want true: the body has a real transcript")
	}
	want := events.MessageShape{
		Parsed:             true,
		UserMessages:       3,
		AssistantMessages:  2,
		TextBlocks:         3, // msg1's text, msg2's text, msg4's bare-string reply
		ToolUseBlocks:      2,
		ToolResultBlocks:   2,
		ThinkingBlocks:     1,
		ImageBase64:        1,
		DocumentURL:        1,
		ToolResultBytes:    len("short") + len("a much longer tool result body"),
		ToolResultMaxBytes: len("a much longer tool result body"),
		OpaqueBytes:        len("abcdefghij"),
	}
	if s != want {
		t.Errorf("shape =\n%+v\nwant\n%+v", s, want)
	}
}

func TestBuildMessageShapeAnthropicRedactedThinking(t *testing.T) {
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"0123456789abcdef"}]}]}`)
	s := BuildMessageShape(schema.WireAnthropic, body)
	if s.ThinkingBlocks != 1 || s.OpaqueBytes != len("0123456789abcdef") {
		t.Errorf("ThinkingBlocks=%d OpaqueBytes=%d, want 1 and %d", s.ThinkingBlocks, s.OpaqueBytes, len("0123456789abcdef"))
	}
}

func TestBuildMessageShapeChatCompletions(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"system","content":"be nice"},
		{"role":"user","content":"please fix the failing test"},
		{"role":"assistant","content":null,"tool_calls":[
			{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{}"}}
		]},
		{"role":"tool","tool_call_id":"call_1","content":"test output, somewhat long"},
		{"role":"user","content":[
			{"type":"text","text":"and also"},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,xx"}},
			{"type":"image_url","image_url":{"url":"https://x/img.png"}}
		]}
	]}`)
	s := BuildMessageShape(schema.WireOpenAI, body)
	want := events.MessageShape{
		Parsed:             true,
		UserMessages:       2,
		AssistantMessages:  1,
		TextBlocks:         3, // the system message's own string, the plain-string user message, and the "and also" part
		ToolUseBlocks:      1,
		ToolResultBlocks:   1,
		ImageBase64:        1,
		ImageURL:           1,
		ToolResultBytes:    len("test output, somewhat long"),
		ToolResultMaxBytes: len("test output, somewhat long"),
	}
	if s != want {
		t.Errorf("shape =\n%+v\nwant\n%+v", s, want)
	}
}

func TestBuildMessageShapeResponses(t *testing.T) {
	body := []byte(`{"input":[
		{"role":"user","content":[{"type":"input_text","text":"hi"}]},
		{"type":"reasoning","summary":[],"encrypted_content":"opaquebytesxx"},
		{"type":"function_call","call_id":"c1","name":"bash","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"the result"},
		{"role":"assistant","content":[{"type":"output_text","text":"done"}]},
		{"role":"user","content":[{"type":"input_image","image_url":"https://x/img.png"}]}
	]}`)
	s := BuildMessageShape(schema.WireResponses, body)
	want := events.MessageShape{
		Parsed:             true,
		UserMessages:       2,
		AssistantMessages:  1,
		TextBlocks:         2,
		ToolUseBlocks:      1,
		ToolResultBlocks:   1,
		ThinkingBlocks:     1,
		ImageURL:           1,
		ToolResultBytes:    len("the result"),
		ToolResultMaxBytes: len("the result"),
		OpaqueBytes:        len("opaquebytesxx"),
	}
	if s != want {
		t.Errorf("shape =\n%+v\nwant\n%+v", s, want)
	}
}

func TestBuildMessageShapeResponsesStringInput(t *testing.T) {
	// schema.TranscriptField treats "input" as the Responses transcript regardless of shape; a bare
	// string input (no messages array, no array input) has no transcript ARRAY to walk, so this
	// stays absent -- it is accwire's own responsesSections, not this function, that would wrap a
	// string input as one position for accountant.Body hashing. Message-shape counting only runs
	// when the body already has a real conversation array.
	body := []byte(`{"input":"just a string"}`)
	s := BuildMessageShape(schema.WireResponses, body)
	if s.Parsed {
		t.Errorf("Parsed = true for a string input, want false: there is no array to walk")
	}
}

func TestBuildMessageShapeToolResultMaxBytesIsTheLargest(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"a","content":"x"},
			{"type":"tool_result","tool_use_id":"b","content":"` + strings.Repeat("y", 50) + `"}
		]}
	]}`)
	s := BuildMessageShape(schema.WireAnthropic, body)
	if s.ToolResultMaxBytes != 50 {
		t.Errorf("ToolResultMaxBytes = %d, want 50", s.ToolResultMaxBytes)
	}
	if s.ToolResultBytes != 51 {
		t.Errorf("ToolResultBytes = %d, want 51", s.ToolResultBytes)
	}
}
