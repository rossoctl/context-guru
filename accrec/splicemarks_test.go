package accrec

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
)

// spliceBody is an Anthropic request body of the given message elements. The last text block carries the cache mark.
func spliceBody(msgs []string) []byte {
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"messages":[` + strings.Join(msgs, ",") + `]}`)
}

func spliceText(role, id string, n int) string {
	return fmt.Sprintf(`{"role":%q,"content":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral"}}]}`, role, id+strings.Repeat(".", n))
}

func spliceThinking(id string, sig int) string {
	return `{"role":"assistant","content":[{"type":"thinking","thinking":"` + id + `","signature":"` +
		strings.Repeat("S", sig) + `"},{"type":"text","text":"ok"}]}`
}

// A summarizer splice as apply/ops.go builds it, with Size.Bytes only and no Spans, over many client messages that
// hold thinking signatures after the first one. It books through the same Recorder and the same Withhold gate as
// the proxy. accountant v0.14.0 read the marks of the first removed message only, priced the later signatures as
// text, failed the conservation check and withheld the request as implausible_size, so it booked no saving
// (accountant#147, #148). The figure is pinned: a change of it is a change of what the proxy books.
func TestSummarizerSpliceWithSignaturesBooksItsSaving(t *testing.T) {
	const thinking, sig = 100, 1400
	client := []string{spliceText("user", "m0", 40000)}
	removed := len(client[0])
	for i := 0; i < thinking; i++ {
		m := spliceThinking(fmt.Sprintf("t%d", i), sig)
		client = append(client, m)
		removed += len(m)
	}
	tail := spliceText("user", "tail", 20000)
	client = append(client, tail)
	summary := spliceText("user", "summary", 500)
	fwd := []string{summary, tail}

	clientBody, fwdBody := spliceBody(client), spliceBody(fwd)
	rec := NewRecorder()
	facts := accountant.EntryFacts{TTL: 5 * time.Minute, Lifetime: accountant.LifetimeExact}
	th := accountant.Thread{ID: "main"}
	t0 := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	// The first request warms the cache with the whole client body.
	r0 := rec.Begin(accountant.RequestMeta{RequestID: "r0", Session: "s", At: t0}, clientBody)
	rec.End(r0, th, clientBody, nil, facts)
	rec.Compute(r0, Usage{CacheWrite: int64(len(clientBody) * 2 / 5)})

	// The second request reports the splice: wire messages [0, thinking+1) become one.
	op := accountant.Operation{
		ID: "o1", Kind: accountant.KindRewrite, Operator: accwire.Operator("summarize"), ChangeID: "c",
		At:            accountant.Position{Section: accountant.SectionMessages, Index: 0},
		SizeBefore:    accountant.Size{Bytes: removed},
		SizeAfter:     accountant.Size{Bytes: len(summary)},
		MessageSplice: &accountant.MessageSplice{At: 0, Removed: thinking + 1, Inserted: 1},
	}
	r1 := rec.Begin(accountant.RequestMeta{RequestID: "r1", Session: "s", At: t0.Add(time.Minute)}, clientBody)
	rec.End(r1, th, fwdBody, []accountant.Operation{op}, facts)
	res := rec.Compute(r1, Usage{CacheWrite: int64(len(fwdBody) * 2 / 5)})

	if len(res.Checks) != 0 {
		t.Errorf("Checks = %+v, want none", res.Checks)
	}
	if w := accountant.Withhold(res); w != "" {
		t.Errorf("Withhold = %q, want the saving booked", w)
	}
	var saved int
	for _, p := range res.Ops {
		if p.OpID == "o1" {
			s := p.Saved
			saved = s.Input + s.CacheRead + s.CacheWrite5m + s.CacheWrite1h
		}
	}
	const want = 20892
	if saved != want {
		t.Fatalf("saved = %d tokens, want %d", saved, want)
	}
}
