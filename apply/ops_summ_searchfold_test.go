package apply_test

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/store"
)

// rgOutput is search output with a repeated path prefix: searchfold folds it.
func rgOutput(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString("internal/some/deep/package/file_with_a_long_name.go:" + strings.Repeat("1", 1+i%3) + ":match of the pattern\n")
	}
	return b.String()
}

// summSearchfoldBody has search output both inside the span the summarizer folds away and in the
// tail it keeps verbatim, so searchfold has work on a kept message.
func summSearchfoldBody(t *testing.T) []byte { return summSearchfoldBodyN(t, 0) }

// summSearchfoldBodyN is the same transcript after n more turns. Each adds a tool exchange whose
// output searchfold folds, before the last text turns.
func summSearchfoldBodyN(t *testing.T, n int) []byte {
	t.Helper()
	cc := map[string]any{"type": "ephemeral"}
	tu := func(id string) map[string]any {
		return map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": "rg pattern"}}}}
	}
	tr := func(id, out string) map[string]any {
		return map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": out}}}
	}
	sys := []any{map[string]any{"type": "text", "text": "system a" + strings.Repeat(" padding", 40), "cache_control": cc}}
	long := strings.Repeat("some earlier turn text with words\n", 40)
	msgs := []any{
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "TASK: search"}}},
		tu("toolu_1"), tr("toolu_1", rgOutput(80)),
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "ok " + long}}},
		map[string]any{"role": "user", "content": "go on"},
		tu("toolu_2"), tr("toolu_2", rgOutput(80)),
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "read b"}}},
		map[string]any{"role": "user", "content": "reply"},
	}
	for i := 0; i < n; i++ {
		id := "toolu_x" + string(rune('a'+i))
		msgs = append(msgs, tu(id), tr(id, rgOutput(30+i)),
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "done " + id}}},
			map[string]any{"role": "user", "content": "more " + id})
	}
	msgs = append(msgs,
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "ten"}}},
		map[string]any{"role": "user", "content": "and again"},
		map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": "<system-reminder>r</system-reminder>", "cache_control": cc}}},
	)
	b, err := json.Marshal(map[string]any{"model": "aws/claude-sonnet-5", "max_tokens": 64, "system": sys, "messages": msgs})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The summarizer splice and searchfold in one request: every byte the forwarded body lost must be
// claimed by an operation, so the library's sum check passes and the saving can be booked.
func TestSummarizerWithSearchfoldPassesTheSumCheck(t *testing.T) {
	body := summSearchfoldBody(t)
	cfg := pipe(t, "pipeline: [cache_aware_summarizer, searchfold]\ncomponents:\n  cache_aware_summarizer:\n"+
		"    keep_last_turns: 2\n    min_tokens: 1\n"+
		"    trigger:\n      min_messages: 1\n      min_request_tokens: 1\n      min_request_frac: 0\n")
	p, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory(store.Options{})
	model := &recordingModel{reply: "<summary>SUMMARY-MARKER of the early turns</summary>"}
	run := func() apply.Result {
		return apply.BodyOpts(context.Background(), p, st, apply.Opts{
			Provider: bschemas.Anthropic, Body: body, Models: components.ModelSpec{Incoming: model},
		})
	}
	run()
	offload.WaitForAllSummariesForTest(5 * time.Second)
	res := run()
	if !strings.Contains(string(res.Body), "SUMMARY-MARKER") {
		t.Fatalf("the summarizer never spliced:\n%.400s", res.Body)
	}
	written, _, _ := apply.CacheAnchorStats()
	t.Logf("anchors written so far=%d", written)
	t.Logf("ops=%d dropped=%d", len(res.Trace.Ops), res.Trace.OpsDropped)
	for _, o := range res.Trace.Ops {
		t.Logf("op %s at %d splice=%v %d->%d", o.Operator, o.At.Index, o.MessageSplice != nil, o.SizeBefore.Bytes, o.SizeAfter.Bytes)
	}
	r := libraryResult(body, res.Body, res.Trace.Ops)
	for _, c := range r.Checks {
		t.Errorf("check %s failed: %s", c.Check, c.Detail)
	}
}

// The live shape, on ONE accountant tracker kept across the turns, as a host does. Turn 0 is the ask
// turn: the summary is commissioned, nothing is spliced, and searchfold folds the tool outputs. The
// next turns replay the checkpoint on longer transcripts, and searchfold folds the same outputs again,
// now after the splice. The same message must get the same ChangeID on both sides of the splice, or the
// library holds two active changes for it and the sum check fails.
func TestReplayedSummaryWithSearchfoldPassesTheSumCheck(t *testing.T) {
	cfg := pipe(t, "pipeline: [cache_aware_summarizer, searchfold]\ncomponents:\n  cache_aware_summarizer:\n"+
		"    keep_last_turns: 2\n    min_tokens: 1\n"+
		"    trigger:\n      min_messages: 1\n      min_request_tokens: 1\n      min_request_frac: 0\n")
	p, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory(store.Options{})
	model := &recordingModel{reply: "<summary>SUMMARY-MARKER of the early turns</summary>"}
	run := func(body []byte) apply.Result {
		return apply.BodyOpts(context.Background(), p, st, apply.Opts{
			Provider: bschemas.Anthropic, Body: body, Models: components.ModelSpec{Incoming: model},
		})
	}
	ts := accountant.NewTrackers()
	check := func(turn string, body []byte, res apply.Result) {
		t.Helper()
		t.Logf("%s: ops=%d dropped=%d", turn, len(res.Trace.Ops), res.Trace.OpsDropped)
		r := libraryResultOn(ts, turn, body, res.Body, res.Trace.Ops)
		for _, c := range r.Checks {
			t.Errorf("%s: check %s failed: %s", turn, c.Check, c.Detail)
		}
	}
	ask := summSearchfoldBodyN(t, 0)
	res := run(ask)
	if strings.Contains(string(res.Body), "SUMMARY-MARKER") {
		t.Fatal("the ask turn already spliced")
	}
	check("ask", ask, res)
	offload.WaitForAllSummariesForTest(5 * time.Second)
	for turn := 0; turn <= 3; turn++ {
		body := summSearchfoldBodyN(t, turn)
		res := run(body)
		if !strings.Contains(string(res.Body), "SUMMARY-MARKER") {
			t.Fatalf("turn %d: the checkpoint was not replayed:\n%.300s", turn, res.Body)
		}
		check("replay"+strconv.Itoa(turn), body, res)
	}
}
