package accrec

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"

	"github.com/rossoctl/accountant"
	acevents "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/thread"
)

// capturingLogger is a minimal OTel log.Logger that keeps every record Emit was called with, so
// a test can read back what an events.Request call actually carried (here: whether it reported
// common_prefix).
type capturingLogger struct {
	embedded.Logger
	mu      sync.Mutex
	records []log.Record
}

func (l *capturingLogger) Emit(_ context.Context, r log.Record) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, r)
}

func (l *capturingLogger) Enabled(context.Context, log.EnabledParameters) bool { return true }

func (l *capturingLogger) all() []log.Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]log.Record(nil), l.records...)
}

func attr(r log.Record, key string) (attribute.Value, bool) {
	var v attribute.Value
	found := false
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			v, found = kv.Value, true
			return false
		}
		return true
	})
	return v, found
}

func newTestEmitter(t *testing.T) (*acevents.Emitter, *capturingLogger) {
	t.Helper()
	logger := &capturingLogger{}
	hasher, err := acevents.NewHasher(make([]byte, 32), "k1")
	if err != nil {
		t.Fatal(err)
	}
	producer, err := acevents.NewProducer("0123456789abcdef0123456789abcdef", "context-guru", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	em, err := acevents.New(logger, hasher, producer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Close)
	return em, logger
}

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

// TestForgetEvictedThreadTranslatesTheTrackersScopeAndPrimaryID pins the translation
// ForgetEvictedThread must do before it calls Emitter.ForgetThread (context-guru#1827 review,
// round 1): WithOnEvict's scope is ResolveSession's joined tenant+"\x00"+session, never the plain
// session events.Request keys Meta.Session on, and the tracker's primary thread id ("") is
// events's "main" (ThreadID), not "". Calling the callback with the UNTRANSLATED values it would
// have carried before the round-1 fix (the joined scope, the raw "") must leave the real key
// alone.
func TestForgetEvictedThreadTranslatesTheTrackersScopeAndPrimaryID(t *testing.T) {
	em, logger := newTestEmitter(t)
	const tenant, session = "acme", "s1"
	scope := tenant + "\x00" + session

	// seed gives threadID a previous forwarded body, so the next request that extends it reports
	// common_prefix -- unless the Emitter has forgotten the thread in between.
	seed := func(threadID string) {
		t.Helper()
		meta := accountant.RequestMeta{RequestID: "seed", Session: session, At: time.Now()}
		em.Request(acevents.Request{Meta: meta, Thread: accountant.Thread{ID: threadID}, Forwarded: forwardedBody("m1")})
	}
	// remembered sends a request extending the seeded body and reports whether the Emitter still
	// had a previous body for threadID. It also becomes the new previous body, so a caller that
	// wants a clean seed again must call seed before the next remembered.
	remembered := func(threadID string) bool {
		t.Helper()
		meta := accountant.RequestMeta{RequestID: "probe", Session: session, At: time.Now()}
		em.Request(acevents.Request{Meta: meta, Thread: accountant.Thread{ID: threadID}, Forwarded: forwardedBody("m1", "m2")})
		_, ok := commonPrefixBytes(t, logger)
		return ok
	}

	// The joined scope is not the real key: the untranslated call (what the pre-fix wiring did
	// directly, round 1 finding 1) must be a no-op.
	seed("t1")
	em.ForgetThread(scope, "t1")
	if !remembered("t1") {
		t.Fatal("test setup: the untranslated scope must not have forgotten the thread")
	}
	seed("t1") // remembered above became the new previous body; reseed for the real check
	ForgetEvictedThread(em)(scope, "t1")
	if remembered("t1") {
		t.Fatal("ForgetEvictedThread did not split the scope: common_prefix still reports stale state")
	}

	// The primary thread id ("") is events's "main" (round 1 finding 2): the untranslated id must
	// be a no-op too.
	mainID := ThreadID(thread.Primary)
	seed(mainID)
	em.ForgetThread(scope, thread.Primary)
	if !remembered(mainID) {
		t.Fatal("test setup: the untranslated primary id must not have forgotten the thread")
	}
	seed(mainID)
	ForgetEvictedThread(em)(scope, thread.Primary)
	if remembered(mainID) {
		t.Fatal("ForgetEvictedThread did not translate the primary id: common_prefix still reports stale state")
	}
}

// TestForgetEvictedThreadEndToEnd drives the real seam a host wires (context-guru#1827 review,
// round 1, finding 3): a thread.Tracker built with WithOnEvict(ForgetEvictedThread(em)), resolved
// through ResolveSession with a real tenant, evicting for real -- not the callback alone with
// hand-picked arguments. The primary thread (the session's first, thread.Primary) is the one that
// gets evicted here: it is the oldest once enough other threads of the same session follow it,
// and it is the common case (events.Thread.ID "main") the round-1 reviews' finding 2 named.
func TestForgetEvictedThreadEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	const tenant, session = "acme", "s1"

	tr := thread.New(thread.WithOnEvict(ForgetEvictedThread(em)))
	toolLess := func(text string) []byte {
		return []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":[{"type":"text","text":%q}]}]}`, text))
	}

	primary, err := tr.ResolveSession(tenant, session, "", toolLess("primary turn"), false)
	if err != nil || primary.ID != thread.Primary {
		t.Fatalf("precondition: want the primary thread, got %q, err %v", primary.ID, err)
	}

	mainID := ThreadID(thread.Primary) // "main": what events.Request's Thread.ID actually carries
	meta := accountant.RequestMeta{RequestID: "r1", Session: session, At: time.Now()}
	em.Request(acevents.Request{Meta: meta, Thread: accountant.Thread{ID: mainID}, Forwarded: forwardedBody("m1")})
	meta.RequestID = "r2"
	em.Request(acevents.Request{Meta: meta, Thread: accountant.Thread{ID: mainID}, Forwarded: forwardedBody("m1", "m2")})
	if _, ok := commonPrefixBytes(t, logger); !ok {
		t.Fatal("precondition: the primary thread must report common_prefix before the eviction")
	}

	// Many more threads of the SAME session, well past the tracker's per-session bound, so it
	// evicts the primary thread: it is the oldest, since nothing touches it again below.
	for i := 0; i < 200; i++ {
		if _, err := tr.ResolveSession(tenant, session, "", toolLess(fmt.Sprintf("aux %d", i)), false); err != nil {
			t.Fatalf("ResolveSession: %v", err)
		}
	}

	meta.RequestID = "r3"
	em.Request(acevents.Request{Meta: meta, Thread: accountant.Thread{ID: mainID}, Forwarded: forwardedBody("m1", "m2", "m3")})
	if _, ok := commonPrefixBytes(t, logger); ok {
		t.Fatal("the primary thread's eviction did not reach the Emitter: common_prefix still reports stale state")
	}
}

// TestForgetEvictedThreadIsNilSafe matches every nil-guarded Events call site in every host
// (context-guru's proxy/eventsemit.go, proxy/clientsignal.go; Cortex's contextguru plugin):
// events export off (a nil Emitter) must not panic on an eviction.
func TestForgetEvictedThreadIsNilSafe(t *testing.T) {
	ForgetEvictedThread(nil)("acme\x00s1", "t1")
}
