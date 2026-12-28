package acadapter_test

import (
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

// acadapter.EnvelopeOps is the only envelope reporter a host uses (accrec.EnvelopeOpsFor, #1865). The
// copy in accwire is not public any more, so this file no longer compares the two (accwire's own tests
// pin that copy). These tests pin the host/wire forms that matter to a host.

// A tools declaration rewritten in place carries a real fingerprint (accountant#230).
func TestEnvelopeOpsPlainRewriteCarriesAFingerprint(t *testing.T) {
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	const toolAbig = `{"name":"a","description":"da-rewritten-longer","input_schema":{"type":"object"}}`
	body := func(tool string) []byte {
		return []byte(`{"tools":[` + tool + `],"system":"you are a bot","messages":[{"role":"user","content":"hi"}]}`)
	}
	got := acadapter.EnvelopeOps(body(toolA), body(toolAbig))
	if len(got) != 1 || got[0].BeforeHash == 0 || got[0].AfterHash == 0 || got[0].BeforeHash == got[0].AfterHash {
		t.Fatalf("expected one op with a real, differing fingerprint, got %+v", got)
	}
}

// A 1h relabel of a system mark and of a tools mark carries SetsTTL and a fingerprint (accountant#233).
// host/wire has no switch: CG_FINGERPRINTS applies in accrec.EnvelopeOpsFor.
func TestEnvelopeOpsRelabelCarriesAFingerprint(t *testing.T) {
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	sysBody := func(cc string) []byte {
		return []byte(`{"tools":[` + toolA + `],"system":{"type":"text","text":"you are a bot","cache_control":` + cc + `},"messages":[{"role":"user","content":"hi"}]}`)
	}
	toolsBody := func(cc string) []byte {
		return []byte(`{"tools":[{"name":"a","description":"da","input_schema":{"type":"object"},"cache_control":` + cc + `}],"system":"you are a bot","messages":[{"role":"user","content":"hi"}]}`)
	}
	for name, body := range map[string]func(string) []byte{"system": sysBody, "tools": toolsBody} {
		got := acadapter.EnvelopeOps(body(`{"type":"ephemeral"}`), body(`{"type":"ephemeral","ttl":"1h"}`))
		if len(got) != 1 || got[0].SetsTTL != "1h" || got[0].BeforeHash == 0 || got[0].AfterHash == 0 {
			t.Errorf("%s relabel: want one op with SetsTTL 1h and a fingerprint, got %+v", name, got)
		}
	}
}

// A system block rewritten in place is keyed by its block index (W6.4): the ChangeID is
// cg:toolfilter:system-rewritten:<index>:<hash>.
func TestEnvelopeOpsSystemRewriteChangeIDIsIndexKeyed(t *testing.T) {
	body := func(sys string) []byte {
		return []byte(`{"tools":[],"system":` + sys + `,"messages":[{"role":"user","content":"hi"}]}`)
	}
	got := acadapter.EnvelopeOps(body(`"you are a bot"`), body(`"you are a rewritten bot"`))
	if len(got) != 1 || !strings.HasPrefix(got[0].ChangeID, "cg:toolfilter:system-rewritten:0:") {
		t.Fatalf("want one op with an index-keyed system-rewritten ChangeID, got %+v", got)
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
