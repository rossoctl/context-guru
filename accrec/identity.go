package accrec

import (
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/session"
)

// RawUserKey names the PERSON behind a request, raw: session.UserKey of c.UserID(body). It is the
// account id when the client states one, else the device id, else the older flat form's account
// part, else "" (session.UserKey's own rule). The caller passes this to events.IdentityFacts.
// UserHash; the accountant module hashes it (idHash("user", ...)) before it is ever stored or
// sent. The raw key itself never leaves memory.
//
// context-guru#1908 (owner decision, option 2): a Claude Code request's metadata.user_id carries
// an account_uuid that is empty on real (API-key-billed) traffic, so the account part alone would
// leave user_hash absent on almost every request. session.UserKey's device-id fallback is used
// instead, which means one person on two machines counts as two. dashcapture.go's dashboard path
// (res.UserKey) used this rule before this function existed; this is that rule, moved here so
// every caller -- the request/ping/call event paths, the dashboard, and later Cortex -- uses the
// one implementation instead of a second copy.
func RawUserKey(c agent.Client, body []byte) string {
	return session.UserKey(c.UserID(body))
}
