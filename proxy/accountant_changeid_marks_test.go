package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/thread"
)

// #1595. Two requests carry the same content and the client moves its own cache mark between two blocks.
// That is one change, so its ChangeID must not move, and the sum check must hold on both requests. Each
// request goes through the real apply relabel, the real envelope reporter and the real accountant library.
func runMarkMove(t *testing.T, tokens int64, bodies ...[]byte) (ids [][]string) {
	t.Helper()
	st := newSavingsTracker()
	t0 := time.Unix(1_700_000_000, 0)
	for i, client := range bodies {
		fwd, ops := relabelled(t, client, thread.Primary)
		var got []string
		for _, o := range ops {
			got = append(got, o.ChangeID)
		}
		ids = append(ids, got)
		req := st.begin(accountant.RequestMeta{RequestID: "r" + strings.Repeat("x", i+1), Session: "s", Model: "m", At: t0.Add(time.Duration(i) * time.Minute)}, client)
		st.end(req, accountant.Thread{ID: "main"}, fwd, ops, accountant.EntryFacts{TTL: time.Hour, Lifetime: accountant.LifetimeExact})
		res := st.compute(req, Usage{CacheWrite: tokens, CacheWrite1h: tokens})
		for _, c := range res.Checks {
			t.Errorf("request %d: check %q failed: %s", i, c.Check, c.Detail)
		}
	}
	return ids
}

func TestRelabelKeepsOneChangeIDWhenTheClientMarkMoves(t *testing.T) {
	const mark = `,"cache_control":{"type":"ephemeral"}`
	body := func(at int) []byte {
		blocks := make([]string, 3)
		for i, txt := range []string{"one", "two", strings.Repeat("three ", 2000)} {
			m := ""
			if i == at {
				m = mark
			}
			blocks[i] = `{"type":"text","text":"` + txt + `"` + m + `}`
		}
		return []byte(`{"model":"aws/claude-opus-5","system":[{"type":"text","text":"head","cache_control":{"type":"ephemeral"}}],` +
			`"messages":[{"role":"user","content":[` + strings.Join(blocks, ",") + `]}]}`)
	}
	ids := runMarkMove(t, 3000, body(0), body(1))
	if len(ids[0]) == 0 || strings.Join(ids[0], "|") != strings.Join(ids[1], "|") {
		t.Errorf("ChangeIDs moved with the client's mark: %v then %v", ids[0], ids[1])
	}
}

func TestRootHeadTTLKeepsOneChangeIDWhenTheClientMarkMoves(t *testing.T) {
	body := func(at int) []byte {
		blocks := make([]string, 2)
		for i, txt := range []string{"head", "second"} {
			m := ""
			if i == at {
				m = `,"cache_control":{"type":"ephemeral"}`
			}
			blocks[i] = `{"type":"text","text":"` + txt + `"` + m + `}`
		}
		return []byte(`{"model":"aws/claude-opus-5","cache_control":{"type":"ephemeral"},"system":[` + strings.Join(blocks, ",") +
			`],"messages":[{"role":"user","content":"hi"}]}`)
	}
	ids := runMarkMove(t, 35, body(0), body(1))
	var root [2]string
	for i := range ids {
		for _, id := range ids[i] {
			if strings.HasPrefix(id, "headttl:root:") {
				root[i] = id
			}
		}
	}
	if root[0] == "" || root[0] != root[1] {
		t.Errorf("headttl:root ChangeID moved with the client's mark: %q then %q (all %v)", root[0], root[1], ids)
	}
}
