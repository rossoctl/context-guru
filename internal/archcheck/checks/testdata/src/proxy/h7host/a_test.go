package h7host

import (
	"h7liba"
	"h7libb"
	"h7libc"
)

// A test file is not read: no want.
func chainInTest(s string) string {
	r := h7liba.Parse(s)
	return h7libc.Record(h7libb.Decide(r.Do()))
}
