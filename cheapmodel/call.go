package cheapmodel

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/accountant/host/providerfacts"
)

// How a host books the model calls the library makes (#1844, one booking path).
//
// A component makes a model call through a host's model (components.Model, components.MessagesModel,
// components.PrefixAsker), with the ctx the component gives it. That ctx carries the component's sink for
// the call (WithCallSink for an inline call, WithDetachedSink for a detached summary, a sweep question or a
// keep-alive substitute). The library reads the call's record off that sink: Report.Calls for an inline call,
// the deferred record for a late one. The host then books calls from Report.Calls only (accrec.CallOps for the
// inline calls, accrec.LateCalls for the late ones), the same way for every host.
//
// So a host's own model writes each upstream round trip to the sink with BeginCall and Call.End. The proxy's
// own transport (send) uses the same two calls. A host whose model is a cheapmodel client calls neither: the
// client already does.

// Call is one model call in progress, from BeginCall to End. A nil *Call is a no-op.
type Call struct {
	ctx   context.Context
	sink  *Sink
	model string
	ended atomic.Bool
}

// BeginCall starts the record of one model call made under ctx, just before it goes upstream: it keeps the
// send time and the model the request names. End finishes the record. Every call that BeginCall starts must
// be ended exactly once, also on an error, so a host writes:
//
//	call := cheapmodel.BeginCall(ctx, model)
//	resp, err := send(...)
//	call.End(cheapmodel.CallOutcome{Status: resp.Status, Err: err, ErrorBody: resp.Body, Usage: usage})
//
// The two calls together carry every field the record has, so a host cannot write half of it.
func BeginCall(ctx context.Context, model string) *Call {
	s := SinkFrom(ctx)
	s.noteStart(time.Now())
	return &Call{ctx: ctx, sink: s, model: model}
}

// CallOutcome is how one model call ended.
type CallOutcome struct {
	// Status is the upstream status, 0 when the call got no answer.
	Status int
	// Err is the transport error of a call that got no answer (Status 0). End keeps only its class
	// (events.FailureOf), never its text. It is ignored when Status is set.
	Err error
	// ErrorBody is the body of the answer. End keeps only the provider error class of a 4xx
	// (providerfacts.ClassifyProviderError: a type, a fixed class and numbers), never the text.
	ErrorBody []byte
	// Usage is what the provider billed for the call. nil means the caller records the usage another way
	// (the cheapmodel clients read it from the body after send returns) or the answer billed nothing.
	Usage *CallUsage
}

// CallUsage is the billed usage of one call, in the provider's own tiers.
type CallUsage struct {
	// Model is the model the answer billed, "" for the model BeginCall named.
	Model string
	// Fresh is the input not read from the cache. CacheWrite includes CacheWrite1h, the part billed at the
	// one-hour rate.
	Fresh, Output, CacheRead, CacheWrite, CacheWrite1h int
}

// End finishes the record of the call: it puts the outcome on the call's sink (Sink.Result, Sink.LastFailure)
// and, when Usage is set, adds the usage to the sink and the process totals. A second End is a no-op, so one
// call is never counted twice.
func (c *Call) End(o CallOutcome) {
	if c == nil || !c.ended.CompareAndSwap(false, true) {
		return
	}
	r := CallResult{Model: c.model, Status: o.Status}
	if o.Status == 0 && o.Err != nil {
		// No client waits on a cheap-model call, so the caller's own deadline is a timeout, not a client
		// that left.
		r.Failure = events.FailureOf(o.Err, false)
	}
	if o.Status != 0 {
		r.Error = providerfacts.ClassifyProviderError(o.Status, o.ErrorBody)
	}
	c.sink.noteResult(r)
	if u := o.Usage; u != nil {
		model := u.Model
		if model == "" {
			model = c.model
		}
		recordUsageCacheWithTTL(c.ctx, model, u.Fresh, u.Output, u.CacheWrite, u.CacheRead, u.CacheWrite1h)
	}
}
