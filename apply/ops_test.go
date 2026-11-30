package apply

import (
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/components"
)

func TestOpsFromRun_MapsToWirePositionAndSkipsRevertedAndSkipped(t *testing.T) {
	rr := components.RunReport{Components: []components.Report{
		{Component: "mask", Changes: []components.Change{{Idx: 1, BytesBefore: 4000, BytesAfter: 100, Hash: "aa11"}}},
		{Component: "dedup", Reverted: true, Changes: []components.Change{{Idx: 0, BytesBefore: 9, BytesAfter: 1, Hash: "bb22"}}},
		{Component: "toon", Skipped: true},
	}}
	ops, dropped := OpsFromRun(rr, []int{0, 3}, true)
	if dropped != 0 || len(ops) != 1 {
		t.Fatalf("ops = %+v dropped = %d", ops, dropped)
	}
	o := ops[0]
	if o.Kind != accountant.KindRewrite || o.Operator != "context-guru.mask" || o.ChangeID != "cg:mask:1:aa11" {
		t.Fatalf("op = %+v", o)
	}
	if o.At != (accountant.Position{Section: accountant.SectionMessages, Index: 3}) {
		t.Fatalf("At = %+v, want messages[3] (wire index, not req.Input index)", o.At)
	}
	if o.SizeBefore.Bytes != 4000 || o.SizeAfter.Bytes != 100 || o.DryRun {
		t.Fatalf("sizes/dryrun = %+v", o)
	}
}

func TestOpsFromRun_DryRunWhenNotApplied(t *testing.T) {
	rr := components.RunReport{Components: []components.Report{
		{Component: "mask", Changes: []components.Change{{Idx: 0, BytesBefore: 10, BytesAfter: 1, Hash: "cc"}}},
	}}
	ops, _ := OpsFromRun(rr, []int{0}, false)
	if len(ops) != 1 || !ops[0].DryRun {
		t.Fatalf("a run that was not applied must be DryRun: %+v", ops)
	}
}

func TestOpsFromRun_ObserveReportIsDryRunEvenWhenApplied(t *testing.T) {
	rr := components.RunReport{Components: []components.Report{
		{Component: "mask", Mode: components.ModeObserve, Changes: []components.Change{{Idx: 0, BytesBefore: 10, BytesAfter: 1, Hash: "cc"}}},
	}}
	ops, _ := OpsFromRun(rr, []int{0}, true)
	if len(ops) != 1 || !ops[0].DryRun {
		t.Fatalf("an observe-mode report must be DryRun: %+v", ops)
	}
}

func TestOpsFromRun_NilWireDropsEverything(t *testing.T) {
	rr := components.RunReport{Components: []components.Report{
		{Component: "mask", Changes: []components.Change{{Idx: 0, BytesBefore: 10, BytesAfter: 1, Hash: "cc"}}},
	}}
	ops, dropped := OpsFromRun(rr, nil, true)
	if len(ops) != 0 || dropped != 1 {
		t.Fatalf("ops = %+v dropped = %d", ops, dropped)
	}
}

func TestOpsFromRun_CountChangedRule(t *testing.T) {
	ch := func(h string) []components.Change {
		return []components.Change{{Idx: 0, BytesBefore: 10, BytesAfter: 1, Hash: h}}
	}
	sum := func() components.Report {
		return components.Report{Component: "sum", CountChanged: true, Changes: []components.Change{
			{Idx: 1, BytesBefore: 8, BytesAfter: 1, Hash: "ss", Splice: &components.Splice{At: 1, Removed: 2, Inserted: 1}}}}
	}
	mid := components.RunReport{Components: []components.Report{
		{Component: "a", Changes: ch("1")}, sum(), {Component: "b", Changes: ch("2")},
	}}
	ops, dropped := OpsFromRun(mid, []int{0, 1, 2, 3}, true)
	// "b" runs after the splice: its change is placed on the survivor it names (slot 0, wire 0), in the
	// forwarded space, so nothing is dropped.
	if len(ops) != 3 || ops[0].ChangeID != "cg:a:0:1" || ops[1].MessageSplice == nil || ops[2].ChangeID != "cg:b:0:2" || ops[2].At.Index != 0 || dropped != 0 {
		t.Fatalf("CountChanged in the middle: ops = %+v dropped = %d", ops, dropped)
	}
	last := components.RunReport{Components: []components.Report{{Component: "a", Changes: ch("1")}, sum()}}
	ops, dropped = OpsFromRun(last, []int{0, 1, 2, 3}, true)
	if len(ops) != 2 || dropped != 0 {
		t.Fatalf("CountChanged last: ops = %+v dropped = %d", ops, dropped)
	}
}

func spliceReport(at, removed, inserted int) components.RunReport {
	return components.RunReport{Components: []components.Report{{Component: "sum", CountChanged: true,
		Changes: []components.Change{{Idx: at, BytesBefore: 8, BytesAfter: 2, Hash: "ss",
			Splice: &components.Splice{At: at, Removed: removed, Inserted: inserted}}}}}}
}

