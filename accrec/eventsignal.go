package accrec

import "github.com/rossoctl/accountant/events"

// signalEventEnum maps the client hook's own wire names (keepalive.signalEvents:
// "SessionEnd"/"SessionStart"/"Notification") to events.md §6.13's signal.event enum
// (session_end/session_start/notification/other). The events module's enum check is an exact,
// case-sensitive match (encode_common.go's enumOrOther), so passing the wire name through
// unmapped silently turns every record into "other" — found by both round-1 reviewers.
var signalEventEnum = map[string]string{
	"SessionEnd":   "session_end",
	"SessionStart": "session_start",
	"Notification": "notification",
}

// BuildSignal fills events.Signal for one accepted /signal call (Sub-plan C3,
// docs/accountant/events-integration-plan.md). event is the client hook's own wire name; kind is
// keepalive.NormalizeSignal's own output, already the spec's lowercase vocabulary, so it needs no
// mapping here. applied/retired are keeper.signal's return: effect is "retired" only when the
// keeper actually dropped entries, "recorded" for every other case the spec defines (applied with
// nothing to retire, or not applied at all — events.md §6.13 has no third "ignored" value).
func BuildSignal(tenant, session, event, kind string, applied bool, retired int) events.Signal {
	effect := "recorded"
	if applied && retired > 0 {
		effect = "retired"
	}
	return events.Signal{
		Session: session, Tenant: tenant,
		Event:  signalEventEnum[event], // "" (absent, E4) for a name outside the closed set, never guessed
		Kind:   kind,
		Effect: effect,
	}
}
