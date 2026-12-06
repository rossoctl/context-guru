package main

import (
	"net/http"
	"strings"

	"agent"
	"agent/bob"
)

const codexRoute = "/openai/v1/responses"

const bobModelPath = bob.ModelPath

type up struct{ path string }

func main() {}

// A host may read the route path. These are the rule-1 hits: a path test picks a client.
func hits(w http.ResponseWriter, r *http.Request, route string, u up) (c agent.Client, name string) {
	if r.URL.Path == "/openai/v1/responses" { // want `chosen by route path \(/openai/v1/responses\)`
		c = agent.Client{Name: "x"}
	}
	if strings.HasPrefix(r.URL.Path, "/backend-api/") { // want `chosen by route path \(/backend-api/\)`
		return agent.Client{}, ""
	}
	if r.URL.Path != codexRoute { // want `chosen by route path \(/openai/v1/responses\)`
		name = "codex"
	}
	switch r.URL.Path {
	case codexRoute: // want `chosen by route path \(/openai/v1/responses\)`
		name = agent.ClientCodex
	case "/other":
		name = "other"
	}
	switch {
	case strings.Contains(route, "/cx/"): // want `chosen by route path \(/cx/\)`
		name = "opencode"
	}
	if u.path == "/x" && name == "bob" { // want `chosen by route path \(/x\)`
		return
	}
	ok := strings.HasSuffix(route, "/y") || name == agent.ClientBob // want `chosen by route path \(/y\)`
	_ = ok
	if strings.HasPrefix(route, "/z") { // want `chosen by route path \(/z\)`
		pass(c)
	}
	return
}

func pass(agent.Client) {}

// Near misses: no hit.
func near(w http.ResponseWriter, r *http.Request, c agent.Client, route string, other string, filePath string) string {
	// A path test, and the branch names no client.
	if r.URL.Path == "/healthz" {
		return "ok"
	}
	// A client test, and no path test.
	if c.Name == agent.ClientBob {
		return "bob"
	}
	// A string that is not a request path: not a test on a path.
	if strings.HasPrefix(other, "/x/") {
		return "bob"
	}
	// A name that is a substring of a client name, not equal.
	if strings.HasPrefix(route, "/api/") {
		return "bobcat"
	}
	// A path compared with a constant that does not start with "/".
	if route == "codex" {
		return "x"
	}
	// A switch on a path, with a case that names no client.
	switch r.URL.Path {
	case "/a":
		return "a"
	}
	// A file path in a handler named "filePath" is not a path name of C3.
	if strings.HasPrefix(filePath, "/tmp/") {
		return "bob"
	}
	return ""
}

// The route of Bob's gateway is owned by an agent. The test is exempt.
func bobGateway(w http.ResponseWriter, r *http.Request, route string) agent.Client {
	if r.URL.Path == bob.ModelPath {
		return agent.Client{Name: agent.ClientBob}
	}
	if route == bobModelPath {
		return agent.Client{Name: agent.ClientBob}
	}
	if bob.IsProfile(r.Method, r.URL.Path) {
		return agent.Client{Name: agent.ClientBob}
	}
	if strings.HasPrefix(route, bob.ModelPath) || strings.HasSuffix(r.URL.Path, bobModelPath) {
		return agent.Client{Name: agent.ClientBob}
	}
	return agent.Client{}
}

// The marker exempts a hit.
func marked(r *http.Request) (c agent.Client) {
	//arch:ok c3 Bob's gateway has its own route here; the agent owns it
	if r.URL.Path == "/bobshell/x" {
		c = agent.Client{Name: agent.ClientBob}
	}
	return
}

// "path" is generic: outside a handler it is not a request path.
func notHandler(path string) string {
	if strings.HasPrefix(path, "/home/") {
		return agent.ClientBob
	}
	return ""
}
