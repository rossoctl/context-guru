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

// A close marker BEFORE the send must not restart the 56-minute clock on every request.
func TestCloseMarkerBeforeSendKeepsTheCap(t *testing.T) {
	markers := map[string][2]string{
		"idle notice":     {"bob", `<teammate-message teammate_id="x">{"type":"idle_notification","from":"bob"}</teammate-message>`},
		"idle notice rev": {"bob", `<teammate-message teammate_id="x">{"from":"bob","type":"idle_notification"}</teammate-message>`},
		"agent message":   {agentID, agentReply},
		"peer address":    {uds, xsByAddr},
		"teammate reply":  {"bob", `<teammate-message teammate_id="bob">old</teammate-message>`},
		"peer name":       {"peer", `<cross-session-message from="u" from-name="peer">old</cross-session-message>`},
	}
	for name, m := range markers {
		tr := New()
		now := time.Unix(0, 0)
		tr.now = func() time.Time { return now }
		body := anthropicBody(strings.Join([]string{userText(m[1]), sendMsg("c1", m[0])}, ","))
		if got := tr.Observe("t", "s", "", bschemas.Anthropic, body).OpenTeammate; got != 1 {
			t.Fatalf("%s: %d open after the send, want 1", name, got)
		}
		var got int
		for i := 0; i < 6; i++ { // a request every 10 minutes resends the same body
			now = now.Add(10 * time.Minute)
			got = tr.Observe("t", "s", "", bschemas.Anthropic, body).OpenTeammate
		}
		if got != 0 { // 60 minutes after the send
			t.Errorf("%s: %d open after the cap, want 0", name, got)
		}
	}
}

// A real re-open: answered, then a NEW send to the same id in a later turn, starts a fresh wait. The
// fresh wait keeps its own start time across resends of the same body, so the cap ends it 56 minutes
// after the NEW send, not before and not never.
func TestReopenAfterAnswerStartsFreshWait(t *testing.T) {
	tr := New()
	now := time.Unix(0, 0)
	tr.now = func() time.Time { return now }
	first := strings.Join([]string{userText("go"), sendMsg("c1", "bob")}, ",")
	tr.Observe("t", "s", "", bschemas.Anthropic, anthropicBody(first))
	now = now.Add(50 * time.Minute)
	body := anthropicBody(first + "," + userText(`<teammate-message teammate_id="bob">done</teammate-message>`) + "," + sendMsg("c2", "bob"))
	if got := tr.Observe("t", "s", "", bschemas.Anthropic, body).OpenTeammate; got != 1 {
		t.Fatalf("%d open after the new send, want 1", got)
	}
	var got int
	for i := 1; i <= 5; i++ { // a request every 10 minutes: 10..50 minutes after the new send
		now = now.Add(10 * time.Minute)
		if got = tr.Observe("t", "s", "", bschemas.Anthropic, body).OpenTeammate; got != 1 {
			t.Fatalf("%d open %d min after the new send, want 1 (a fresh wait)", got, i*10)
		}
	}
	now = now.Add(10 * time.Minute) // 60 minutes after the new send
	if got = tr.Observe("t", "s", "", bschemas.Anthropic, body).OpenTeammate; got != 0 {
		t.Errorf("%d open 60 min after the new send, want 0: the cap must end an unanswered second ask", got)
	}
}

// Ask, answer, ask again, no second answer: the old answer sits BETWEEN the two sends and must not
// close or re-date the second wait on any rescan.
func TestAnswerBetweenTwoSendsDoesNotResetTheCap(t *testing.T) {
	answers := map[string]string{
		"teammate reply": `<teammate-message teammate_id="bob">done</teammate-message>`,
		"idle notice":    `<teammate-message teammate_id="x">{"type":"idle_notification","from":"bob"}</teammate-message>`,
	}
	for name, ans := range answers {
		tr := New()
		now := time.Unix(0, 0)
		tr.now = func() time.Time { return now }
		body := anthropicBody(strings.Join([]string{userText("go"), sendMsg("c1", "bob"), userText(ans), sendMsg("c2", "bob")}, ","))
		var got int
		for i := 0; i <= 6; i++ { // 0..60 minutes
			got = tr.Observe("t", "s", "", bschemas.Anthropic, body).OpenTeammate
			if i < 5 && got != 1 {
				t.Fatalf("%s: %d open at %d min, want 1 (still waiting)", name, got, i*10)
			}
			now = now.Add(10 * time.Minute)
		}
		if got != 0 {
			t.Errorf("%s: %d open at 60 min, want 0", name, got)
		}
	}
}
