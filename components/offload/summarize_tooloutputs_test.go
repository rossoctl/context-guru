package offload

import (
	"strings"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"
)

// include_tool_calls defaults to true: a config that does not set it sends the tool outputs of
// the span to the summary call. An explicit false still masks them, so a deployment can keep the
// old behavior.
func TestSummarizeIncludeToolCallsDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want bool
	}{
		{"unset", "", true},
		{"explicit true", "include_tool_calls: true", true},
		{"explicit false", "include_tool_calls: false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := newSummarize([]byte(tc.raw))
			if err != nil {
				t.Fatalf("newSummarize(%q): %v", tc.raw, err)
			}
			s, ok := c.(*Summarize)
			if !ok {
				t.Fatalf("newSummarize returned %T, want *Summarize", c)
			}
			if s.includeToolCalls != tc.want {
				t.Fatalf("includeToolCalls = %v, want %v", s.includeToolCalls, tc.want)
			}
			out := "exit status 1: TestParse failed at line 42"
			traj := trajectoryString(spanWithToolOutput(out), s.includeToolCalls)
			if got := strings.Contains(traj, out); got != tc.want {
				t.Fatalf("tool output in the trajectory = %v, want %v:\n%s", got, tc.want, traj)
			}
			if got := strings.Contains(traj, "<masked_tool_output>"); got == tc.want {
				t.Fatalf("masked placeholder in the trajectory = %v, want %v:\n%s", got, !tc.want, traj)
			}
		})
	}
}

func spanWithToolOutput(out string) []bschemas.ChatMessage {
	text := func(s string) *bschemas.ChatMessageContent { return &bschemas.ChatMessageContent{ContentStr: &s} }
	return []bschemas.ChatMessage{
		{Role: bschemas.ChatMessageRoleAssistant, Content: text("I will run the tests.")},
		{Role: bschemas.ChatMessageRoleTool, Content: text(out)},
		{Role: bschemas.ChatMessageRoleAssistant, Content: text("One test fails; I will look at the parser.")},
	}
}
