package apply

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/expand"
)

func itemOfMsg(raw string) uint64 {
	b := accwire.For([]byte(`{"messages":[` + raw + `]}`)).Body([]byte(`{"messages":[` + raw + `]}`))
	return b.Pos[0].Item
}

// The tail mark changes the last message: the op carries its hash before and after.
func TestTailOpCarriesTheFingerprint(t *testing.T) {
	body := tailBody(`{"type":"ephemeral"}`, 5000)
	out, ok := markTail(body)
	if !ok {
		t.Fatal("no tail mark")
	}
	op, ok := tailOp(body, out)
	if !ok {
		t.Fatal("no operation")
	}
	b, a := gjson.GetBytes(body, "messages.1").Raw, gjson.GetBytes(out, "messages.1").Raw
	if op.BeforeHash != itemOfMsg(b) || op.AfterHash != itemOfMsg(a) || op.BeforeHash == 0 {
		t.Errorf("hashes %x %x, want %x %x", op.BeforeHash, op.AfterHash, itemOfMsg(b), itemOfMsg(a))
	}
}

// A relabel to 1h changes only the mark: SetsTTL is 1h, and the two hashes are equal and are the message's.
func TestRelabelOpsCarrySetsTTL(t *testing.T) {
	msg := func(ttl string) string {
		return `{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("x", 50) + `","cache_control":{"type":"ephemeral"` + ttl + `}}]}`
	}
	before := []byte(`{"messages":[` + msg("") + `]}`)
	after := []byte(`{"messages":[` + msg(`,"ttl":"1h"`) + `]}`)
	ops := relabelOps(before, after)
	if len(ops) != 1 {
		t.Fatalf("ops %+v", ops)
	}
	o := ops[0]
	if o.SetsTTL != "1h" || o.BeforeHash == 0 || o.BeforeHash != o.AfterHash || o.BeforeHash != itemOfMsg(msg("")) {
		t.Errorf("op %+v", o)
	}
}

// A restore insertion carries the hash of the copy it inserted. It removes nothing, so it carries no removed lists.
func TestRestoreOpsCarryTheInsertedHash(t *testing.T) {
	msg := func(s string) gjson.Result { return gjson.Parse(`{"role":"user","content":"` + s + `"}`) }
	nb := []gjson.Result{msg("a"), msg("COPY-B"), msg("b")}
	plan := restorePlan{{anchor: expand.Anchor{ID: "B"}}}
	ops, ok := plan.ops([]int{1}, nb, false)
	if !ok || len(ops) != 1 {
		t.Fatalf("ok=%v ops=%+v", ok, ops)
	}
	o := ops[0]
	if len(o.InsertedHashes) != 1 || o.InsertedHashes[0] != itemOfMsg(nb[1].Raw) || o.RemovedHashes != nil || o.RemovedSizes != nil {
		t.Errorf("op %+v", o)
	}
	if !accwire.SpliceListsAllOrNothing(ops) {
		t.Error("the lists were taken off a well-formed splice")
	}
}

// A splice that cannot get lists because an earlier operation changed a message in its removed range: no lists.
func TestSpliceListsLeftOutWhenAnEarlierOpTouchedARemovedMessage(t *testing.T) {
	msgs := []string{`{"role":"user","content":"a"}`, `{"role":"assistant","content":"bb"}`, `{"role":"user","content":"ccc"}`, `{"role":"assistant","content":"dddd"}`}
	in := func(i int) ([]byte, bool) { return []byte(msgs[i]), i < len(msgs) }
	out := func(i int) ([]byte, bool) { return []byte(`{"role":"user","content":"S"}`), i == 1 }
	ops := []accountant.Operation{
		{Kind: accountant.KindRewrite, At: accountant.Position{Section: accountant.SectionMessages, Index: 2}},
		{Kind: accountant.KindRewrite, At: accountant.Position{Section: accountant.SectionMessages, Index: 1},
			SizeBefore:    accountant.Size{Bytes: len(msgs[1]) + len(msgs[2])},
			MessageSplice: &accountant.MessageSplice{At: 1, Removed: 2, Inserted: 1}},
	}
	fingerprintOps(ops, in, out, nil)
	if ops[1].RemovedHashes != nil || ops[1].InsertedHashes != nil {
		t.Errorf("lists on a splice that read a changed message: %+v", ops[1])
	}
	// Without the earlier op the same splice gets its lists.
	ops = ops[1:]
	fingerprintOps(ops, in, out, nil)
	if len(ops[0].RemovedHashes) != 2 || len(ops[0].InsertedHashes) != 1 {
		t.Errorf("no lists: %+v", ops[0])
	}
}

func init() { accwire.SetFingerprints(true) }
