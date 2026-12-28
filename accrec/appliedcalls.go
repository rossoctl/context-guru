package accrec

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
)

// AppliedCalls gives events.OpsHostFacts.AppliedCalls of one request: for each rewrite operation of ops that
// applied the result of an earlier model call (a summary from a checkpoint, components.Report.AppliedCall),
// the operation's ID mapped to the call's id. The events module hashes the call id into
// acct.ops[].applied_call, which equals the call.id of that call's accountant.call event (events.md §6.9,
// §6.15).
//
// The join is by ChangeID (apply.AppliedCallsByChange). An operation is skipped when it is not a rewrite, is a
// dry run (it did not reach the body), or has no ID: AppliedCalls is keyed by the operation's ID, and an
// operation with no ID cannot be told from another. nil when no operation applied a call's result.
func AppliedCalls(rr components.RunReport, ops []accountant.Operation) map[string]string {
	byChange := apply.AppliedCallsByChange(rr)
	if len(byChange) == 0 {
		return nil
	}
	var out map[string]string
	for _, op := range ops {
		if op.Kind != accountant.KindRewrite || op.DryRun || op.ID == "" || op.ChangeID == "" {
			continue
		}
		if id, ok := byChange[op.ChangeID]; ok {
			if out == nil {
				out = map[string]string{}
			}
			out[op.ID] = id
		}
	}
	return out
}

// AppliedCallPrefix starts the id that NameAppliedOps gives to a rewrite operation that applied a model call's
// result. The id is this prefix plus the operation's ChangeID.
const AppliedCallPrefix = "cg:applied:"

// NameAppliedOps gives an id to each rewrite operation of ops that applied the result of a model call (see
// AppliedCalls), and returns the new ops with the facts for them. The operations of apply.OpsFromRun have no id,
// and events.OpsHostFacts.AppliedCalls is keyed by the operation's id, so the link cannot be sent without one.
// The id is AppliedCallPrefix plus the ChangeID. A second operation with the same id matches nothing in the
// events module, which is safe: its applied_call stays absent.
//
// ops is not changed: the result is a copy when an operation gets an id, and ops itself when none does. The
// accountant only reports the id (PricedOp.OpID); it does not change a price. applied is nil when no operation
// applied a call's result.
func NameAppliedOps(rr *components.RunReport, ops []accountant.Operation) (named []accountant.Operation, applied map[string]string) {
	if rr == nil {
		return ops, nil
	}
	byChange := apply.AppliedCallsByChange(*rr)
	if len(byChange) == 0 {
		return ops, nil
	}
	named = ops
	copied := false
	for i, op := range ops {
		if op.Kind != accountant.KindRewrite || op.DryRun || op.ID != "" || op.ChangeID == "" {
			continue
		}
		if _, ok := byChange[op.ChangeID]; !ok {
			continue
		}
		if !copied { // first change: copy once
			named, copied = append([]accountant.Operation(nil), ops...), true
		}
		named[i].ID = AppliedCallPrefix + op.ChangeID
	}
	return named, AppliedCalls(*rr, named)
}
