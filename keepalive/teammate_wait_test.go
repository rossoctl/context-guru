package keepalive

import (
	"fmt"
	"strings"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/waitcause"
)

func leadBody(msgs ...string) []byte {
	return []byte(`{"model":"claude-sonnet-5","messages":[` + strings.Join(msgs, ",") + `]}`)
}

func lu(text string) string {
	return fmt.Sprintf(`{"role":"user","content":[{"type":"text","text":%q}]}`, text)
}

const leadSend = `{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"SendMessage","input":{"to":"uds:/tmp/cc-socks/67224.sock","message":"status?"}}]}`
const leadSendResult = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"Message queued."}]}`

// pingsFor runs the lead's turn end through the tracker and the plan: the lead sent a message to
// a peer session, then ended a turn with end_turn and no tool call.
func pingsFor(t *testing.T, answer string) (string, int) {
	t.Helper()
	msgs := []string{lu("go"), leadSend, leadSendResult}
	if answer != "" {
		msgs = append(msgs, lu(answer))
	}
	obs := waitcause.New().Observe("t", "s", "", bschemas.Anthropic, leadBody(msgs...))
	cause, _ := waitcause.ClassifyWaitingFor(nil, "end_turn", false, true, obs.OpenBackground, obs.OpenTeammate)
	return cause, planPolicy().WaitPings(cause, false)
}

// A person's wait after every teammate answered gets base+1 pings. A teammate that still works keeps base.
func TestLeadPersonWaitAfterTeammateAnswered(t *testing.T) {
	base := planPolicy().MaxPings
	reply := `<cross-session-message from="uds:/tmp/cc-socks/67224.sock" from-name="peer" from-mode="prompting">done</cross-session-message>`
	if cause, n := pingsFor(t, reply); cause != waitcause.WaitingHuman || n != base+1 {
		t.Errorf("answered: cause=%s pings=%d, want human and %d", cause, n, base+1)
	}
	if cause, n := pingsFor(t, ""); cause != waitcause.WaitingTeammate || n != base {
		t.Errorf("still working: cause=%s pings=%d, want teammate and %d (a real teammate wait keeps its plan)", cause, n, base)
	}
}
