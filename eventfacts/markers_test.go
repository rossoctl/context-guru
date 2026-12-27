package eventfacts

import (
	"testing"

	"github.com/rossoctl/context-guru/agent"
)

// These cover the two exported, text-only readers trigger.kind (accountant/events, events.md
// §6.5.1) uses: self-contained copies of the same two checks waitcause.classifyWake makes over
// its own regexes (waitcause/waitcause.go's own doc comment on why they are copies, not a shared
// call) -- see classifyWake's own switch and TestClassifyWake* in waitcause/waitcause_test.go for
// the behavior these two functions factor out there.

func TestTeammateMarkerOnTeammateMessage(t *testing.T) {
	if !TeammateMarker(agent.Client{}, `<teammate-message from="peer">hi</teammate-message>`) {
		t.Error("TeammateMarker = false, want true")
	}
}

func TestTeammateMarkerOnCrossSessionMessage(t *testing.T) {
	if !TeammateMarker(agent.Client{}, `<cross-session-message from="uds:/tmp/cc-socks/1.sock">hi</cross-session-message>`) {
		t.Error("TeammateMarker = false, want true")
	}
}

func TestTeammateMarkerFalseOnPlainText(t *testing.T) {
	if TeammateMarker(agent.Client{}, "please fix the failing test") {
		t.Error("TeammateMarker = true, want false")
	}
}

func TestBackgroundFinishMarkerOnTaskNotification(t *testing.T) {
	if !BackgroundFinishMarker("<task-notification>done</task-notification>") {
		t.Error("BackgroundFinishMarker = false, want true")
	}
}

func TestBackgroundFinishMarkerOnAgentMessageFrom(t *testing.T) {
	if !BackgroundFinishMarker(`<agent-message from="sub-1">handed back</agent-message>`) {
		t.Error("BackgroundFinishMarker = false, want true")
	}
}

func TestBackgroundFinishMarkerFalseOnPlainText(t *testing.T) {
	if BackgroundFinishMarker("please fix the failing test") {
		t.Error("BackgroundFinishMarker = true, want false")
	}
}