func TestOpsFromRun_SpliceMapsToWire(t *testing.T) {
	// slots 1 and 2 are one wire message (1); slot 0 is wire 0, slot 3 is wire 2. Dense.
	wire := []int{0, 1, 1, 2}
	ops, dropped := OpsFromRun(spliceReport(1, 2, 1), wire, true)
	if dropped != 0 || len(ops) != 1 {
		t.Fatalf("ops = %+v dropped = %d", ops, dropped)
	}
	o := ops[0]
	if *o.MessageSplice != (accountant.MessageSplice{At: 1, Removed: 1, Inserted: 1}) || o.At.Index != 1 ||
		o.SizeBefore.Bytes != 8 || o.SizeAfter.Bytes != 2 || o.ChangeID != "cg:sum:1:ss" {
		t.Fatalf("op = %+v splice %+v", o, o.MessageSplice)
	}
}

func TestOpsFromRun_SpliceAtZero(t *testing.T) {
	ops, dropped := OpsFromRun(spliceReport(0, 1, 0), []int{0, 1, 2}, true)
	if dropped != 0 || len(ops) != 1 || *ops[0].MessageSplice != (accountant.MessageSplice{At: 0, Removed: 1, Inserted: 0}) {
		t.Fatalf("ops = %+v dropped = %d", ops, dropped)
	}
}

func TestOpsFromRun_SpliceAppendedAtTheEnd(t *testing.T) {
	// the last wire message (5) spans two slots: one past it is 6, not len(wire) = 3.
	ops, dropped := OpsFromRun(spliceReport(3, 0, 1), []int{0, 5, 5}[:3], true)
	if dropped != 0 || len(ops) != 1 || *ops[0].MessageSplice != (accountant.MessageSplice{At: 6, Removed: 0, Inserted: 1}) {
		t.Fatalf("ops = %+v dropped = %d", ops, dropped)
	}
	if ops[0].At.Index != 6 {
		t.Fatalf("At = %+v", ops[0].At)
	}
}

func TestOpsFromRun_SplicePartOfASharedWireMessageIsDropped(t *testing.T) {
	wire := []int{0, 1, 1, 2}
	for _, c := range []struct{ at, rm, in int }{{1, 1, 1}, {2, 1, 0}, {2, 0, 1}, {0, 2, 1}} {
		ops, dropped := OpsFromRun(spliceReport(c.at, c.rm, c.in), wire, true)
		if len(ops) != 0 || dropped != 1 {
			t.Fatalf("splice %+v: ops = %+v dropped = %d, want dropped", c, ops, dropped)
		}
	}
}

// A change after a splice indexes the req.Input the splice left. A survivor goes back to the wire message
// it came from, in the forwarded space (the library undoes the splices before an operation).
func TestOpsFromRun_ChangeAfterASpliceIsPlacedOnTheSurvivor(t *testing.T) {
	// wire 0..4, one slot each. The splice replaces slots 1..2 with one: slot 3 is now slot 2, slot 4 slot 3.
	wire := []int{0, 1, 2, 3, 4}
	for _, c := range []struct{ idx, want int }{{0, 0}, {2, 2}, {3, 3}} {
		rr := spliceReport(1, 2, 1)
		rr.Components = append(rr.Components, components.Report{Component: "mask",
			Changes: []components.Change{{Idx: c.idx, BytesBefore: 5, BytesAfter: 1, Hash: "m"}}})
		ops, dropped := OpsFromRun(rr, wire, true)
		if len(ops) != 2 || dropped != 0 || ops[1].At.Index != c.want {
			t.Fatalf("idx %d: ops = %+v dropped = %d, want At %d", c.idx, ops, dropped, c.want)
		}
	}
}

// A change on the inserted message itself stays dropped: the splice's own sizes already hold it.
func TestOpsFromRun_ChangeOnTheInsertedMessageStaysDropped(t *testing.T) {
	rr := spliceReport(1, 2, 1)
	rr.Components = append(rr.Components, components.Report{Component: "mask",
		Changes: []components.Change{{Idx: 1, BytesBefore: 5, BytesAfter: 1, Hash: "m"}}})
	ops, dropped := OpsFromRun(rr, []int{0, 1, 2, 3, 4}, true)
	if len(ops) != 1 || ops[0].MessageSplice == nil || dropped != 1 {
		t.Fatalf("ops = %+v dropped = %d", ops, dropped)
	}
}

func TestOpsFromRun_SecondSpliceIsDropped(t *testing.T) {
	rr := spliceReport(1, 1, 1)
	rr.Components = append(rr.Components, spliceReport(0, 1, 0).Components...)
	ops, dropped := OpsFromRun(rr, []int{0, 1, 2}, true)
	if len(ops) != 1 || dropped != 1 {
		t.Fatalf("ops = %+v dropped = %d", ops, dropped)
	}
}

