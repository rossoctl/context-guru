package accrec

import (
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
)

func TestAppliedCallsMapsTheSpliceOpToTheCall(t *testing.T) {
	rr := components.RunReport{Components: []components.Report{
		{Component: "cache_aware_summarizer", CountChanged: true, AppliedCall: "call:r1:cache_aware_summarizer:x-1",
			Changes: []components.Change{{Idx: 2, BytesBefore: 900, BytesAfter: 100, Hash: "h", Splice: &components.Splice{At: 2, Removed: 3, Inserted: 1}}}},
		{Component: "summarize", Skipped: true, AppliedCall: "skipped",
			Changes: []components.Change{{Idx: 2, Hash: "h", Splice: &components.Splice{At: 2, Removed: 1, Inserted: 1}}}},
	}}
	ops, _ := apply.OpsFromRun(rr, []int{0, 1, 2, 3, 4, 5}, true)
	if len(ops) != 1 || ops[0].MessageSplice == nil {
		t.Fatalf("ops = %+v, want the one splice", ops)
	}
	if got := AppliedCalls(rr, ops); got != nil {
		t.Errorf("an op with no ID gives %v, want nil", got)
	}
	ops[0].ID = "op-1"
	got := AppliedCalls(rr, ops)
	if len(got) != 1 || got["op-1"] != "call:r1:cache_aware_summarizer:x-1" {
		t.Errorf("AppliedCalls = %v", got)
	}
	ops[0].DryRun = true
	if got := AppliedCalls(rr, ops); got != nil {
		t.Errorf("a dry run gives %v, want nil", got)
	}
	spend := []accountant.Operation{{ID: "op-1", Kind: accountant.KindSpend, ChangeID: ops[0].ChangeID}}
	if got := AppliedCalls(rr, spend); got != nil {
		t.Errorf("a spend gives %v, want nil", got)
	}
	if got := AppliedCalls(components.RunReport{}, ops); got != nil {
		t.Errorf("no report gives %v", got)
	}
}

func TestNameAppliedOpsGivesAnIDOnlyToTheRewriteThatAppliedACall(t *testing.T) {
	rr := components.RunReport{Components: []components.Report{
		{Component: "cache_aware_summarizer", CountChanged: true, AppliedCall: "call:r1:cache_aware_summarizer:x-1",
			Changes: []components.Change{{Idx: 2, BytesBefore: 900, BytesAfter: 100, Hash: "h", Splice: &components.Splice{At: 2, Removed: 3, Inserted: 1}}}},
	}}
	ops, _ := apply.OpsFromRun(rr, []int{0, 1, 2, 3, 4, 5}, true)
	other := accountant.Operation{Kind: accountant.KindRewrite, ChangeID: "other"}
	in := append(append([]accountant.Operation(nil), ops...), other)
	named, applied := NameAppliedOps(&rr, in)
	if len(applied) != 1 {
		t.Fatalf("applied = %v, want one", applied)
	}
	id := AppliedCallPrefix + ops[0].ChangeID
	if applied[id] != "call:r1:cache_aware_summarizer:x-1" || named[0].ID != id || named[1].ID != "" {
		t.Errorf("named ids = %q/%q, applied = %v", named[0].ID, named[1].ID, applied)
	}
	if in[0].ID != "" {
		t.Error("the input ops changed; want a copy")
	}
	// No call applied: the same slice, no facts.
	same, none := NameAppliedOps(&components.RunReport{}, in)
	if none != nil || &same[0] != &in[0] {
		t.Errorf("no applied call: facts %v, same slice %v", none, &same[0] == &in[0])
	}
	if _, none := NameAppliedOps(nil, in); none != nil {
		t.Errorf("nil run: %v", none)
	}
}
