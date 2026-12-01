package waitcause

import (
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
)

// The shapes below come from a real agent-team lead transcript. The lead sends SendMessage to a
// teammate by name, to a peer session by address ("uds:/tmp/cc-socks/N.sock") or by name, and to a
// resumed background agent by its id. The answers arrive as a teammate-message (teammate_id), a
// cross-session-message (from = address, from-name = name), an agent-message (from = agent id), or
// an idle notice.
const (
	uds        = "uds:/tmp/cc-socks/67224.sock"
	agentID    = "a5c696217d1fec26e"
	tmReply    = `<teammate-message teammate_id="fix-pidist" color="red" summary="PR open">done</teammate-message>`
	tmIdle     = `<teammate-message teammate_id="fix-pidist" color="red">{"type":"idle_notification","from":"fix-pidist","timestamp":"2026-11-21T20:52:29.088Z","idleReason":"available"}</teammate-message>`
	xsByAddr   = `<cross-session-message from="` + uds + `" from-name="previous-integrator" from-mode="prompting">done</cross-session-message>`
	agentReply = `<agent-message from="` + agentID + `">done</agent-message>`
)

func sendMsg(id, to string) string {
	return assistantToolUse(id, "SendMessage", `{"to":"`+to+`","message":"status?"}`) + "," +
		userToolResult(id, "Message queued.")
}

func openAfter(t *testing.T, to, answer string) int {
	t.Helper()
	tr := New()
	tr.now = func() time.Time { return time.Unix(0, 0) }
	body := anthropicBody(strings.Join([]string{userText("go"), sendMsg("c1", to), userText(answer)}, ","))
	return tr.Observe("t", "s", "", bschemas.Anthropic, body).OpenTeammate
}

// TestTeammateClosesOnAnyAnswerShape: every shape that answers a SendMessage closes that wait.
func TestTeammateClosesOnAnyAnswerShape(t *testing.T) {
	cases := []struct{ name, to, answer string }{
		{"teammate reply", "fix-pidist", tmReply},
		{"idle notice", "fix-pidist", tmIdle},
		{"idle notice in a relayed message", "fix-pidist",
			`<cross-session-message from="` + uds + `" from-name="lead">Another Claude session sent a message:` + tmIdle + `</cross-session-message>`},
		{"peer addressed by name", "previous-integrator", xsByAddr},
		{"peer addressed by address", uds, xsByAddr},
		{"resumed background agent", agentID, agentReply},
	}
	for _, c := range cases {
		if got := openAfter(t, c.to, c.answer); got != 0 {
			t.Errorf("%s: %d teammate(s) still open after the answer, want 0", c.name, got)
		}
	}
}

// TestTeammateStillWorkingStaysOpen: no answer yet, or an answer from another teammate.
func TestTeammateStillWorkingStaysOpen(t *testing.T) {
	cases := []struct{ name, to, answer string }{
		{"reply of another teammate", "fix-pidist", `<teammate-message teammate_id="other">hi</teammate-message>`},
		{"idle notice of another teammate", "fix-pidist",
			`<teammate-message teammate_id="other">{"type":"idle_notification","from":"other"}</teammate-message>`},
		{"agent message of another agent", agentID, `<agent-message from="zzz">x</agent-message>`},
		{"peer address of another peer", uds, strings.ReplaceAll(xsByAddr, "67224", "1")},
	}
	for _, c := range cases {
		if got := openAfter(t, c.to, strings.ReplaceAll(c.answer, "previous-integrator", "someone-else")); got != 1 {
			t.Errorf("%s: %d open, want 1 (still working)", c.name, got)
		}
	}
	// No answer at all.
	tr := New()
	body := anthropicBody(strings.Join([]string{userText("go"), sendMsg("c1", "fix-pidist")}, ","))
	if got := tr.Observe("t", "s", "", bschemas.Anthropic, body).OpenTeammate; got != 1 {
		t.Errorf("no answer: %d open, want 1", got)
	}
}
