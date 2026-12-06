package c2lib

import (
	"net/http"
	"net/textproto"
)

const vendorKey = "X-Stainless-Lang"

var alias = "x-app"

func hits(r *http.Request, h http.Header, name string) {
	_ = http.Header.Get(h, "X-Stainless-Os") // want `reads X-Stainless-Os`
	_ = h.Get("thread-id")                   // want `reads thread-id`
	_ = h.Get("x-task-id")                   // want `reads x-task-id`
	_ = r.UserAgent()                        // want `reads User-Agent`
	_ = h.Get("User-Agent")                  // want `reads User-Agent`
	_ = r.Header.Get("user-agent")           // want `reads user-agent`
	_ = h.Get(vendorKey)                     // want `reads X-Stainless-Lang`
	_ = h["Originator"]                      // want `reads Originator`
	_ = h.Get("x-codex-turn-metadata")       // want `reads x-codex-turn-metadata`
	_ = h.Get("x-opencode-session-id")       // want `reads x-opencode-session-id`
	_ = h.Get("x-claude-code-agent-id")      // want `reads x-claude-code-agent-id`
	_ = h.Get("x-context-guru-client")       // want `reads x-context-guru-client`
	_ = h.Get(name)                          // want `computed key \(cannot check\)`
	_ = h.Get(alias)                         // want `computed key \(cannot check\)`
	_ = h.Values(name + "x")                 // want `computed key \(cannot check\)`
	_ = h[name]                              // want `computed key \(cannot check\)`
	m := textproto.MIMEHeader(h)
	_ = m.Get("User-Agent") // want `reads User-Agent`
}

func fine(r *http.Request, h http.Header) {
	_ = h.Get("Anthropic-Version") // protocol header, not client identity
	_ = h.Values("Anthropic-Beta")
	_ = h["Openai-Organization"]
	_ = h.Get("x-pi")  // no cited source: not a client header
	_ = h.Get("X-App") // no cited source
	_ = h.Get("Content-Type")
	_ = h.Get("Content-Encoding")
	_ = h.Get("Authorization")
	_ = h.Get("x-context-guru-session")
	_ = h.Get("x-request-kind")
	_ = h.Get("X-Pipeline") // "x-pi" is a family only before a dash
	_ = h.Get("X-Application")
	_ = h["Content-Length"]
	h.Set("User-Agent", "x")             // a write
	h.Add("Anthropic-Version", "1")      // a write
	h.Del("X-App")                       // a write
	h["User-Agent"] = []string{"x"}      // a write
	_ = http.Header{"User-Agent": {"x"}} // a literal
	_ = r.Method
	_ = r.Header
}

func marked(h http.Header) {
	//arch:ok c2 the test shows a marker on the line above
	_ = h.Get("User-Agent")
	_ = h.Get("X-App") //arch:ok c2 the test shows a marker on the same line
	//arch:ok c2
	_ = h.Get("User-Agent") // want `reads User-Agent`
}

type other struct{}

func (other) Get(string) string { return "" }
func (other) UserAgent() string { return "" }

func notHTTP(o other, m map[string]string) {
	_ = o.Get("User-Agent")
	_ = o.UserAgent()
	_ = m["User-Agent"]
}
