package apply_test

import (
	"strings"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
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
