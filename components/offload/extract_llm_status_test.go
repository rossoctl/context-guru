package offload

import (
	"context"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/store"
)

// statusModel is a fake Model whose Complete notes a call outcome on the ctx's cheapmodel sink, the way a
// real cheapmodel send does (cheapmodel/send.go: BeginCall/End), then returns a shrinking Starlark program
// so the call also bills tokens (ReplayUsage) and the extraction is accepted.
type statusModel struct {
	result cheapmodel.CallResult
	calls  int
}

func (m *statusModel) Complete(ctx context.Context, _ string) (string, error) {
	m.calls++
	start := time.Now()
	cheapmodel.NoteResultForTest(ctx, start, m.result)
	cheapmodel.ReplayUsage(ctx, "claude-haiku-4-5", 100, 10, 0, 0)
	return "```python\ndef transform(text):\n    return text.split(\"\\n\")[0]\n```", nil
}

// An inline extract_llm call now carries its own Status, Failure and ProviderError (#1892): before this
// fix, components.ModelCall never set them, so every inline extraction call.status was absent and a failed
// extraction looked like a successful one (call.outcome "sent").
func TestInlineExtractionCallCarriesItsOwnStatus(t *testing.T) {
	for _, tc := range []struct {
		name        string
		result      cheapmodel.CallResult
		wantStatus  int
		wantOutcome string
	}{
		{"success", cheapmodel.CallResult{Status: 200}, 200, "sent"},
		{"failure", cheapmodel.CallResult{Status: 529}, 529, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &statusModel{result: tc.result}
			e := newTimeoutTestComponent(t, model)
			original := repeatLines("2026-08-31T10:00:00Z INFO  worker: processed batch\n", 400)
			req := &bschemas.BifrostChatRequest{
				Input: []bschemas.ChatMessage{
					userMsg("Summarize the worker log and tell me if any batch failed."),
					toolResultMsg(original),
				},
			}
			c := &components.Ctx{
				Session: "status-test", RequestID: "r-status", Thread: "th-1",
				Store: store.NewMemory(store.Options{}),
				Ctx:   context.Background(),
				Model: components.ModelSpec{Static: model, Incoming: model},
			}
			rep := &components.Report{Component: "extract_llm"}
			if _, err := e.Offload(req, rep, c); err != nil {
				t.Fatalf("Offload: %v", err)
			}
			if model.calls == 0 {
				t.Fatal("the model was never called, so the status path was never reached")
			}
			if len(rep.Calls) == 0 {
				t.Fatal("no ModelCall was reported")
			}
			mc := rep.Calls[0]
			if mc.Status != tc.wantStatus {
				t.Errorf("ModelCall.Status = %d, want %d", mc.Status, tc.wantStatus)
			}
			event := accrec.CallEvent(mc, accrec.LateCallIn{})
			if event.Host.Fields.Status == nil || *event.Host.Fields.Status != tc.wantStatus {
				t.Errorf("call.status = %v, want %d", event.Host.Fields.Status, tc.wantStatus)
			}
			if event.Host.Fields.Outcome != tc.wantOutcome {
				t.Errorf("call.outcome = %q, want %q", event.Host.Fields.Outcome, tc.wantOutcome)
			}
		})
	}
}

func repeatLines(line string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += line
	}
	return out
}
