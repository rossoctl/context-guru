package proxyapp

import "net/http"

func hostReads(r *http.Request, h http.Header) { _ = r.UserAgent(); _ = h.Get("x-app") } // a host may read headers
