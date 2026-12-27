package components

import (
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Why a model call started. The values are generic: they name when the call ran against the
// request that caused it, not which component made it or which client sent the request.
//
//   - ReasonInline: the call ran during its parent request, and the request waited for it.
//   - ReasonDeferred: the call ran after its parent request was forwarded (held until the response, or in the
//     background), so its record is late.
//   - ReasonRetryAfterError: as ReasonDeferred, but the parent request got no 2xx answer. The call ran
//     after an error response, or after a transport failure.
//   - ReasonSubstitute: the call went out in place of a keep-alive ping.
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
	// callIDEpoch tells this process's ids from those of an earlier run: the counter restarts at 0.
	callIDEpoch = strconv.FormatInt(time.Now().Unix(), 36)
)

// NewCallID returns a new op id for one model call: unique in this process, and unique across runs
// inside one parent request id. parentRequestID may be "" (a host with no request id). The id
// holds no content: only the parent id, the component name, a run tag and a counter.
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
