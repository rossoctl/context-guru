package c3lib

import "net/http"

// The check skips test files: no hit here.
func readsInTest(r *http.Request) string { return r.URL.Path }
