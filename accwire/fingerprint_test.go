package accwire

import (
	"testing"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/accountant"
	hostwire "github.com/rossoctl/accountant/host/wire"
)

// ItemHash of a wire element is PosHash.Item of the Body that Parse builds, also for an element that carries cache marks.
func TestItemHashEqualsTheBodyItem(t *testing.T) {
	body := []byte(`{"tools":[{"name":"a","description":"d","cache_control":{"type":"ephemeral","ttl":"1h"}},{"name":"b"}],` +
		`"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":"plain"},` +
		`{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}],"cache_control":{"type":"ephemeral"}},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"y","cache_control":{"type":"ephemeral"}}]}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":{"cache_control":"data"}}]}]}`)
	b := For(body).Body(body)
	var els []gjson.Result
	for _, sec := range []string{"tools", "system", "messages"} {
		els = append(els, gjson.GetBytes(body, sec).Array()...)
	}
	if len(els) != len(b.Pos) {
		t.Fatalf("%d elements, %d positions", len(els), len(b.Pos))
	}
	for i, el := range els {
		if got := ItemHash([]byte(el.Raw)); got != b.Pos[i].Item || got == 0 {
			t.Errorf("element %d: %x, want %x\n%s", i, got, b.Pos[i].Item, el.Raw)
		}
	}
	// A mark changes no hash: the same element with and without it.
	if ItemHash([]byte(els[4].Raw)) != ItemHash([]byte(`{"role":"user","content":[{"type":"text","text":"x"}]}`)) {
		t.Error("a cache mark is in the hash")
	}
}

func TestEnvelopeOpsCarryTheFingerprint(t *testing.T) {
	const msgs = `"messages":[{"role":"user","content":"hi"}]`
	cl := []byte(`{"tools":[{"name":"m","description":"x","input_schema":{"$schema":"s"},"cache_control":{"type":"ephemeral"}},{"name":"gone"}],` +
		`"system":[{"type":"text","text":"head","cache_control":{"type":"ephemeral"}},{"type":"text","text":"edited"}],` + msgs + `}`)
	fw := []byte(`{"tools":[{"name":"m","description":"x","cache_control":{"type":"ephemeral","ttl":"1h"}},{"name":"gone"}],` +
		`"system":[{"type":"text","text":"head","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"text","text":"edited more"}],` + msgs + `}`)
	cb, fb := For(cl).Body(cl), For(fw).Body(fw)
	ops := For(cl).(kind).envelopeOps(cl, fw)
	if len(ops) < 4 {
		t.Fatalf("ops %+v", ops)
	}
	at := func(b accountant.Body, p accountant.Position) uint64 {
		start := map[accountant.Section]int{accountant.SectionTools: 0, accountant.SectionSystem: 1, accountant.SectionMessages: 2}[p.Section]
		return b.Pos[b.Start[start]+p.Index].Item
	}
	var relabels, rewrites int
	for _, o := range ops {
		switch o.Operator {
		case Operator(OpHeadTTL):
			relabels++
			if o.SetsTTL != "1h" || o.BeforeHash == 0 || o.BeforeHash != o.AfterHash || o.AfterHash != at(fb, o.At) {
				t.Errorf("relabel %s: %+v", o.ChangeID, o)
			}
		case Operator("toolschema"), Operator("toolfilter"):
			if o.Spans != nil || o.SizeAfter.Bytes == 0 {
				continue // a removal: no hashes
			}
			rewrites++
			if o.SetsTTL != "" || o.BeforeHash != at(cb, o.At) || o.AfterHash != at(fb, o.At) || o.BeforeHash == o.AfterHash {
				t.Errorf("rewrite %s: %+v (want %x %x)", o.ChangeID, o, at(cb, o.At), at(fb, o.At))
			}
		}
	}
	if relabels == 0 || rewrites == 0 {
		t.Errorf("relabels %d, rewrites %d: %+v", relabels, rewrites, ops)
	}
}

func TestMessageOpsCarryTheFingerprint(t *testing.T) {
	before := []byte(`{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}]}`)
	ins := []byte(`{"messages":[{"role":"user","content":"a"},{"role":"system","content":"LIST"},{"role":"assistant","content":"b"}]}`)
	ops := For(before).MessageOps("tooldefer", before, ins)
	if len(ops) != 1 || ops[0].MessageSplice == nil {
		t.Fatalf("ops %+v", ops)
	}
	fb := For(ins).Body(ins)
	if o := ops[0]; len(o.InsertedHashes) != 1 || o.InsertedHashes[0] != fb.Pos[fb.Start[2]+1].Item || o.RemovedHashes != nil {
		t.Errorf("insertion %+v", o)
	}
	rew := []byte(`{"messages":[{"role":"user","content":"a, more"},{"role":"assistant","content":"b"}]}`)
	ops = For(before).MessageOps("toolfilter", before, rew)
	cb, rb := For(before).Body(before), For(rew).Body(rew)
	if len(ops) != 1 || ops[0].BeforeHash != cb.Pos[cb.Start[2]].Item || ops[0].AfterHash != rb.Pos[rb.Start[2]].Item {
		t.Errorf("rewrite %+v", ops)
	}
}

