package cheapmodel

import (
	"context"
	"errors"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/dispatch/dispatchtest"
)

// A host's own model records a call with BeginCall and End: the sink gets the start, the model, the status
// and the usage, and so does every sink it nests in. A second End adds nothing (#1844, one booking path).
func TestBeginCallAndEndRecordAHostCall(t *testing.T) {
	ctx, parent := WithDetachedSink(context.Background())
	ctx, child := WithCallSink(ctx)
	call := BeginCall(ctx, "claude-x")
	u := &CallUsage{Fresh: 10, Output: 5, CacheRead: 1000, CacheWrite: 300, CacheWrite1h: 100}
	call.End(CallOutcome{Status: 200, Usage: u})
	call.End(CallOutcome{Status: 200, Usage: u})
	for name, s := range map[string]*Sink{"child": child, "parent": parent} {
		calls, in, out := s.Totals()
		cw, cr := s.CacheTotals()
		if calls != 1 || in != 10 || out != 5 || cw != 300 || cr != 1000 || s.CacheWrite1h() != 100 || s.Model() != "claude-x" {
			t.Errorf("%s: calls %d in %d out %d cw %d cr %d 1h %d model %q", name, calls, in, out, cw, cr, s.CacheWrite1h(), s.Model())
		}
		if s.Start().IsZero() || s.Result().Status != 200 || s.Result().Model != "claude-x" {
			t.Errorf("%s: start %v result %+v", name, s.Start(), s.Result())
		}
	}
}

// A failed host call: a transport error keeps only its class, a 4xx keeps its provider error class, and
// neither keeps text. With no usage the sink counts no call.
func TestEndRecordsAFailedHostCall(t *testing.T) {
	ctx, s := WithDetachedSink(context.Background())
	BeginCall(ctx, "claude-x").End(CallOutcome{Err: context.DeadlineExceeded})
	if r := s.Result(); r.Failure != events.FailureUpstreamTimeout || r.Status != 0 || !r.Failed() {
		t.Errorf("timeout result = %+v", r)
	}
	body := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 203,705 > 200,000"}}`)
	BeginCall(ctx, "claude-x").End(CallOutcome{Status: 400, Err: errors.New("status 400"), ErrorBody: body})
	r := s.Result()
	if r.Status != 400 || r.Failure != "" || r.Error.Class != "prompt_too_long" || r.Error.PromptTokens != 203705 {
		t.Errorf("4xx result = %+v", r)
	}
	if calls, _, _ := s.Totals(); calls != 0 {
		t.Errorf("a call with no usage counted %d calls", calls)
	}
	var nilCall *Call
	nilCall.End(CallOutcome{Status: 200}) // must not panic
}

// The proxy's transport and a host model write the same record: send through a fake dispatcher, then the
// client's own usage, count one call, as one BeginCall/End with the usage does. No path counts it twice.
func TestSendAndAHostModelCountACallOnce(t *testing.T) {
	ctx, viaSend := WithDetachedSink(context.Background())
	f := dispatchtest.NewFake(func(dispatch.Request) (dispatch.Response, error) {
		return dispatch.Response{Status: 200, Body: []byte(`{}`)}, nil
	})
	_, _ = send(ctx, f, f.Pin(), bschemas.Anthropic, "/v1/messages", "", nil, []byte(`{"model":"claude-x"}`))
	recordUsageCache(ctx, "claude-x", 10, 5, 0, 1000) // what the client does after send
	hctx, viaHost := WithDetachedSink(context.Background())
	BeginCall(hctx, "claude-x").End(CallOutcome{Status: 200, Usage: &CallUsage{Fresh: 10, Output: 5, CacheRead: 1000}})
	for name, s := range map[string]*Sink{"send": viaSend, "host": viaHost} {
		calls, in, out := s.Totals()
		_, cr := s.CacheTotals()
		if calls != 1 || in != 10 || out != 5 || cr != 1000 || s.Result().Status != 200 || s.Result().Model != "claude-x" {
			t.Errorf("%s: calls %d in %d out %d cr %d result %+v", name, calls, in, out, cr, s.Result())
		}
	}
}
