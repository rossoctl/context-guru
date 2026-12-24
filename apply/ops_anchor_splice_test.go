package apply_test

import (
	"context"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/store"
)

// A splice that anchors a breakpoint on the kept tool_result must still publish its operations.
// The anchor is a byte change no operation describes, and wireSizes refused the whole list for it:
// the host reported nothing, and the library kept the changes of an earlier turn active (#1823).
func TestSpliceWithCacheAnchorPublishesItsOperations(t *testing.T) {
	body := anchorBody(t, true, 2)
	cfg := pipe(t, "pipeline: [cache_aware_summarizer]\ncomponents:\n  cache_aware_summarizer:\n"+
		"    keep_last_turns: 4\n    min_tokens: 1\n"+
		"    trigger:\n      min_messages: 1\n      min_request_tokens: 1\n      min_request_frac: 0\n")
	p, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory(store.Options{})
	model := &recordingModel{reply: "<summary>SUMMARY-MARKER of the early turns</summary>"}
	run := func() apply.Result {
		return apply.BodyOpts(context.Background(), p, st, apply.Opts{
			Provider: bschemas.Anthropic, Body: body, Models: components.ModelSpec{Incoming: model},
		})
	}
	run()
	offload.WaitForAllSummariesForTest(5 * time.Second)
	res := run()
	if !strings.Contains(string(res.Body), "SUMMARY-MARKER") {
		t.Fatalf("the summarizer never spliced:\n%.400s", res.Body)
	}
	if strings.Count(string(res.Body), `"cache_control"`) <= strings.Count(string(body), `"cache_control"`) {
		t.Fatalf("no anchor was placed, so the case under test never ran:\n%s", res.Body)
	}
	t.Logf("ops=%d dropped=%d", len(res.Trace.Ops), res.Trace.OpsDropped)
	if len(res.Trace.Ops) == 0 {
		t.Fatalf("the splice published no operation (dropped=%d)", res.Trace.OpsDropped)
	}
	r := libraryResult(body, res.Body, res.Trace.Ops)
	for _, c := range r.Checks {
		t.Errorf("check %s failed: %s", c.Check, c.Detail)
	}
}
