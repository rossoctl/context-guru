package effortoffer

import (
	"io"
	"net/http"
	"sync/atomic"

	"github.com/rossoctl/context-guru/schema"
)

// Fail open when the upstream refuses the marker. A gateway that strips the beta header, or a route
// that does not know the beta, answers a request that carries the marker with a 400. The marker is
// a pure function of the history, so it would come back on every later request of the thread. Two
// rules stop that:
//
//  1. RetryRefused sends the request once more, without the marker and without the beta, when the
//     upstream answers a marker-carrying request with 400 or 422. The client never sees that
//     answer.
//  2. When the retry is accepted, the marker was the cause: NoteRefused records it for the thread,
//     and Refused makes the host skip Apply for that thread from then on.
//
// The error text is not matched. The wording of a refusal is not known for every gateway, and a
// request without the marker is the original request, which is a valid fallback. If the retry
// fails too, the marker was not the cause: nothing is recorded, and the client gets the answer of
// the request it sent.

// refusedKeyPrefix starts the store key of a thread's refusal flag. The value is one byte: a flag
// with no content, no text and no id of a person.
const refusedKeyPrefix = "cg:effortrefused:"

// KV is the part of the host's store that the refusal flag needs. store.Store satisfies it.
type KV interface {
	Get(key string) ([]byte, bool)
	Put(key string, payload []byte)
}

var refusedTotal atomic.Int64

// Refused reports whether the upstream refused a marker on this thread before. threadKey is
// thread.Key(session, threadID). A nil kv says no.
func Refused(kv KV, threadKey string) bool {
	if kv == nil {
		return false
	}
	_, ok := kv.Get(refusedKeyPrefix + threadKey)
	return ok
}

// NoteRefused records that the upstream refused a marker on this thread.
func NoteRefused(kv KV, threadKey string) {
	if kv != nil {
		kv.Put(refusedKeyPrefix+threadKey, []byte{1})
	}
	refusedTotal.Add(1)
}

// Retract takes a request's markers out of the process totals. A host calls it when the body that
// went upstream no longer carries them: after RetryRefused retried, and when another retry (tool
// deferral's) sent the body from before the marker.
func Retract(res Result) {
	if res.Applied == 0 {
		return
	}
	appliedTotal.Add(-int64(res.Applied))
	if res.Fresh {
		freshTotal.Add(-1)
		freshBytes.Add(-int64(res.PrefixBytes))
		freshTokens.Add(-int64(res.PrefixTokensKept))
	}
}

// Refusals is the number of times the upstream refused a marker and accepted the retry.
func Refusals() int64 { return refusedTotal.Load() }

// Settle is the refusal-flag rule without an HTTP response. A host that resends through its own
// Resender calls it once the answer is known. lastResendDroppedMarker says that the last request sent
// was the resend without the marker. finalStatus is the status of the answer to it, and 0 when the
// resend failed in transport. When the marker-free resend is accepted (status 1 to 399), the marker
// was the cause: Settle records the flag for the thread and returns true. In every other case it
// records nothing and returns false. RetryRefused calls it too, so there is one rule.
func Settle(kv KV, threadKey string, lastResendDroppedMarker bool, finalStatus int) bool {
	if !lastResendDroppedMarker || finalStatus <= 0 || finalStatus >= 400 {
		return false
	}
	NoteRefused(kv, threadKey)
	return true
}

// Refusal is a round-0 request that carries a marker and that the upstream refused.
type Refusal struct {
	// Before is the request from before the effort step: the body without the marker.
	Before []byte
	// Res is what Apply reported for the request.
	Res Result
	// Do sends one request upstream. It must send it without the marker's beta header.
	Do func(body []byte) (*http.Response, error)
	// Store and ThreadKey hold the refusal flag. A nil Store keeps no flag.
	Store     KV
	ThreadKey string
	// Retract, when set, takes the markers out of the totals in place of the package function. Run.Refusal
	// sets it, so a Run retracts at most once however the host settles it.
	Retract func()
}

// RetryRefused sends the request without the marker, once, when the upstream answered with 400 or
// 422. It returns retried=false, and leaves resp as it is, for any other answer. When retried,
// body is Before, the markers are retracted from the totals, and the host must stop treating the
// request as marker-carrying.
func RetryRefused(resp *http.Response, err error, body []byte, r Refusal) (_ *http.Response, _ error, _ []byte, retried bool) {
	if err != nil || resp == nil || (!schema.IsRefusal(resp.StatusCode)) {
		return resp, err, body, false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	resp.Body.Close()
	resp, err = r.Do(r.Before)
	status := 0 // a transport error is no answer
	if err == nil && resp != nil {
		status = resp.StatusCode
	}
	Settle(r.Store, r.ThreadKey, true, status)
	if r.Retract != nil {
		r.Retract()
	} else {
		Retract(r.Res)
	}
	return resp, err, r.Before, true
}
