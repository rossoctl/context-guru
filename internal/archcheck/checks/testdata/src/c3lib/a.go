package c3lib

import (
	"net/http"
	"net/url"
	"strings"

	"agent"
	"agent/bob"
)

// Rule 2: a library reads the route path. Each read is a hit.
func reads(r *http.Request) {
	_ = r.URL.Path          // want `library code reads the route path; take it from the host`
	_ = r.URL.RawPath       // want `library code reads the route path; take it from the host`
	_ = r.URL.EscapedPath() // want `library code reads the route path; take it from the host`
	_ = r.URL.RequestURI()  // want `library code reads the route path; take it from the host`
	_ = r.RequestURI        // want `library code reads the route path; take it from the host`
	req := *r
	_ = req.URL.Path // want `library code reads the route path; take it from the host`
}

// A marker with a reason exempts the read.
func marked(r *http.Request) string {
	return r.URL.Path //arch:ok c3 a test double that records the path it was called on
}

// A marker on the line above also works.
func markedAbove(r *http.Request) string {
	//arch:ok c3 the library only echoes the path into a log line
	return r.URL.Path
}

// Near misses for rule 2: no hit.
func notRoutes(r *http.Request, u *url.URL, s string) {
	_ = u.Path             // a url.URL that is not a request's: a config value
	_ = r.URL.RawQuery     // the query is not the route
	_ = r.URL.Host         // not the path
	_ = r.Method           // not the path
	_ = r.Header.Get("a")  // not the path
	_ = r.Pattern          // the mux pattern: not read (see "What C3 does not find")
	p := &url.URL{Path: s} // writing a url.URL literal is not a read of a request
	_ = p
}

// Rule 1 in a library: a condition on a path that picks a client.
func pick(r *http.Request, upPath string) agent.Client {
	if strings.HasPrefix(upPath, "/openai/") { // want `the client is chosen by route path \(/openai/\)`
		return agent.Client{Name: agent.ClientCodex}
	}
	return agent.Client{}
}

// Near miss: the path test has no client in its branch.
func noClient(upPath string) int {
	if strings.HasPrefix(upPath, "/openai/") {
		return 1
	}
	return 0
}

// Near miss: a client branch with no path test.
func byName(cl agent.Client) string {
	if cl.Name == agent.ClientBob {
		return "/inference/v1/chat/completions"
	}
	return ""
}

// Near miss: Bob's model route belongs to an agent that owns it. The test is exempt.
func owned(path string, r *http.Request) agent.Client {
	if r != nil && path == bob.ModelPath {
		return agent.Client{Name: agent.ClientBob}
	}
	if bob.IsProfile(r.Method, path) {
		return agent.Client{Name: agent.ClientBob}
	}
	return agent.Client{}
}

// A marker with no reason exempts nothing.
func noReason(r *http.Request) string {
	//arch:ok c3
	return r.URL.Path // want `library code reads the route path`
}
