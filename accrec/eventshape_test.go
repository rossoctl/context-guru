package accrec

import (
	"testing"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/schema"
)

// BuildMessageShape is a thin wrapper over eventfacts.BuildMessageShape; see
// eventfacts/shape_test.go for the full behavior coverage. This is a smoke test that the wrapper
// actually delegates.
func TestBuildMessageShapeDelegatesToEventfacts(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
	s := BuildMessageShape(schema.WireAnthropic, body)
	if !s.Parsed || s.UserMessages != 1 || s.TextBlocks != 1 {
		t.Errorf("shape = %+v, want Parsed=true UserMessages=1 TextBlocks=1", s)
	}
}

func TestBuildMessageShapeAbsentWhenNoTranscript(t *testing.T) {
	for _, wire := range []string{schema.WireAnthropic, schema.WireOpenAI, schema.WireResponses} {
		for _, raw := range [][]byte{nil, []byte(``), []byte(`{}`), []byte(`not json`), []byte(`{"messages":"nope"}`)} {
			got := BuildMessageShape(wire, raw)
			if got.Parsed {
				t.Errorf("wire=%q raw=%q: Parsed = true, want false (absent, E4)", wire, raw)
			}
			if (got != events.MessageShape{}) {
				t.Errorf("wire=%q raw=%q: shape = %+v, want the zero value", wire, raw, got)
			}
		}
	}
}
