package acadapter_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/acadapter"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/adjudicate"
	"github.com/rossoctl/context-guru/expand"
)

// Owner must name the exact same injector components accwire's own envelope reporter names today.
// The names are not guessed: expand and adjudicate export the tool names, and accwire exports the
// operator components.
func TestOwnerNamesTheInjectors(t *testing.T) {
	o := acadapter.Owner()
	cases := []struct {
		name      string
		wantComp  string
		wantOwned bool
	}{
		{expand.ToolName, accwire.OpExpand, true},
		{adjudicate.ToolName, accwire.OpAdjudicate, true},
		{"get_weather", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := o(c.name)
		if got != c.wantComp || ok != c.wantOwned {
			t.Errorf("Owner()(%q) = (%q, %v), want (%q, %v)", c.name, got, ok, c.wantComp, c.wantOwned)
		}
	}
}

// EnvelopeOps must produce the same operations as accwire.For(client).EnvelopeOps for the cases that
// do not touch a system block. host/wire took the proxy's behavior for the tools section, so that
// section matches byte for byte. The top-level cache_control relabel does NOT match since #1762: see
// TestEnvelopeOpsRootRelabelDiffersFromAccwire. A system-block edit's ChangeID
// differs by design on BOTH its branches: the relabel (headttl:<index>:<hash> vs accwire's bare
// headttl:<hash>) and the in-place rewrite (system-rewritten:<index>:<hash> vs accwire's bare
// system-rewritten:<hash>) -- the same W6.4 fix for two identical system blocks touched both
// branches of systemOps, not only the relabel one. See TestEnvelopeOpsSystemRewriteChangeIDDiffersFromAccwire.
func TestEnvelopeOpsMatchAccwire(t *testing.T) {
	const expandTool = `{"name":"` + expand.ToolName + `","description":"d","input_schema":{"type":"object"}}`
	const adjTool = `{"name":"` + adjudicate.ToolName + `","description":"d","input_schema":{"type":"object"}}`
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	const toolAbig = `{"name":"a","description":"da-rewritten-longer","input_schema":{"type":"object"}}`
	const toolB = `{"name":"b","description":"db","input_schema":{"type":"object"}}`
	const toolRand = `{"name":"random_tool","description":"dr","input_schema":{"type":"object"}}`
	const sys = `"you are a bot"`
	const msgs = `[{"role":"user","content":"hi"}]`

	body := func(tools, cc string) []byte {
		s := `{"tools":[` + tools + `],"system":` + sys + `,"messages":` + msgs
		if cc != "" {
			s += `,"cache_control":` + cc
		}
		return []byte(s + `}`)
	}

	cases := []struct {
		name              string
		client, forwarded []byte
	}{
		{"expand injector added", body(toolA, ""), body(toolA+","+expandTool, "")},
		{"adjudicate injector added", body(toolA, ""), body(toolA+","+adjTool, "")},
		{"non-injector added (toolschema)", body(toolA, ""), body(toolA+","+toolRand, "")},
		{"declaration removed (toolfilter)", body(toolA+","+toolB, ""), body(toolA, "")},
		{"declaration rewritten in place (toolschema)", body(toolA, ""), body(toolAbig, "")},
		{"no change", body(toolA, ""), body(toolA, "")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := accwire.For(c.client).EnvelopeOps(c.client, c.forwarded)
			got := acadapter.EnvelopeOps(c.client, c.forwarded)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("EnvelopeOps mismatch\nadapter: %+v\naccwire: %+v", got, want)
			}
		})
	}
}

