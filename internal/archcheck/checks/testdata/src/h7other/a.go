package h7other

import (
	"h7liba"
	"h7libb"
	"h7libc"
)

// Chain is a chain of 3 steps. This package is not a host package, so the check does not read it.
func Chain(s string) string {
	r := h7liba.Parse(s)
	return h7libc.Record(h7libb.Decide(r.Do()))
}
