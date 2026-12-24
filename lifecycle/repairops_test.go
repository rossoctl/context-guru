package lifecycle

import (
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/thread"
	"github.com/tidwall/gjson"
)

// The expand repair rewrites a message of the client's own transcript before the pipeline runs. The
// accountant reads the client body, so the repair is an operation, ahead of the pipeline's. Without it,
// the sum check failed by the repair's bytes on every later turn, because the client keeps its error
// and the repair runs again (#1823: 2 bytes, on 37 turns in a row).
func TestPrepareReportsTheExpandRepairAheadOfThePipeline(t *testing.T) {
	const original = "THE ORIGINAL OUTPUT"
	orig := []byte(`{"model":"m","messages":[` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_0","content":"` + original + `"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"` + expand.ToolName + `","input":{"id":"HASH"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"<tool_use_error>Error: No such tool available: ` +
		expand.ToolName + `</tool_use_error>","is_error":true}]}]}`)
	pipeOp := accountant.Operation{Kind: accountant.KindRewrite, Operator: "context-guru.fake",
		At:         accountant.Position{Section: accountant.SectionMessages, Index: 0},
		SizeBefore: accountant.Size{Bytes: 10}, SizeAfter: accountant.Size{Bytes: 4}, ChangeID: "fake"}
	out := Prepare(Pre{
		Wire: schema.WireFor(string(bschemas.Anthropic), ""), Provider: bschemas.Anthropic, Mode: components.ModeSync,
		Pipe: components.NewPipeline(nil, nil), Store: persists(true), Orig: orig,
		RepairExpand: func(b []byte) ([]byte, int) {
			out, restored := expand.RepairToolResults(string(bschemas.Anthropic), b, func(id string) (string, bool) {
				return original, id == "HASH"
			})
			return out, len(restored)
		},
		Apply: func(b []byte, _ func(string) thread.Result) ([]byte, time.Duration, apply.Trace) {
			return b, 0, apply.Trace{Ops: []accountant.Operation{pipeOp}}
		},
	})
	if out.Panic != nil {
		t.Fatal(out.Panic)
	}
	if string(out.PreBody) == string(orig) {
		t.Fatal("the repair changed nothing, so the case under test never ran")
	}
	ops := out.Trace.Ops
	if len(ops) != 2 || ops[1].ChangeID != "fake" {
		t.Fatalf("want the repair, then the pipeline's op: %+v", ops)
	}
	rep := ops[0]
	before := gjson.GetBytes(orig, "messages.2").Raw
	after := gjson.GetBytes(out.PreBody, "messages.2").Raw
	if rep.Operator != accwire.Operator(accwire.OpExpand) || rep.At.Index != 2 ||
		rep.SizeBefore.Bytes != len(before) || rep.SizeAfter.Bytes != len(after) {
		t.Fatalf("repair op = %+v, want messages.2 from %d to %d bytes", rep, len(before), len(after))
	}
}
