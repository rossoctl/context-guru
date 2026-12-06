package dispatchtest

import "net/http"

// A test-support package is a fake server: reading the path is its job. No hit for the read rule.
func Handler(r *http.Request) string { return r.URL.Path }