// The root cache_control relabel to 1h is a DELIBERATE divergence since #1762. accwire anchors the
// op on the last message element (section messages, size of that element) and fingerprints it.
// The accountant module's host/wire (v0.22.0) still anchors it at {system 0} with the old size.
// The ChangeID is the same on both sides. Follow-up: align host/wire's root relabel with #1762, or
// remove the duplicate envelope code (see rossoctl/accountant#223). Until then, the wiring PR
// must not swap accwire for acadapter without that fix.
func TestEnvelopeOpsRootRelabelDiffersFromAccwire(t *testing.T) {
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	body := func(cc string) []byte {
		return []byte(`{"tools":[` + toolA + `],"system":"you are a bot","messages":[{"role":"user","content":"hi"}],"cache_control":` + cc + `}`)
	}
	client, forwarded := body(`{"type":"ephemeral"}`), body(`{"type":"ephemeral","ttl":"1h"}`)

	want := accwire.For(client).EnvelopeOps(client, forwarded)
	got := acadapter.EnvelopeOps(client, forwarded)
	if len(want) != 1 || len(got) != 1 {
		t.Fatalf("want 1 op on each side, got accwire=%+v acadapter=%+v", want, got)
	}
	if want[0].At.Section != "messages" || want[0].At.Index != 0 {
		t.Errorf("accwire anchor = %+v, want {messages 0} (#1762)", want[0].At)
	}
	if got[0].At.Section != "system" || got[0].At.Index != 0 {
		t.Errorf("host/wire anchor = %+v, want the old {system 0}; if this changed, host/wire caught up: move the case back into TestEnvelopeOpsMatchAccwire", got[0].At)
	}
	// For this body: the system string is 15 bytes, the last message element is 30 bytes.
	if got[0].SizeBefore.Bytes != 15 || got[0].SizeAfter.Bytes != 15 {
		t.Errorf("host/wire size = %d/%d bytes, want the old 15/15", got[0].SizeBefore.Bytes, got[0].SizeAfter.Bytes)
	}
	if want[0].SizeBefore.Bytes != 30 || want[0].SizeAfter.Bytes != 30 {
		t.Errorf("accwire size = %d/%d bytes, want 30/30 (#1762)", want[0].SizeBefore.Bytes, want[0].SizeAfter.Bytes)
	}
	if got[0].ChangeID != want[0].ChangeID {
		t.Errorf("ChangeID differs: adapter %q, accwire %q; the engine keys the 1h premium on it", got[0].ChangeID, want[0].ChangeID)
	}
	if got[0].Operator != want[0].Operator || got[0].Kind != want[0].Kind {
		t.Errorf("operator or kind differs: adapter %+v, accwire %+v", got[0], want[0])
	}
}

// A system block rewritten in place (not a head-TTL relabel, e.g. a Responses declaration-filter
// edit) gets a different ChangeID from acadapter than from accwire: host/wire's W6.4 fix keyed
// EVERY system-block ChangeID by block index, not only the head-TTL relabel's. accwire still books
// the bare hash. This documents the divergence instead of a silent deep-equal pass -- a live thread
// that holds accwire's old ChangeID for a system rewrite fails the sum check and withholds its whole
// figure until that change ends, so the wiring PR (phase 5 item 2) needs this named, not inherited.
func TestEnvelopeOpsSystemRewriteChangeIDDiffersFromAccwire(t *testing.T) {
	const sys = `"you are a bot"`
	const sysRewritten = `"you are a rewritten bot"`
	const msgs = `[{"role":"user","content":"hi"}]`
	body := func(sys string) []byte {
		return []byte(`{"tools":[],"system":` + sys + `,"messages":` + msgs + `}`)
	}
	client, forwarded := body(sys), body(sysRewritten)

	want := accwire.For(client).EnvelopeOps(client, forwarded)
	got := acadapter.EnvelopeOps(client, forwarded)
	if len(want) != 1 || len(got) != 1 {
		t.Fatalf("want 1 op on each side, got accwire=%+v acadapter=%+v", want, got)
	}
	if want[0].ChangeID == got[0].ChangeID {
		t.Fatalf("expected the documented divergence (different ChangeIDs), got the same: %q", want[0].ChangeID)
	}
	wantHash := strings.TrimPrefix(want[0].ChangeID, "cg:toolfilter:system-rewritten:")
	wantIndexed := "cg:toolfilter:system-rewritten:0:" + wantHash
	if got[0].ChangeID != wantIndexed {
		t.Errorf("acadapter ChangeID = %q, want the index-keyed form over accwire's hash suffix: %q", got[0].ChangeID, wantIndexed)
	}
}

// The injector-add cases must book the operator under context-guru's prefix, so the component label
// (prefix off) is "expand"/"adjudicate", not the default "toolschema".
func TestEnvelopeOpsInjectorOperator(t *testing.T) {
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	const sys = `"you are a bot"`
	const msgs = `[{"role":"user","content":"hi"}]`
	body := func(tools string) []byte {
		return []byte(`{"tools":[` + tools + `],"system":` + sys + `,"messages":` + msgs + `}`)
	}
	expandTool := `{"name":"` + expand.ToolName + `","description":"d","input_schema":{"type":"object"}}`

	ops := acadapter.EnvelopeOps(body(toolA), body(toolA+","+expandTool))
	if len(ops) != 1 {
		t.Fatalf("want 1 op, got %d: %+v", len(ops), ops)
	}
	if want := accwire.Operator(accwire.OpExpand); ops[0].Operator != want {
		t.Errorf("Operator = %q, want %q", ops[0].Operator, want)
	}
}
