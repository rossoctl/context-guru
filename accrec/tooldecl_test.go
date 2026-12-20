package accrec

import (
	"testing"

	"github.com/rossoctl/context-guru/schema"
)

// BuildToolDecls is a thin wrapper over eventfacts.BuildToolDecls; see eventfacts/tooldecl_test.go
// for the full behavior coverage. This is a smoke test that the wrapper actually delegates.
func TestBuildToolDeclsDelegatesToEventfacts(t *testing.T) {
	client := []byte(`{"tools":[{"name":"Bash","input_schema":{"type":"object"}}]}`)
	decls, known := BuildToolDecls(schema.WireAnthropic, client, client)
	if !known {
		t.Fatal("known = false, want true")
	}
	if len(decls) != 1 || decls[0].Name != "Bash" || decls[0].Kind != "builtin" || decls[0].State != "sent" {
		t.Errorf("decls = %+v, want one Bash/builtin/sent", decls)
	}
}

func TestBuildToolDeclsUnknownWhenClientBodyInvalid(t *testing.T) {
	for _, raw := range [][]byte{nil, []byte(``), []byte(`not json`)} {
		decls, known := BuildToolDecls(schema.WireAnthropic, raw, nil)
		if known {
			t.Errorf("raw=%q: known = true, want false", raw)
		}
		if decls != nil {
			t.Errorf("raw=%q: decls = %+v, want nil", raw, decls)
		}
	}
}