func TestSpliceListsAllOrNothing(t *testing.T) {
	good := func() accountant.Operation {
		o := accountant.Operation{SizeBefore: accountant.Size{Bytes: 5}, MessageSplice: &accountant.MessageSplice{At: 1, Removed: 1, Inserted: 1}}
		o.InsertedHashes, o.RemovedHashes, o.RemovedSizes = []uint64{7}, []uint64{8}, []int32{5}
		return o
	}
	bare := accountant.Operation{MessageSplice: &accountant.MessageSplice{At: 2, Removed: 0, Inserted: 1}}
	ops := []accountant.Operation{good(), good()}
	if !SpliceListsAllOrNothing(ops) || ops[0].InsertedHashes == nil {
		t.Error("whole lists were changed")
	}
	ops = []accountant.Operation{good(), bare, {Kind: accountant.KindRewrite}}
	if SpliceListsAllOrNothing(ops) {
		t.Error("a splice without lists was accepted")
	}
	if ops[0].InsertedHashes != nil || ops[0].RemovedHashes != nil || ops[0].RemovedSizes != nil {
		t.Errorf("a partial set stays: %+v", ops[0])
	}
	// A DryRun splice has no lists and does not count.
	dry := bare
	dry.DryRun = true
	ops = []accountant.Operation{good(), dry}
	if !SpliceListsAllOrNothing(ops) || ops[0].InsertedHashes == nil {
		t.Error("a DryRun splice turned the lists off")
	}
	// A wrong sum is not well-formed.
	wrong := good()
	wrong.RemovedSizes = []int32{4}
	ops = []accountant.Operation{good(), wrong}
	if SpliceListsAllOrNothing(ops) || ops[0].InsertedHashes != nil {
		t.Error("a wrong sum was accepted")
	}
}

func init() { SetFingerprints(true) }

// The hash of an op and the hash of the body come from one stripper: the proxy's parse, the accountant's own Parse
// and ItemHashOf / MessageHashOf agree, for each kind of mark.
func TestItemHashOfEqualsBothParses(t *testing.T) {
	body := []byte(`{"tools":[{"name":"a","cache_control":{"type":"ephemeral"}},{"name":"b","cachePoint":{"type":"default"}}],` +
		`"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"text","text":"t","cachePoint":{"type":"default"}}],` +
		`"messages":[{"role":"user","content":"plain"},` +
		`{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}],"cache_control":{"type":"ephemeral"}},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"y","cache_control":{"type":"ephemeral"}}]}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"z"},{"cachePoint":{"type":"default"}}]}]}`)
	mine := For(body).Body(body)
	theirs, _, err := hostwire.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(mine.Pos) != len(theirs.Pos) {
		t.Fatalf("%d vs %d positions", len(mine.Pos), len(theirs.Pos))
	}
	i := 0
	for si, sec := range []string{"tools", "system", "messages"} {
		for _, el := range gjson.GetBytes(body, sec).Array() {
			var got uint64
			if si == 2 {
				got = MessageHashOf(body, el)
			} else {
				got = ItemHashOf(body, el)
			}
			if got != mine.Pos[i].Item || got != theirs.Pos[i].Item || got == 0 {
				t.Errorf("%s %d: ItemHashOf %x, proxy parse %x, accountant Parse %x\n%s", sec, i, got, mine.Pos[i].Item, theirs.Pos[i].Item, el.Raw)
			}
			i++
		}
	}
}

func TestFingerprintsOffSetNothing(t *testing.T) {
	SetFingerprints(false)
	defer SetFingerprints(true)
	op := accountant.Operation{MessageSplice: &accountant.MessageSplice{At: 0, Removed: 0, Inserted: 1}}
	SetFingerprint(&op, []byte(`{"a":1}`), []byte(`{"a":2}`))
	SetRelabel(&op, "1h", []byte(`{"a":1}`), []byte(`{"a":1}`))
	SetSpliceLists(&op, nil, [][]byte{[]byte(`{"a":1}`)})
	if op.BeforeHash != 0 || op.SetsTTL != "" || op.InsertedHashes != nil {
		t.Errorf("fields set while off: %+v", op)
	}
	if FingerprintInPlace(op, []byte(`{"a":1}`), []byte(`{"a":2}`)).BeforeHash != 0 {
		t.Error("value form sets a field while off")
	}
}

func TestFingerprintValueForms(t *testing.T) {
	op := accountant.Operation{At: accountant.Position{Section: accountant.SectionTools}}
	got := FingerprintInPlace(op, []byte(`{"name":"a","x":1}`), []byte(`{"name":"a"}`))
	if got.BeforeHash == 0 || got.AfterHash == 0 || op.BeforeHash != 0 {
		t.Errorf("in place: %+v (original %+v)", got, op)
	}
	if r := FingerprintInPlace(op, []byte(`{"name":"a"}`), nil); r.BeforeHash != 0 || r.AfterHash != 0 {
		t.Errorf("a removal carries hashes: %+v", r)
	}
	if r := FingerprintRelabel(op, "5m", []byte(`{"name":"a"}`), []byte(`{"name":"a"}`)); r.SetsTTL != "5m" || r.BeforeHash != r.AfterHash {
		t.Errorf("relabel: %+v", r)
	}
	sp := accountant.Operation{SizeBefore: accountant.Size{Bytes: 3}, MessageSplice: &accountant.MessageSplice{Removed: 1, Inserted: 1}}
	if r := FingerprintSplice(sp, [][]byte{[]byte(`abc`)}, [][]byte{[]byte(`{}`)}); len(r.RemovedHashes) != 1 || r.RemovedSizes[0] != 3 {
		t.Errorf("splice: %+v", r)
	}
	if r := FingerprintSplice(sp, [][]byte{[]byte(`ab`)}, [][]byte{[]byte(`{}`)}); r.RemovedHashes != nil {
		t.Errorf("a wrong sum was sent: %+v", r)
	}
}
