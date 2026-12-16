package apply

import (
	"strings"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
)

// One property for every operation that builds its ChangeID from content (#1138, #1579, #1595): a cache
// mark that moves, appears or goes away leaves the ChangeID as it was, and a real content change gives
// another. Each case builds the body for a variant of the marks and for a variant of the content, and
// returns the ChangeIDs the real reporter gives for it.

const mk = `"cache_control":{"type":"ephemeral"}`

// blocks renders text blocks, with the mark on block markAt (-1 for none).
func blocks(markAt int, texts ...string) string {
	var out []string
	for i, tx := range texts {
		m := ""
		if i == markAt {
			m = "," + mk
		}
		out = append(out, `{"type":"text","text":"`+tx+`"`+m+`}`)
	}
	return strings.Join(out, ",")
}

func ids(ops []accountant.Operation) string {
	var s []string
	for _, o := range ops {
		s = append(s, o.ChangeID)
	}
	return strings.Join(s, "|")
}

func TestChangeIDsIgnoreCacheMarksAndFollowContent(t *testing.T) {
	big := strings.Repeat("e", 5000)
	for _, tc := range []struct {
		name string
		// ids returns the ChangeIDs for the marks variant (0, 1, 2) and the content variant (0, 1).
		ids func(mark, content int) string
	}{
		{"tail breakpoint", func(mark, content int) string {
			txt := []string{"reminder", "fix it", big + strings.Repeat("x", content)}
			body := []byte(`{"messages":[{"role":"user","content":[` + blocks([]int{0, 1, 0}[mark], txt...) + `]}]}`)
			out, ok := markTail(body)
			if !ok {
				return "no-mark"
			}
			op, _ := tailOp(body, out)
			return op.ChangeID
		}},
		{"relabel", func(mark, content int) string {
			txt := []string{"one", "two" + strings.Repeat("x", content)}
			before := []byte(`{"messages":[{"role":"user","content":[` + blocks(mark%2, txt...) + `]}]}`)
			after, _ := RelabelAllTTL1h(before, "anthropic")
			return ids(relabelOps(before, after))
		}},
		{"headttl root", func(mark, content int) string {
			// The op is anchored on the last message (#1760), so the content variant changes that message.
			txt := []string{"head", "second"}
			cl := []byte(`{"cache_control":{"type":"ephemeral"},"system":[` + blocks(mark%2, txt...) + `],"messages":[{"role":"user","content":"hi` + strings.Repeat("x", content) + `"}]}`)
			fw := []byte(strings.Replace(string(cl), `{"cache_control":{"type":"ephemeral"}`, `{"cache_control":{"type":"ephemeral","ttl":"1h"}`, 1))
			return ids(accwire.Messages.EnvelopeOps(cl, fw))
		}},
		{"system relabel", func(mark, content int) string {
			// The client's mark on block 0 has another value (a 5m ttl), or sits after the text.
			head := `{"type":"text","text":"head` + strings.Repeat("x", content) + `",` + []string{`"cache_control":{"type":"ephemeral"}`, `"cache_control":{"type":"ephemeral","ttl":"5m"}`, `"cache_control":{"ttl":"5m","type":"ephemeral"}`}[mark] + `}`
			cl := []byte(`{"system":[` + head + `,{"type":"text","text":"second"}],"messages":[{"role":"user","content":"hi"}]}`)
			fw := []byte(strings.Replace(strings.Replace(string(cl), `"ttl":"5m",`, "", 1), `"cache_control":{"type":"ephemeral"`, `"cache_control":{"type":"ephemeral","ttl":"1h"`, 1))
			fw = []byte(strings.Replace(string(fw), `,"ttl":"5m"`, "", 1))
			return ids(accwire.Messages.EnvelopeOps(cl, fw))
		}},
		{"system edited in place", func(mark, content int) string {
			txt := []string{"head" + strings.Repeat("x", content), "second"}
			cl := []byte(`{"system":[` + blocks([]int{0, 1, -1}[mark], txt...) + `],"messages":[{"role":"user","content":"hi"}]}`)
			fw := []byte(strings.Replace(string(cl), `"text":"head`, `"text":"H`, 1))
			return ids(accwire.Messages.EnvelopeOps(cl, fw))
		}},
		{"tool declaration", func(mark, content int) string {
			tool := func(name string, m bool) string {
				c := ""
				if m {
					c = "," + mk
				}
				return `{"name":"` + name + `","description":"d` + strings.Repeat("x", content) + `"` + c + `}`
			}
			name := []string{"a", "a", "a"}[mark]
			cl := []byte(`{"tools":[` + tool(name, mark == 1) + `,` + tool("b", false) + `],"messages":[{"role":"user","content":"hi"}]}`)
			fw := []byte(`{"tools":[` + tool(name, mark == 1)[:len(tool(name, mark == 1))-1] + `,"defer_loading":true}` + `,` + tool("c"+strings.Repeat("y", content), false) + `],"messages":[{"role":"user","content":"hi"}]}`)
			return ids(accwire.Messages.EnvelopeOps(cl, fw))
		}},
		{"message rewritten", func(mark, content int) string {
			txt := []string{"env" + strings.Repeat("x", content)}
			before := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"system","content":[` + blocks([]int{0, -1, 0}[mark], txt...) + `]}]}`)
			after := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"system","content":"list"}]}`)
			return ids(accwire.Messages.MessageOps("tooldefer", before, after))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := tc.ids(0, 0)
			if base == "" || base == "no-mark" {
				t.Fatalf("the case builds no operation: %q", base)
			}
			for mark := 1; mark <= 2; mark++ {
				if got := tc.ids(mark, 0); got != base {
					t.Errorf("mark variant %d changed the ChangeID: %q then %q", mark, base, got)
				}
			}
			// A real content change is a different change. A message rewritten in place is the one
			// exception: its ID is the message index (#1138), so the content does not enter it.
			if tc.name != "message rewritten" {
				if got := tc.ids(0, 1); got == base {
					t.Errorf("a content change kept the ChangeID %q", base)
				}
			}
		})
	}
}
