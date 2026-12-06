package claude

import "net/http"

func ID(h http.Header) string { return h.Get("x-claude-code-agent-id") }
