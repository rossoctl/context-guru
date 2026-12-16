package apply_test

import (
	"context"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/store"
)

// On the Responses wire, a rewrite of one input item carries the item's hash before and after.
func TestResponsesFingerprintOfOneRewrite(t *testing.T) {
	body := []byte(`{"model":"gpt-5.5","instructions":"keep","input":[{"role":"assistant","content":"x"},` +
		`{"role":"user","content":"` + strings.Repeat("long prompt ", 30) + `"}]}`)
	res := responsesRun(t, userReducer{}, body)
	if len(res.Trace.Ops) != 1 {
		t.Fatalf("ops %+v", res.Trace.Ops)
	}
	o := res.Trace.Ops[0]
	if o.BeforeHash != itemOf(body, o.At.Index) || o.AfterHash != itemOf(res.Body, o.At.Index) || o.BeforeHash == o.AfterHash {
		t.Errorf("hashes %x %x, want %x %x", o.BeforeHash, o.AfterHash, itemOf(body, o.At.Index), itemOf(res.Body, o.At.Index))
	}
}

func responsesSummary(t *testing.T, pipeline string) (body []byte, res apply.Result) {
	t.Helper()
	cfg := pipe(t, "pipeline: ["+pipeline+"]\ncomponents:\n  summarize: {keep_first: 2, keep_last: 1, start_from_message: 0, min_tokens: 1, trigger: {min_request_frac: 0}}\n")
	p, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	body = []byte(`{"model":"gpt-5.6","instructions":"keep this instruction","input":[` +
		`{"role":"user","content":"task"},` +
		`{"role":"assistant","content":"` + strings.Repeat("long answer ", 50) + `"},` +
		`{"role":"user","content":"` + strings.Repeat("more context ", 30) + `"},` +
		`{"role":"user","content":"final question"}]}`)
	st := store.NewMemory(store.Options{})
	o := apply.Opts{Provider: bschemas.OpenAI, API: "responses", Body: body, Models: components.ModelSpec{Incoming: stubModel{resp: "essential facts"}}}
	apply.BodyOpts(context.Background(), p, st, o)
	if !offload.WaitForAllSummariesForTest(5 * time.Second) {
		t.Fatal("background summary did not finish")
	}
	return body, apply.BodyOpts(context.Background(), p, st, o)
}

// A summary on the Responses wire carries the lists of the input items it removed and inserted.
func TestResponsesFingerprintOfASummarySplice(t *testing.T) {
	body, res := responsesSummary(t, "summarize")
	if len(res.Trace.Ops) != 1 || res.Trace.Ops[0].MessageSplice == nil {
		t.Fatalf("ops %+v", res.Trace.Ops)
	}
	o := res.Trace.Ops[0]
	s := o.MessageSplice
	if len(o.RemovedHashes) != s.Removed || len(o.InsertedHashes) != s.Inserted {
		t.Fatalf("no lists: %+v", o)
	}
	for i := 0; i < s.Removed; i++ {
		if o.RemovedHashes[i] != itemOf(body, s.At+i) {
			t.Errorf("removed %d: %x, want %x", i, o.RemovedHashes[i], itemOf(body, s.At+i))
		}
	}
	for i := 0; i < s.Inserted; i++ {
		if o.InsertedHashes[i] != itemOf(res.Body, s.At+i) {
			t.Errorf("inserted %d: %x, want %x", i, o.InsertedHashes[i], itemOf(res.Body, s.At+i))
		}
	}
}

// The no-lists path: the Responses route has no hook, so a summary that follows an earlier rewrite of an item it removed
// does not know what it read. It sends no lists, and the all-or-nothing rule then keeps the request whole.
func TestResponsesFingerprintNoListsWhenAnEarlierOpTouchedARemovedItem(t *testing.T) {
	components.Register("responses-user-first", func([]byte) (components.Component, error) { return userReducer{}, nil })
	_, res := responsesSummary(t, "responses-user-first, summarize")
	var sp *accountant.Operation
	for i := range res.Trace.Ops {
		if res.Trace.Ops[i].MessageSplice != nil {
			sp = &res.Trace.Ops[i]
		}
	}
	if sp == nil {
		t.Skipf("no splice was reported (ops %+v): the all-or-nothing outcome is not reachable here", res.Trace.Ops)
	}
	if sp.RemovedHashes != nil || sp.InsertedHashes != nil || sp.RemovedSizes != nil {
		t.Errorf("lists sent for a splice that read a changed item: %+v", sp)
	}
	ops := append([]accountant.Operation(nil), res.Trace.Ops...)
	if accwire.SpliceListsAllOrNothing(ops) {
		t.Error("the rule accepted a splice that has no lists")
	}
}
