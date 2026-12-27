package agent

import "regexp"

// The three markers below are strings only Claude Code sends (CLAUDE.md, "Client-specific code"):
// a peer session's message, delivered as role:user text under one of two tag spellings, and a
// backgrounded task's own finish signal. They live here, in the agent package itself, rather than
// in a wake/trigger-classification package, so every caller -- waitcause's own classifyWake, and
// eventfacts' trigger.kind (events.md §6.5.1), both of which need these same two checks -- reads
// one shared, client-named copy instead of each keeping its own (archcheck's c1: a client signal
// outside the agent packages).
var (
	teammateMarkerRE   = regexp.MustCompile(`<teammate-message|<cross-session-message`)
	taskNotifMarkerRE  = regexp.MustCompile(`<task-notification>`)
	agentMessageFromRE = regexp.MustCompile(`<agent-message\s+from="([^"]+)"`)
)

// AgentMessageFromRE is exported for a caller that needs the "from" capture group, not just the
// boolean match BackgroundFinishMarker gives: waitcause's own closeTeammate/closeByID bookkeeping
// reads the agent id a background task's finish signal names.
var AgentMessageFromRE = agentMessageFromRE

// TeammateMarker and BackgroundFinishMarker are the two textual markers trigger.kind
// (accountant/events, events.md §6.5.1) and waitcause's own classifyWake both read off a text
// block: "a teammate's message" and "a background task's own finish signal". Both are pure text
// matches; no state, no lock.
func TeammateMarker(cl Client, text string) bool {
	return teammateMarkerRE.MatchString(text) || cl.Injected().IsTeammate(text)
}

func BackgroundFinishMarker(text string) bool {
	return taskNotifMarkerRE.MatchString(text) || agentMessageFromRE.MatchString(text)
}
