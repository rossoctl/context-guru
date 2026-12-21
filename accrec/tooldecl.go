package accrec

import (
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/eventfacts"
)

// BuildToolDecls is a thin wrapper over eventfacts.BuildToolDecls (accountant#85, moved out of
// accrec so Cortex can call the same, real implementation instead of its own hand-copied port).
// See eventfacts/tooldecl.go for the full behavior this delegates to, and proxy/eventsemit.go for
// how this host calls it.
func BuildToolDecls(wire string, clientRaw, forwardedRaw []byte) (decls []events.ToolDecl, known bool) {
	return eventfacts.BuildToolDecls(wire, clientRaw, forwardedRaw)
}
