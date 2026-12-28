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
