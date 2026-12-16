package apply_test

import (
	"strings"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"context"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/store"
	"github.com/tidwall/gjson"
	"time"
)

// itemOf is the hash the accountant keeps for message i of a body: PosHash.Item of the Body the host builds.
func itemOf(body []byte, i int) uint64 {
	b := accwire.For(body).Body(body)
	return b.Pos[b.Start[2]+i].Item
}

// One component on one message: the op carries the message's hash before and after the change.
func TestFingerprintOfOneRewrite(t *testing.T) {
	in := toolBody()
	res := traceOf(t, "attr1", bschemas.OpenAI, string(in))
	if len(res.Trace.Ops) != 1 {
		t.Fatalf("ops %+v", res.Trace.Ops)
	}
	o := res.Trace.Ops[0]
	if o.BeforeHash != itemOf(in, o.At.Index) || o.AfterHash != itemOf(res.Body, o.At.Index) || o.BeforeHash == o.AfterHash || o.BeforeHash == 0 {
		t.Errorf("hashes %x %x, want %x %x", o.BeforeHash, o.AfterHash, itemOf(in, o.At.Index), itemOf(res.Body, o.At.Index))
	}
	if o.SetsTTL != "" || o.InsertedHashes != nil || o.RemovedHashes != nil {
		t.Errorf("a rewrite carries only the two hashes: %+v", o)
	}
}

// Two components on one message: the bytes between them are not seen, so neither op carries hashes.
func TestFingerprintOfAChainIsLeftOut(t *testing.T) {
	res := traceOf(t, "attr1, attr2", bschemas.OpenAI, string(toolBody()))
	if len(res.Trace.Ops) != 2 {
		t.Fatalf("ops %+v", res.Trace.Ops)
	}
	for _, o := range res.Trace.Ops {
		if o.BeforeHash != 0 || o.AfterHash != 0 {
			t.Errorf("a chained op carries hashes: %+v", o)
		}
	}
}

// A summary carries the hash of each message it removed, as it read them, and of the one it inserted.
func TestFingerprintOfASummarySplice(t *testing.T) {
	long := strings.Repeat("some long earlier turn text ", 20)
	body := []byte(`{"model":"claude-x","messages":[
		{"role":"user","content":"first"},
		{"role":"assistant","content":"` + long + `"},
		{"role":"user","content":"` + long + `"},
		{"role":"assistant","content":"tail one"},
		{"role":"user","content":"final"}
	]}`)
	res := traceOf(t, "midsum", bschemas.Anthropic, string(body))
	if len(res.Trace.Ops) != 1 || res.Trace.Ops[0].MessageSplice == nil {
		t.Fatalf("ops %+v", res.Trace.Ops)
	}
	o := res.Trace.Ops[0]
	s := o.MessageSplice
	if len(o.RemovedHashes) != s.Removed || len(o.InsertedHashes) != s.Inserted || len(o.RemovedSizes) != s.Removed {
		t.Fatalf("lists %+v for splice %+v", o, s)
	}
	sum := 0
	for i := 0; i < s.Removed; i++ {
		if o.RemovedHashes[i] != itemOf(body, s.At+i) {
			t.Errorf("removed %d: %x, want %x", i, o.RemovedHashes[i], itemOf(body, s.At+i))
		}
		sum += int(o.RemovedSizes[i])
	}
	for i := 0; i < s.Inserted; i++ {
		if o.InsertedHashes[i] != itemOf(res.Body, s.At+i) {
			t.Errorf("inserted %d: %x, want %x", i, o.InsertedHashes[i], itemOf(res.Body, s.At+i))
		}
	}
	if sum != o.SizeBefore.Bytes {
		t.Errorf("removed sizes add up to %d, SizeBefore is %d", sum, o.SizeBefore.Bytes)
	}
	// The same ops, with the real library: the splice ends when the next request does not forward the summary.
	ts := accountant.NewTrackers()
	libraryResultOn(ts, "r1", body, res.Body, res.Trace.Ops)
	next := append([]byte(nil), body...)
	next = []byte(strings.Replace(string(next), `"final"}`, `"final"},{"role":"assistant","content":"more"}`, 1))
	r := libraryResultOn(ts, "r2", next, next, nil)
	for _, c := range r.Checks {
		if c.Check == "sum" {
			t.Errorf("a stopped summary fails the sum check: %+v", c)
		}
	}
	if r.ActiveOps != 0 {
		t.Errorf("a stopped summary stays active: %d", r.ActiveOps)
	}
}

