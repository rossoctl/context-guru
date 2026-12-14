package agent

import (
	"net/http"
	"strings"
)

// HeaderPrefix starts every header that context-guru reads from a client and that is not the
// upstream's: HeaderRequestKind (requestkind.go), x-context-guru-client (agent/pi), the host's
// own x-context-guru-session, x-context-guru-token and x-context-guru-ping, and any others. The
// prefix is matched without case, because an HTTP header name is case-insensitive.
const HeaderPrefix = "x-context-guru-"

// IsOwnHeader reports whether name is one of context-guru's own x-context-guru-* headers. A copy
// path (the proxy's copyHeaders) that already walks the headers calls this per name; a path that
// only strips them calls StripOwnHeaders.
func IsOwnHeader(name string) bool {
	return len(name) >= len(HeaderPrefix) && strings.EqualFold(name[:len(HeaderPrefix)], HeaderPrefix)
}

// StripOwnHeaders removes every x-context-guru-* header from h, in place. A host MUST do this
// before it forwards a request upstream, or a header such as HeaderRequestKind leaks to the
// provider (the host contract in this package's doc comment). The proxy strips them as part of
// its copyHeaders; a plugin host such as Cortex, which forwards the request's own header map, calls
// this on that map. A nil h is a no-op.
func StripOwnHeaders(h http.Header) {
	for name := range h {
		if IsOwnHeader(name) {
			h.Del(name)
		}
	}
}