// wire {0,3,3,4} means wire messages 1 and 2 were unparseable and have no slot.
func TestOpsFromRun_SpliceAcrossAWireHoleIsDropped(t *testing.T) {
	wire := []int{0, 3, 3, 4}
	for _, c := range []struct{ at, rm, in int }{{1, 2, 1}, {0, 1, 1}, {0, 1, 0}, {1, 0, 1}} {
		ops, dropped := OpsFromRun(spliceReport(c.at, c.rm, c.in), wire, true)
		if len(ops) != 0 || dropped != 1 {
			t.Fatalf("splice %+v: ops = %+v dropped = %d, want dropped", c, ops, dropped)
		}
	}
}

func TestOpsFromRun_SpliceBeforeAWireHoleIsKept(t *testing.T) {
	wire := []int{0, 1, 2, 5, 6}
	ops, dropped := OpsFromRun(spliceReport(0, 2, 1), wire, true)
	// end=2: pair (wire[1], wire[2]) = (1,2) is dense, so it is kept.
	if dropped != 0 || len(ops) != 1 || *ops[0].MessageSplice != (accountant.MessageSplice{At: 0, Removed: 2, Inserted: 1}) {
		t.Fatalf("ops = %+v dropped = %d", ops, dropped)
	}
	// ending at slot 3 touches the pair (2,5): dropped.
	ops, dropped = OpsFromRun(spliceReport(1, 2, 1), wire, true)
	if len(ops) != 0 || dropped != 1 {
		t.Fatalf("ops = %+v dropped = %d, want dropped", ops, dropped)
	}
}

// shiftingSplice is what keeps the equal-count writeback from sizing a message with the wrong
// index: it is true only for a splice that inserts a different count than it removed.
func TestShiftingSplice(t *testing.T) {
	sp := func(removed, inserted int) accountant.Operation {
		return accountant.Operation{MessageSplice: &accountant.MessageSplice{At: 1, Removed: removed, Inserted: inserted}}
	}
	for _, tc := range []struct {
		name string
		ops  []accountant.Operation
		want bool
	}{
		{"no operations", nil, false},
		{"a rewrite", []accountant.Operation{{}}, false},
		{"a splice that keeps the count", []accountant.Operation{sp(2, 2)}, false},
		{"a splice that removes more", []accountant.Operation{{}, sp(3, 1)}, true},
		{"a splice that inserts more", []accountant.Operation{sp(1, 2)}, true},
	} {
		if got := shiftingSplice(tc.ops); got != tc.want {
			t.Errorf("%s: shiftingSplice = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// After a second splice (dropped), a later change cannot be placed either: the indexes are in a space the
// code does not track. It stays dropped, even though the first splice's map would give it a position.
func TestOpsFromRun_ChangeAfterASecondSpliceStaysDropped(t *testing.T) {
	rr := spliceReport(1, 1, 1)
	rr.Components = append(rr.Components, spliceReport(0, 1, 0).Components...)
	rr.Components = append(rr.Components, components.Report{Component: "mask",
		Changes: []components.Change{{Idx: 2, BytesBefore: 5, BytesAfter: 1, Hash: "m"}}})
	ops, dropped := OpsFromRun(rr, []int{0, 1, 2, 3}, true)
	if len(ops) != 1 || ops[0].MessageSplice == nil || dropped != 2 {
		t.Fatalf("ops = %+v dropped = %d, want the first splice only and 2 dropped", ops, dropped)
	}
}

// The ChangeID of a change after a splice names the slot of the body the client sent, so the same
// message has the same ChangeID on the request that asked for the summary (no splice) and on a replay.
func TestOpsFromRun_ChangeIDAfterASpliceIsThePreSpliceSlot(t *testing.T) {
	ch := components.Change{Idx: 3, BytesBefore: 5, BytesAfter: 1, Hash: "m"}
	ask := components.RunReport{Components: []components.Report{{Component: "mask", Changes: []components.Change{
		{Idx: 4, BytesBefore: 5, BytesAfter: 1, Hash: "m"}}}}}
	askOps, _ := OpsFromRun(ask, []int{0, 1, 2, 3, 4}, true)
	rr := spliceReport(1, 2, 1) // slots 1..2 become one: client slot 4 is slot 3 now
	rr.Components = append(rr.Components, components.Report{Component: "mask", Changes: []components.Change{ch}})
	ops, dropped := OpsFromRun(rr, []int{0, 1, 2, 3, 4}, true)
	if dropped != 0 || len(ops) != 2 || len(askOps) != 1 || ops[1].ChangeID != askOps[0].ChangeID {
		t.Fatalf("ask %+v, replay %+v dropped %d: want equal ChangeIDs", askOps, ops, dropped)
	}
}