// A summary after an earlier operation on a removed message sends the message as the summary READ it.
func TestSummaryAfterSearchfoldSendsWhatItRead(t *testing.T) {
	body := summSearchfoldBody(t)
	mk := func(order string) *apply.Result {
		cfg := pipe(t, "pipeline: ["+order+"]\ncomponents:\n  cache_aware_summarizer:\n"+
			"    keep_last_turns: 2\n    min_tokens: 1\n"+
			"    trigger:\n      min_messages: 1\n      min_request_tokens: 1\n      min_request_frac: 0\n")
		p, err := cfg.Build(nil)
		if err != nil {
			t.Fatal(err)
		}
		st := store.NewMemory(store.Options{})
		model := &recordingModel{reply: "<summary>SUMMARY-MARKER of the early turns</summary>"}
		run := func() apply.Result {
			return apply.BodyOpts(context.Background(), p, st, apply.Opts{Provider: bschemas.Anthropic, Body: body, Models: components.ModelSpec{Incoming: model}})
		}
		run()
		offload.WaitForAllSummariesForTest(5 * time.Second)
		r := run()
		return &r
	}
	res := mk("searchfold, cache_aware_summarizer")
	ref := mk("searchfold")
	var sp *accountant.Operation
	for i := range res.Trace.Ops {
		if res.Trace.Ops[i].MessageSplice != nil {
			sp = &res.Trace.Ops[i]
		}
	}
	if sp == nil || !strings.Contains(string(res.Body), "SUMMARY-MARKER") {
		t.Fatalf("no summary: ops %+v", res.Trace.Ops)
	}
	s := sp.MessageSplice
	if len(sp.RemovedHashes) != s.Removed || len(sp.RemovedSizes) != s.Removed {
		t.Fatalf("no lists: %+v", sp)
	}
	differs := 0
	for i := 0; i < s.Removed; i++ {
		if sp.RemovedHashes[i] != itemOf(ref.Body, s.At+i) {
			t.Errorf("removed %d: %x, searchfold alone gives %x", i, sp.RemovedHashes[i], itemOf(ref.Body, s.At+i))
		}
		if sp.RemovedHashes[i] != itemOf(body, s.At+i) {
			differs++
		}
		if int(sp.RemovedSizes[i]) != len(gjson.GetBytes(ref.Body, "messages").Array()[s.At+i].Raw) {
			t.Errorf("removed %d: size %d", i, sp.RemovedSizes[i])
		}
	}
	if differs == 0 {
		t.Fatal("precondition: searchfold changed no removed message")
	}
	r := libraryResult(body, res.Body, res.Trace.Ops)
	for _, c := range r.Checks {
		t.Errorf("check %s failed: %s", c.Check, c.Detail)
	}
}

// One component changes 2 tool results of one message: the 2 ops are a chain. The first AfterHash is the second
// BeforeHash, the first BeforeHash is the client's message and the last AfterHash is the forwarded one.
func TestFingerprintOfAChainOfTwoSlots(t *testing.T) {
	long := strings.Repeat("a long original tool output line that the component will rewrite\\n", 8)
	body := []byte(`{"model":"claude-x","messages":[
		{"role":"user","content":"go"},
		{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"R","input":{}},{"type":"tool_use","id":"b","name":"R","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"` + long + `"},{"type":"tool_result","tool_use_id":"b","content":"` + long + `x"}]}
	]}`)
	res := traceOf(t, "attr1", bschemas.Anthropic, string(body))
	if len(res.Trace.Ops) != 2 {
		t.Fatalf("ops %+v", res.Trace.Ops)
	}
	a, b := res.Trace.Ops[0], res.Trace.Ops[1]
	if a.BeforeHash != itemOf(body, 2) || b.AfterHash != itemOf(res.Body, 2) || a.AfterHash != b.BeforeHash || a.AfterHash == 0 || a.BeforeHash == a.AfterHash {
		t.Errorf("chain %x -> %x, %x -> %x (client %x, forwarded %x)", a.BeforeHash, a.AfterHash, b.BeforeHash, b.AfterHash, itemOf(body, 2), itemOf(res.Body, 2))
	}
}

// midSummarizer2 is a second count-changing component, for a pipeline with two of them.
type midSummarizer2 struct{ midSummarizer }

func (midSummarizer2) Name() string { return "midsum2" }

func init() {
	components.Register("midsum2", func([]byte) (components.Component, error) { return midSummarizer2{}, nil })
}

// Two count-changing components: the first splice's lists are the first component's, correct or absent. The second
// component reads the input after the first splice, and its data must never reach the first splice's lists.
func TestTwoCountChangingComponentsNeverCorruptTheFirstSplicesLists(t *testing.T) {
	var msgs []string
	for i := 0; i < 7; i++ {
		role := []string{"user", "assistant"}[i%2]
		msgs = append(msgs, `{"role":"`+role+`","content":"`+strings.Repeat("m"+string(rune('a'+i))+" ", 30)+`"}`)
	}
	body := []byte(`{"model":"claude-x","messages":[` + strings.Join(msgs, ",") + `]}`)
	res := traceOf(t, "midsum, midsum2", bschemas.Anthropic, string(body))
	for _, o := range res.Trace.Ops {
		s := o.MessageSplice
		if s == nil || o.RemovedHashes == nil {
			continue
		}
		for i := 0; i < s.Removed; i++ {
			if o.RemovedHashes[i] != itemOf(body, s.At+i) {
				t.Errorf("removed %d: %x is not the client's message %x", i, o.RemovedHashes[i], itemOf(body, s.At+i))
			}
		}
	}
	t.Logf("ops %d, dropped %d", len(res.Trace.Ops), res.Trace.OpsDropped)
}

// The counters move as the lists and the chains go out.
func TestFingerprintStatsCount(t *testing.T) {
	s := &accwire.FingerprintStats
	l0, c0 := s.SpliceListed.Load(), s.ChainHashed.Load()
	body := []byte(`{"model":"claude-x","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"` + strings.Repeat("b ", 40) +
		`"},{"role":"user","content":"` + strings.Repeat("c ", 40) + `"},{"role":"assistant","content":"d"},{"role":"user","content":"e"}]}`)
	traceOf(t, "midsum", bschemas.Anthropic, string(body))
	if s.SpliceListed.Load() != l0+1 {
		t.Errorf("SpliceListed moved by %d, want 1", s.SpliceListed.Load()-l0)
	}
	TestFingerprintOfAChainOfTwoSlots(t)
	if s.ChainHashed.Load() != c0+1 {
		t.Errorf("ChainHashed moved by %d, want 1", s.ChainHashed.Load()-c0)
	}
}
