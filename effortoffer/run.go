package effortoffer

import (
	"bytes"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/agent"
)

// Run is what the library hands a host about ONE request that carries markers. It is the one
// hand-off for the transport work, so a host copies no effort offer logic. It has the same shape as
// tool deferral's tooldefer.Info (a value on the result, with the body to resend on a refusal), plus
// the beta header that deferral does not need.
//
// A host that sends a request with a Run:
//
//  1. adds the beta to the upstream request: BetaHeader (or Betas). The marker needs it. Every send of
//     the body carries it: the forward, an in-band follow-up, a keep-alive ping.
//  2. when the upstream answers 400 or 422 (schema.IsRefusal), sends the body again with no marker and
//     no beta: Without gives the body, or Refusal and RetryRefused do the whole step over HTTP.
//  3. when that second send is accepted, calls Settle, so no later request of the thread gets a marker.
//  4. prices Without(body), not body: the marker is no operation of the savings record, and the
//     operations' positions are those of the body without it.
//
// A nil *Run means the request carries no marker, and every method then does nothing.
type Run struct {
	// Result is what Place reported: the facts of the request (markers, model, prefix size).
	Result Result
	// Before is the body from before the marker step. A host that placed the step last (lifecycle.Prepare)
	// resends this. A host that edited the body after the step (Cortex runs tool deferral after apply)
	// calls Without on its own final body.
	Before []byte
	// ThreadKey is thread.Key of the request. It names the refusal flag.
	ThreadKey string

	client    agent.Client
	retracted atomic.Bool
}

// Place is the whole effort step for one request: it inserts the markers (Apply), unless the
// upstream refused a marker on this thread before (Refused). It returns the body, and a Run when it
// inserted at least one marker, else nil and the body unchanged.
//
// It is the one call of the step. apply.BodyOpts calls it, and lifecycle.Prepare calls it for a host
// that placed the step last. Both gate it first by the pipeline's setting. kv holds the refusal flag
// (store.Store satisfies it); nil means no memory.
func Place(wire string, client agent.Client, kv KV, threadKey string, body []byte) ([]byte, *Run) {
	if Refused(kv, threadKey) {
		return body, nil
	}
	out, res := Apply(wire, client, body)
	if res.Applied == 0 {
		return body, nil
	}
	return out, &Run{Result: res, Before: body, ThreadKey: threadKey, client: client}
}

// Betas are the Anthropic-Beta values the request needs. Nil on a nil Run.
func (r *Run) Betas() []string {
	if r == nil {
		return nil
	}
	return []string{Beta}
}

// BetaHeader is the Anthropic-Beta header value with the beta added to the header's current values
// (one string per header line). On a nil Run it adds nothing and only joins the values.
func (r *Run) BetaHeader(values []string) string {
	if r == nil {
		return strings.Join(values, ",")
	}
	return BetaHeader(values)
}

// Without returns body with the markers of this Run taken out. body is the host's final body: it may
// have been edited after the step (tool deferral changes `tools` and the messages list head). ok is
// false when the markers cannot be found exactly (the count differs, or the bytes are not ours), and
// then the host must not guess: it sends nothing it cannot explain.
//
// It is the exact inverse of Place on the body Place gave. A marker has fixed bytes, and it stands right
// after the user message that answered an offer, so the same rule that put it there finds it.
func (r *Run) Without(body []byte) (out []byte, ok bool) {
	if r == nil {
		return body, true
	}
	defer func() {
		if recover() != nil {
			out, ok = body, false
		}
	}()
	cuts := r.markerSpans(body)
	if len(cuts) != r.Result.Applied {
		return body, false
	}
	var b bytes.Buffer
	b.Grow(len(body))
	at := 0
	for _, c := range cuts {
		b.Write(body[at:c[0]])
		at = c[1]
	}
	b.Write(body[at:])
	return b.Bytes(), true
}

// markerSpans finds the byte spans [from, to) of our markers in body, each with the comma before it.
func (r *Run) markerSpans(body []byte) (spans [][2]int) {
	if !gjson.ValidBytes(body) {
		return nil
	}
	items := gjson.GetBytes(body, "messages").Array()
	for i := 0; i+2 < len(items); i++ {
		o, ok := parseOffer(items[i])
		if !ok {
			continue
		}
		level, ok := answerLevel(items[i+1], o, r.client)
		if !ok {
			continue
		}
		m := items[i+2]
		if m.Raw != markerMessage(level) || m.Index < 1 || body[m.Index-1] != ',' {
			continue
		}
		spans = append(spans, [2]int{m.Index - 1, m.Index + len(m.Raw)})
	}
	return spans
}

// markerMessage is the message Apply inserts for a level.
func markerMessage(level string) string {
	return `{"role":"system","content":[],"output_config":{"effort":"` + level + `"}}`
}

// Refusal builds the Refusal for RetryRefused from this Run: Before is the body without the marker.
// do sends one request upstream without the beta. A host that placed the step last uses this. A host
// that edited the body afterwards builds its own Refusal with Without(final).
func (r *Run) Refusal(kv KV, do func(body []byte) (*http.Response, error)) Refusal {
	return Refusal{Before: r.Before, Res: r.Result, Do: do, Store: kv, ThreadKey: r.ThreadKey, Retract: r.retract}
}

// retract takes the markers out of the process totals, once per Run: a second call, or a call after
// RetryRefused did it, does nothing.
func (r *Run) retract() {
	if r.retracted.CompareAndSwap(false, true) {
		Retract(r.Result)
	}
}

// Settle is the refusal-flag rule for a host that resends through its own transport (see the package
// function Settle). finalStatus is the status of the answer to the marker-free send, and 0 when that
// send failed in transport. It returns true when it recorded the flag. It also takes the markers out
// of the process totals (Retract), because the body that went upstream no longer carries them. It does
// that once per Run, also when RetryRefused did it already.
func (r *Run) Settle(kv KV, finalStatus int) bool {
	if r == nil {
		return false
	}
	r.retract()
	return Settle(kv, r.ThreadKey, true, finalStatus)
}
