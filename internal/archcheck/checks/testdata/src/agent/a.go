package agent

import "net/http"

func Identify(h http.Header, r *http.Request) { _ = h.Get("User-Agent"); _ = r.UserAgent() }
