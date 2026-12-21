package accrec

import (
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/eventfacts"
)

// BuildMessageShape is a thin wrapper over eventfacts.BuildMessageShape (accountant#85, moved out
// of accrec so Cortex can call the same, real implementation instead of its own hand-copied port,
// which only covered the Anthropic Messages dialect). See eventfacts/shape.go for the full
// behavior this delegates to, and proxy/eventsemit.go for how this host calls it.
func BuildMessageShape(wire string, raw []byte) events.MessageShape {
	return eventfacts.BuildMessageShape(wire, raw)
}
