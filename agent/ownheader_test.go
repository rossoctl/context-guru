package agent

import (
	"net/http"
	"testing"
)

func TestIsOwnHeader(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"x-context-guru-session", true},
		{"X-Context-Guru-Session", true},
		{"X-CONTEXT-GURU-PING", true},
		{HeaderRequestKind, true},
		{"x-context-guru-", true},
		{"authorization", false},
		{"x-api-key", false},
		{"x-context-gur", false},
		{"", false},
		{"content-type", false},
	}
	for _, c := range cases {
		if got := IsOwnHeader(c.name); got != c.want {
			t.Errorf("IsOwnHeader(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestStripOwnHeaders(t *testing.T) {
	h := http.Header{}
	h.Add("X-Context-Guru-Session", "s1")
	h.Add("x-context-guru-request-kind", "compaction")
	h.Add("Authorization", "Bearer k")
	h.Add("X-Api-Key", "k")
	h.Add("Content-Type", "application/json")

	StripOwnHeaders(h)

	if got := h.Get("X-Context-Guru-Session"); got != "" {
		t.Errorf("x-context-guru-session not stripped: %q", got)
	}
	if got := h.Get("x-context-guru-request-kind"); got != "" {
		t.Errorf("x-context-guru-request-kind not stripped: %q", got)
	}
	if got := h.Get("Authorization"); got != "Bearer k" {
		t.Errorf("Authorization changed: %q", got)
	}
	if got := h.Get("X-Api-Key"); got != "k" {
		t.Errorf("X-Api-Key changed: %q", got)
	}
	if got := h.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type changed: %q", got)
	}
}

func TestStripOwnHeadersNil(t *testing.T) {
	StripOwnHeaders(nil) // must not panic
}

// A map literal is a legal http.Header, and its key need not be in canonical form. Del
// re-canonicalizes its argument before deleting, so it misses a key stored uncanonicalized; a
// plain delete on the exact key h ranges over does not.
func TestStripOwnHeadersANonCanonicalKey(t *testing.T) {
	h := http.Header{
		"x-context-guru-token": {"secret"},
		"authorization":        {"Bearer k"},
	}

	StripOwnHeaders(h)

	if _, ok := h["x-context-guru-token"]; ok {
		t.Errorf("a non-canonical own-header key survived the strip: %v", h)
	}
	if got := h["authorization"]; len(got) != 1 || got[0] != "Bearer k" {
		t.Errorf("authorization changed: %v", got)
	}
}
