package proxy

import (
	"bytes"
	"crypto/tls"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// reqTiming holds the raw timestamps of one chat request's path. These are the §6.4
// "Timing" points of accountant/events (docs/events/events.md §6.4): t0, the last request
// byte, the forward, connect, the first response byte, the first content delta, and the end.
//
// This is Sub-plan B of the events integration (docs/accountant/events-integration-plan.md).
// Sub-plan B only POPULATES this struct and leaves it on the capture; it does NOT build the
// events.TimingFacts durations or emit anything. Sub-plan C reads the fields here to compute
// the _ms durations the library wants (see theSeam note below).
//
// Every field is a raw time.Time (connect is a duration, because §6.4 connect_ms is itself a
// duration, dial+TLS). A zero time.Time means "the point was not reached" — a request that was
// never forwarded (denied) or failed leaves the later points zero, which Sub-plan C maps to the
// absent (nil) optional fields of events.TimingFacts.
//
// All fields are written on the request goroutine, except connect, which the httptrace callbacks
// may fill on the transport goroutine (connectRecorder uses atomics for that).
type reqTiming struct {
	// t0 is when the proxy first handled the request (chat handler entry, before the body read).
	// §6.4 anchors every _ms duration on t0, and the wall time at t0 is the record Timestamp.
	t0 time.Time
	// lastReqByte is when the proxy finished reading the request body (readGatedBody returned).
	// §6.4 body_read_ms = t0 .. lastReqByte.
	lastReqByte time.Time
	// forward is when the proxy started the forward to upstream (the per-client-request anchor
	// reqStart, taken after the pipeline, same instant TTFB is measured from). §6.4 pipeline_ms =
	// lastReqByte .. forward; every later _ms is measured from forward.
	forward time.Time
	// connect is the dial+TLS time to upstream for the forwarded round, via httptrace.ClientTrace.
	// Zero (with connectReused true) when a pooled connection was used: §6.4 connect_ms is absent.
	connect time.Duration
	// connectReused is true when the forward reused a pooled connection, so connect is 0 by design
	// and §6.4 connect_ms must be reported absent rather than 0.
	connectReused bool
	// firstByte is when the client got the first response byte. §6.4 ttfb_ms = forward .. firstByte.
	// Zero on a buffered path (the first byte is the final write) and when nothing streamed.
	firstByte time.Time
	// firstToken is when the first content delta of a stream arrived. §6.4 first_token_ms =
	// forward .. firstToken. Stream only; zero on buffered/non-stream paths.
	firstToken time.Time
	// end is when the proxy sent the last byte to the client. §6.4 total_ms = t0 .. end, and
	// response_end_ms = forward .. end.
	end time.Time
}

// tm returns c's timing, or nil when c is nil (the dashboard-off, accountant-off path has no
// capture). Every reqTiming writer below is a method on *capture and is nil-safe, so a caller
// never has to check c first.
func (c *capture) tm() *reqTiming {
	if c == nil {
		return nil
	}
	return c.timing
}

// reqT0 returns the request's t0, or the zero time when there is no capture/timing. Used to hand
// t0 to the per-thread predictive memory for the §6.4 gap fields. Nil-safe.
func (c *capture) reqT0() time.Time {
	if c == nil || c.timing == nil {
		return time.Time{}
	}
	return c.timing.t0
}

// noteRequestRead records t0 (handler entry) and the last-request-byte instant. Called once, after
// the capture exists, from the chat handler. Nil-safe.
func (c *capture) noteRequestRead(t0, lastReqByte time.Time) {
	if c == nil || c.timing == nil {
		return
	}
	c.timing.t0 = t0
	c.timing.lastReqByte = lastReqByte
}

// noteForward records the forward instant (reqStart). Nil-safe.
func (c *capture) noteForward(forward time.Time) {
	if c == nil || c.timing == nil {
		return
	}
	c.timing.forward = forward
}

// noteConnect records the dial+TLS time of the forward, and whether the connection was pooled.
// Nil-safe.
func (c *capture) noteConnect(d time.Duration, reused bool) {
	if c == nil || c.timing == nil {
		return
	}
	c.timing.connect = d
	c.timing.connectReused = reused
}

// noteResponseTiming records the first-byte and end instants of the response. firstByte is zero on
// a buffered path, exactly as serve's sseFirstByte is. Nil-safe.
func (c *capture) noteResponseTiming(firstByte, end time.Time) {
	if c == nil || c.timing == nil {
		return
	}
	c.timing.firstByte = firstByte
	c.timing.end = end
}

// noteFirstToken records the first-content-delta instant, once. Later deltas do not move it. This
// is called from the streaming byte loop (streamRecOn) through the reqTiming pointer. Nil-safe.
func (t *reqTiming) noteFirstToken(at time.Time) {
	if t == nil || !t.firstToken.IsZero() {
		return
	}
	t.firstToken = at
}

// contentDeltaMarkers are the SSE markers whose first appearance in a response stream is the first
// content delta of §6.4 first_token_ms, for the providers context-guru forwards: Anthropic
// (content_block_delta), OpenAI Responses (output_text.delta) and OpenAI Chat Completions (a
// choices[].delta chunk). The scan is a cheap bytes.Contains and runs only until firstToken is set.
var contentDeltaMarkers = [][]byte{
	[]byte("content_block_delta"), // Anthropic
	[]byte("output_text.delta"),   // OpenAI Responses
	[]byte(`"delta"`),             // OpenAI Chat Completions chunk
}

// hasContentDelta reports whether a streamed chunk carries the first content delta. It is only
// consulted while firstToken is still zero, so the cost on the hot path is one bytes.Contains per
// chunk until the first delta, then nothing.
func hasContentDelta(p []byte) bool {
	for _, m := range contentDeltaMarkers {
		if bytes.Contains(p, m) {
			return true
		}
	}
	return false
}

// connectRecorder accumulates the dial+TLS time of a forward from httptrace.ClientTrace callbacks.
// The callbacks run on whichever goroutine performs the RoundTrip (doWithSilenceGuard may run it on
// its own goroutine), so the fields are atomics. result() is read on the request goroutine after
// the response is done.
type connectRecorder struct {
	connectNs atomic.Int64 // TCP dial time, nanoseconds
	tlsNs     atomic.Int64 // TLS handshake time, nanoseconds
	reused    atomic.Bool  // the chosen connection was pooled: no dial happened
	got       atomic.Bool  // a connection was obtained at all (a trace fired)
}

// trace returns a ClientTrace that fills r. One recorder covers the whole forward: a reused
// connection fires GotConn with Reused true and no ConnectStart, which leaves connect zero and
// reused true (§6.4 connect_ms absent). Only the first fresh dial is timed; a later round on a
// pooled connection adds nothing.
func (r *connectRecorder) trace() *httptrace.ClientTrace {
	var connStart, tlsStart atomic.Int64
	return &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			r.got.Store(true)
			if info.Reused {
				r.reused.Store(true)
			}
		},
		ConnectStart: func(_, _ string) {
			connStart.CompareAndSwap(0, time.Now().UnixNano())
		},
		ConnectDone: func(_, _ string, err error) {
			if err != nil {
				return
			}
			if s := connStart.Load(); s != 0 && r.connectNs.Load() == 0 {
				r.connectNs.Store(time.Now().UnixNano() - s)
			}
		},
		TLSHandshakeStart: func() {
			tlsStart.CompareAndSwap(0, time.Now().UnixNano())
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err != nil {
				return
			}
			if s := tlsStart.Load(); s != 0 && r.tlsNs.Load() == 0 {
				r.tlsNs.Store(time.Now().UnixNano() - s)
			}
		},
	}
}

// result returns the dial+TLS time and whether the connection was pooled. reused is true when a
// pooled connection was used (connect absent, §6.4), which is also the state when no fresh dial was
// seen.
func (r *connectRecorder) result() (time.Duration, bool) {
	d := time.Duration(r.connectNs.Load() + r.tlsNs.Load())
	if d == 0 {
		// No fresh dial was timed: the connection was pooled (or no trace fired at all). Either
		// way §6.4 connect_ms is absent, which reused=true signals to Sub-plan C.
		return 0, true
	}
	return d, false
}
