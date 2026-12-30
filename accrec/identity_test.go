package accrec

import (
	"testing"

	"github.com/rossoctl/context-guru/agent"
)

// userIDBody wraps a Claude Code metadata.user_id value, which is itself a JSON string the
// client encodes, exactly as claudecode.UserID reads it off the real wire. jsonString is
// billed.go's own helper (this package already has one; a second would redeclare it).
func userIDBody(userID string) []byte {
	return []byte(`{"metadata":{"user_id":` + jsonString(userID) + `}}`)
}

func TestRawUserKey(t *testing.T) {
	cc := agent.Client{} // UserID falls back to Claude Code's own rule for the zero Client (CLAUDE.md: Client-specific code)
	for _, c := range []struct {
		name   string
		userID string
		want   string
	}{
		{"account id wins", `{"account_uuid":"acct-1","device_id":"dev-1"}`, "a:acct-1"},
		{"empty account falls back to device (context-guru#1908, option 2)", `{"account_uuid":"","device_id":"dev-1"}`, "d:dev-1"},
		{"no account, no device", `{"account_uuid":"","device_id":""}`, ""},
		{"legacy flat form", "user_abc_account_acct-1_session_sess-1", "l:user_abc_account_acct-1"},
		{"a plain id names no one", "plain-conversation-id", ""},
		{"empty user_id", "", ""},
	} {
		body := userIDBody(c.userID)
		if got := RawUserKey(cc, body); got != c.want {
			t.Errorf("%s: RawUserKey(%q) = %q, want %q", c.name, c.userID, got, c.want)
		}
	}
	if got := RawUserKey(cc, nil); got != "" {
		t.Errorf("a nil body gave %q, want \"\"", got)
	}
}
