package acadapter_test

import (
	"reflect"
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
// do not touch a system-block relabel. host/wire took the proxy's behavior for the top-level
// cache_control relabel and the tools section, so those match byte for byte; only the SYSTEM-block
// relabel ChangeID differs by design (headttl:<index>:<hash> vs accwire's bare headttl:<hash>, the
// W6.4 fix for two identical system blocks), and no case here exercises it.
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
		{"root cache_control relabel to 1h", body(toolA, `{"type":"ephemeral"}`), body(toolA, `{"type":"ephemeral","ttl":"1h"}`)},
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
