package accrec

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
)

// FallbackBody re-parses raw the same way Recorder.Begin/End already do (accwire.For(raw).Parse),
// for use only when the normal parse never ran at all: a record dropped before accEndNow
// completed (Sub-plan C6a's known gap). Recorder.Record builds Client/ForwardedBody itself and
// keeps them on the host's capture for the normal path; this is the fallback for the path where
// that never happened, so Client/ForwardedBody stayed the zero value, which would read as "the
// body was empty" (body.in/out.*.count all 0) rather than "never captured" -- the events module
// has no presence flag for this group at all (unlike UsagePresent/ToolDeclsKnown).
//
// lookup is the Recorder's own thinking-token table (Thinking.Lookup): read-only, so calling it a
// second time for the same body is safe and gives the identical result Record's own parse would
// have. An empty raw (the host never captured even the raw bytes) gives the zero Body, same as the
// caller already had -- not a guess.
func FallbackBody(raw []byte, lookup accountant.OpaqueCount) (accountant.Body, []accountant.Breakpoint) {
	if len(raw) == 0 {
		return accountant.Body{}, nil
	}
	return accwire.For(raw).Parse(raw, lookup)
}
