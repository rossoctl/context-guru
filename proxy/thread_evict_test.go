package proxy

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	acevents "github.com/rossoctl/accountant/events"
)

// forwardedBody builds a minimal forwarded accountant.Body, one message per text. NewBody hashes
// each message position cumulatively, so two bodies whose leading messages are byte-identical
// share a common_prefix at those positions, regardless of what either body's later messages are.
func forwardedBody(texts ...string) accountant.Body {
	msgs := make([][]byte, len(texts))
	for i, s := range texts {
		msgs[i] = []byte(s)
	}
	return accountant.NewBody(nil, nil, msgs)
}

// commonPrefixBytes reports the body.out.common_prefix.bytes attribute of the most recent
// captured record, or ok=false when the event carried none (no previous forwarded body for the
// thread: the first request, or one the Emitter has forgotten).
func commonPrefixBytes(t *testing.T, logger *capturingLogger) (int, bool) {
	t.Helper()
	recs := logger.all()
	if len(recs) == 0 {
		t.Fatal("no record captured")
	}
	v, ok := attr(recs[len(recs)-1], "body.out.common_prefix.bytes")
	if !ok {
		return 0, false
	}
	return int(v.AsInt64()), true
}

// TestForgetEvictedThreadDropsTheEmittersCommonPrefixState proves proxy.New's wiring
// (forgetEvictedThread, thread.WithOnEvict): when the proxy drops a thread from its own
// tracker (#1827), the same (session, thread) must leave the Emitter's common_prefix cache, so a
// later request for a thread id the tracker's fingerprint rule reuses never diffs against a
// stale forwarded body from a thread this proxy no longer tracks.
func TestForgetEvictedThreadDropsTheEmittersCommonPrefixState(t *testing.T) {
	em, logger := newTestEmitter(t)
	const session, threadID = "s1", "t1"

	meta := accountant.RequestMeta{RequestID: "r1", Session: session, At: time.Now()}
	em.Request(acevents.Request{
		Meta:      meta,
		Thread:    accountant.Thread{ID: threadID},
		Forwarded: forwardedBody("m1"),
	})
	if _, ok := commonPrefixBytes(t, logger); ok {
		t.Fatal("precondition: the thread's first request must have no common_prefix")
	}

	meta.RequestID = "r2"
	em.Request(acevents.Request{
		Meta:      meta,
		Thread:    accountant.Thread{ID: threadID},
		Forwarded: forwardedBody("m1", "m2"),
	})
	if _, ok := commonPrefixBytes(t, logger); !ok {
		t.Fatal("precondition: a second request sharing the first's leading message must report common_prefix")
	}

	// The proxy's tracker drops the thread (an eviction); the wiring must forward that to Forget.
	forgetEvictedThread(em)(session, threadID)

	meta.RequestID = "r3"
	em.Request(acevents.Request{
		Meta:      meta,
		Thread:    accountant.Thread{ID: threadID},
		Forwarded: forwardedBody("m1", "m2", "m3"),
	})
	if _, ok := commonPrefixBytes(t, logger); ok {
		t.Fatal("ForgetThread did not run: common_prefix still reports state from before the eviction")
	}
}

// TestForgetEvictedThreadIsNilSafe matches every other call site's nil-guard (proxy/eventsemit.go,
// proxy/clientsignal.go): events export off (Options.Events == nil) must not panic on an eviction.
func TestForgetEvictedThreadIsNilSafe(t *testing.T) {
	forgetEvictedThread(nil)("s1", "t1")
}
