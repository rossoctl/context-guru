package components

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Why a model call started. The values are generic: they name when the call ran against the
// request that caused it, not which component made it or which client sent the request.
//
//   - ReasonInline: the call ran during its parent request, and the request waited for it.
//   - ReasonDeferred: the call ran detached from its parent request (held until the response, or in the
//     background), so its record is late.
//   - ReasonRetryAfterError: as ReasonDeferred, but the host said the parent request got no 2xx answer. The call
//     ran after an error response, or after a transport failure. Only a call that the host's end-of-request step
//     dispatches can have it: the held cache-aware summary. Three calls keep ReasonDeferred for a stated reason:
//     the warm sweep question never runs after a failed request (ResolveWarmQuestion drops it); a plain summarize
//     call starts inside its request, not at the end of it; and the fallback timer fires when the host never said
//     how the request ended.
//   - ReasonSubstitute: the call went out at the time of a keep-alive ping, to replace it. A call that did not
//     in the end replace the ping (it was not committed, or it did not touch the cache) keeps this reason, and
//     is not BilledElsewhere.
//
// An empty Reason means the component did not say.
const (
	ReasonInline          = "inline"
	ReasonDeferred        = "deferred"
	ReasonRetryAfterError = "retry_after_error"
	ReasonSubstitute      = "substitute"
)

// Purpose values of a model call. They are the fixed list of the accountant events module
// (acct.ops[].call.purpose).
const (
	PurposeSummary       = "summary"
	PurposeSweepQuestion = "sweep_question"
	PurposeExtract       = "extract"
	PurposeOther         = "other"
)

// PurposeOf maps the name of the component that made a call to the call's purpose. A component this
// function does not know gets PurposeOther.
func PurposeOf(component string) string {
	switch component {
	case "summarize", "cache_aware_summarizer":
		return PurposeSummary
	case "extract_llm_sweep":
		return PurposeSweepQuestion
	case "extract_llm":
		return PurposeExtract
	}
	return PurposeOther
}

var (
	callIDSeq atomic.Uint64
	// callIDEpoch tells this process's ids from those of an earlier run or of another process: the counter
	// restarts at 0 in each. It is the start time in nanoseconds and 3 random bytes, so two processes that start
	// at the same instant still differ (unless the random source fails and they start in the same nanosecond).
	callIDEpoch = newCallIDEpoch()
)

func newCallIDEpoch() string {
	t := strconv.FormatInt(time.Now().UnixNano(), 36)
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return t
	}
	return t + hex.EncodeToString(b[:])
}

// NewCallID returns a new op id for one model call. It is unique in this process. Another process, or an
// earlier run, has another run tag, so its ids differ even for the same parent request id. parentRequestID
// may be "" (a host with no request id). The id holds no content: only the parent id, the component name, a run
// tag and a counter.
func NewCallID(parentRequestID, component string) string {
	n := strconv.FormatUint(callIDSeq.Add(1), 10)
	var b strings.Builder
	b.WriteString("call:")
	if parentRequestID != "" {
		b.WriteString(parentRequestID)
		b.WriteByte(':')
	}
	b.WriteString(component)
	b.WriteByte(':')
	b.WriteString(callIDEpoch)
	b.WriteByte('-')
	b.WriteString(n)
	return b.String()
}

// CallIDOf is the id of c: ModelCall.ID, or, for a call with no id, an id made from the call's own fields
// (the parent request, the component, the model, the tokens, the start, the latency and the reason). The same
// call always gets the same id, so accrec.CallOps, LateSpendOps, CallEvent, RunCalls and LateCall name it the same even when a
// host does not pass them the result of one RunCalls (#2600 point 3). Two calls with the same fields would share
// it; a call with no id is a call from before ids existed, and such a pair is not expected.
func CallIDOf(c ModelCall) string {
	if c.ID != "" {
		return c.ID
	}
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d|%d|%d|%d|%d|%d|%v|%s", c.ParentRequestID, c.Component, c.Model,
		c.PromptTokens, c.CompletionTokens, c.CacheRead, c.CacheWrite, c.CacheWrite1h, c.StartedAt.UnixNano(), c.LatencyMs, c.Reason)))
	return "call:" + c.ParentRequestID + ":" + c.Component + ":h-" + hex.EncodeToString(h[:6])
}
