package apply

import (
	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/schema"
	"strconv"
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

// A second count-changing component calls the hook again, with indexes in the space after the first splice. The hook
// keeps the first call only: the first splice's lists come from it, and the second call's data is misaligned.
func TestSpliceReadHookKeepsOnlyTheFirstCall(t *testing.T) {
	raw := func(s string) string { return `{"role":"user","content":"` + s + `"}` }
	msgs := gjson.ParseBytes([]byte(`[` + raw("a") + `,` + raw("bb") + `,` + raw("ccc") + `,` + raw("dddd") + `]`)).Array()
	slots := make([]slot, len(msgs))
	for i := range msgs {
		slots[i] = slot{kind: wholeMessage, path: "messages." + strconv.Itoa(i), raw: msgs[i].Raw, pre: []byte(msgs[i].Raw)}
	}
	chat := func(s string) bschemas.ChatMessage {
		m := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleUser}
		schema.SetMessageText(&m, s)
		return m
	}
	x := &fpExtra{}
	hook := spliceReadHook(msgs, slots, x)
	hook(1, []bschemas.ChatMessage{chat("bb2"), chat("ccc")})
	first := string(x.spliceRead[1])
	if first == "" {
		t.Fatalf("the first call rebuilt nothing: %v", x.spliceRead)
	}
	// The second component read the post-splice input: its index 1 is not the client's slot 1.
	hook(1, []bschemas.ChatMessage{chat("zzzz")})
	if got := string(x.spliceRead[1]); got != first || len(x.spliceRead) != 2 {
		t.Errorf("the second call changed the first splice's bytes: %q, want %q (map %v)", got, first, x.spliceRead)
	}
}
