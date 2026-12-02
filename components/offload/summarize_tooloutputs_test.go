package offload

import (
	"context"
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
			// The prompt the model gets must match: the note that says the tool outputs were
			// removed appears only when they were.
			rec := &promptRecorder{}
			if _, err := s.summarize(context.Background(), rec, spanWithToolOutput(out), ""); err != nil {
				t.Fatalf("summarize: %v", err)
			}
			if got := strings.Contains(rec.prompt, summarizerMaskedNote); got == tc.want {
				t.Fatalf("masked note in the prompt = %v, want %v", got, !tc.want)
			}
			if got := strings.Contains(rec.prompt, out); got != tc.want {
				t.Fatalf("tool output in the prompt = %v, want %v", got, tc.want)
			}
		})
	}
}

// promptRecorder is a model that keeps the prompt it was given.
type promptRecorder struct{ prompt string }

func (m *promptRecorder) Complete(_ context.Context, prompt string) (string, error) {
	m.prompt = prompt
	return "<summary>ran the tests; one fails in the parser</summary>", nil
}

func spanWithToolOutput(out string) []bschemas.ChatMessage {
	text := func(s string) *bschemas.ChatMessageContent { return &bschemas.ChatMessageContent{ContentStr: &s} }
	return []bschemas.ChatMessage{
		{Role: bschemas.ChatMessageRoleAssistant, Content: text("I will run the tests.")},
		{Role: bschemas.ChatMessageRoleTool, Content: text(out)},
		{Role: bschemas.ChatMessageRoleAssistant, Content: text("One test fails; I will look at the parser.")},
	}
}
