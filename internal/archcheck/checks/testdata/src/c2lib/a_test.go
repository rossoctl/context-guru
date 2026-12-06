package c2lib

import "net/http"

func inTest(h http.Header) { _ = h.Get("User-Agent") } // test files are skipped
