package cheapmodel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/tidwall/gjson"
)

// send is the one transport call every cheap-model request makes: build the request, hand it to
// the host's Dispatcher, and return the raw response body on 2xx. The host owns the base URL and
// the credential; this only names the path, the provider dialect and the non-secret headers.
//
// label prefixes the error on a non-2xx status ("", "prefixed ", "prefixed Responses "), so the
// three call shapes keep their own wording without three near-identical error branches.
//
// The response headers go to the sink scoping ctx (Sink.Header), so a caller that reports the call,
// such as a keep-alive substitute, can pass them to its host. send itself reads none of them.
func send(ctx context.Context, d dispatch.Dispatcher, ref dispatch.Ref, p bschemas.ModelProvider,
	path, label string, hdr http.Header, body []byte) ([]byte, error) {
	if d == nil {
		return nil, errors.New("cheapmodel: no dispatcher")
	}
	// The call's record (BeginCall/End, the path a host's own model uses too): the send time, the model
	// the request names, the status, the class of a transport failure and the provider error class of a
	// 4xx, never any text. The usage is not passed: each client reads it from the body after this returns
	// and records it itself (recordUsageCache).
	call := BeginCall(ctx, gjson.GetBytes(body, "model").String())
	resp, err := d.Do(ctx, dispatch.Request{Purpose: dispatch.PurposeCheapModel, Ref: ref,
		Provider: p, Method: http.MethodPost, Path: path, Header: hdr, Body: body})
	if err != nil {
		call.End(CallOutcome{Err: err})
		return nil, err
	}
	call.End(CallOutcome{Status: resp.Status, ErrorBody: resp.Body})
	sink := SinkFrom(ctx)
	// Before the status check: an error answer carries the same metadata headers (#1016).
	sink.noteHeader(resp.Header)
	if resp.Status != http.StatusOK {
		return nil, fmt.Errorf("cheapmodel: %sstatus %d: %s", label, resp.Status, clipErr(resp.Body))
	}
	return resp.Body, nil
}

// clipErr is clipErrBody for a response the Dispatcher already read in full.
func clipErr(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > errBodyCap {
		s = s[:errBodyCap]
	}
	if s == "" {
		return "(empty body)"
	}
	return strings.Join(strings.Fields(s), " ")
}
