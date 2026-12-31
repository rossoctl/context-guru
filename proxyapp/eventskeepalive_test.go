package proxyapp

import (
	"context"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"

	acevents "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/components"
)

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

func TestEventsKeepAliveSinkNilSafeBeforeWired(t *testing.T) {
	var s eventsKeepAliveSink
	s.KeepAlivePing(components.KeepAliveReport{Tenant: "acme"}) // must not panic
}

// TestEventsKeepAliveSinkSendsSummaryRefresh pins that the keeper's own refresh decision
// (components.KeepAliveReport.SummaryRefresh, keepalive/substitute.go's fireSummarySubstitute,
// #1910 follow-up) reaches the encoded record: cg.ping.summary_refresh on the default
// accountant.ping event, and call.keepalive.summary_refresh on the accountant.call form under
// WithKeepAliveCalls (events.md §6.10, §6.15).
func TestEventsKeepAliveSinkSendsSummaryRefresh(t *testing.T) {
	em, logger := newTestEmitter(t)
	var s eventsKeepAliveSink
	s.em.Store(em)
	s.KeepAlivePing(components.KeepAliveReport{Tenant: "acme", Session: "s1", Pings: 1, Status: 200, SummaryRefresh: "not_worth_it"})
	recs := logger.all()
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	if v, ok := recordAttr(recs[0], "cg.ping.summary_refresh"); !ok || v.AsString() != "not_worth_it" {
		t.Errorf("cg.ping.summary_refresh = %v (present %v), want not_worth_it", v, ok)
	}

	logger2 := &capturingLogger{}
	hasher, _ := acevents.NewHasher(make([]byte, 32), "k1")
	producer, _ := acevents.NewProducer("0123456789abcdef0123456789abcdef", "context-guru", "1.0.0")
	em2, err := acevents.New(logger2, hasher, producer, acevents.WithKeepAliveCalls())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em2.Close)
	var s2 eventsKeepAliveSink
	s2.em.Store(em2)
	s2.KeepAlivePing(components.KeepAliveReport{Tenant: "acme", Session: "s1", Pings: 1, Status: 200, SummarySubstitute: true, SummaryRefresh: "paid"})
	recs2 := logger2.all()
	if len(recs2) != 1 || recs2[0].EventName() != "accountant.call" {
		t.Fatalf("records = %d, want one accountant.call", len(recs2))
	}
	if v, ok := recordAttr(recs2[0], "call.keepalive.summary_refresh"); !ok || v.AsString() != "paid" {
		t.Errorf("call.keepalive.summary_refresh = %v (present %v), want paid", v, ok)
	}

	// A ping that was never a refresh decision sends no attribute at all (absent, not an empty
	// string on the wire).
	logger3 := &capturingLogger{}
	hasher3, _ := acevents.NewHasher(make([]byte, 32), "k1")
	producer3, _ := acevents.NewProducer("0123456789abcdef0123456789abcdef", "context-guru", "1.0.0")
	em3, err := acevents.New(logger3, hasher3, producer3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em3.Close)
	var s3 eventsKeepAliveSink
	s3.em.Store(em3)
	s3.KeepAlivePing(components.KeepAliveReport{Tenant: "acme", Session: "s1", Pings: 1, Status: 200})
	recs3 := logger3.all()
	if len(recs3) != 1 {
		t.Fatalf("got %d records, want 1", len(recs3))
	}
	if _, ok := recordAttr(recs3[0], "cg.ping.summary_refresh"); ok {
		t.Error("cg.ping.summary_refresh present on a ping that was never a refresh decision")
	}
}

func TestEventsKeepAliveSinkForwardsToEmitterOnceWired(t *testing.T) {
	em, logger := newTestEmitter(t)
	var s eventsKeepAliveSink
	s.em.Store(em)

	s.KeepAlivePing(components.KeepAliveReport{Tenant: "acme", Session: "s1", Status: 200})

	if got := logger.all(); len(got) != 1 {
		t.Fatalf("got %d emitted ping records, want 1", len(got))
	}
}

func recordAttr(r log.Record, key string) (attribute.Value, bool) {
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

// A refused ping goes out as one record with outcome refused and its reason: accountant.ping by default, and
// accountant.call with reason keepalive under WithKeepAliveCalls (#1844 Phase 2b). A report with no reason is
// not a refusal and sends nothing.
func TestEventsKeepAliveSinkSendsARefusal(t *testing.T) {
	em, logger := newTestEmitter(t)
	var s eventsKeepAliveSink
	s.em.Store(em)
	s.KeepAliveRefused(components.KeepAliveReport{Tenant: "acme", Session: "s1", Pings: 2})
	if n := len(logger.all()); n != 0 {
		t.Fatalf("a report with no reason sent %d records", n)
	}
	s.KeepAliveRefused(components.KeepAliveReport{Tenant: "acme", Session: "s1", Pings: 2, RefuseReason: "route_breaker"})
	recs := logger.all()
	if len(recs) != 1 || recs[0].EventName() != "accountant.ping" {
		t.Fatalf("records = %d, want one accountant.ping", len(recs))
	}
	if v, ok := recordAttr(recs[0], "cg.ping.outcome"); !ok || v.AsString() != "refused" {
		t.Errorf("cg.ping.outcome = %v", v)
	}
	if v, ok := recordAttr(recs[0], "cg.ping.refuse_reason"); !ok || v.AsString() != "route_breaker" {
		t.Errorf("cg.ping.refuse_reason = %v", v)
	}

	logger2 := &capturingLogger{}
	hasher, _ := acevents.NewHasher(make([]byte, 32), "k1")
	producer, _ := acevents.NewProducer("0123456789abcdef0123456789abcdef", "context-guru", "1.0.0")
	em2, err := acevents.New(logger2, hasher, producer, acevents.WithKeepAliveCalls())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em2.Close)
	var s2 eventsKeepAliveSink
	s2.em.Store(em2)
	s2.KeepAliveRefused(components.KeepAliveReport{Tenant: "acme", Session: "s1", Pings: 2, RefuseReason: "dead_credential"})
	recs = logger2.all()
	if len(recs) != 1 || recs[0].EventName() != "accountant.call" {
		t.Fatalf("records = %d, want one accountant.call", len(recs))
	}
	for key, want := range map[string]string{"call.reason": "keepalive", "call.outcome": "refused", "call.keepalive.refuse_reason": "dead_credential"} {
		if v, ok := recordAttr(recs[0], key); !ok || v.AsString() != want {
			t.Errorf("%s = %v (present %v), want %s", key, v, ok, want)
		}
	}
}

// TestEventsKeepAliveSinkSetsThreadKindExtra checks KeepAlivePing sets x.context-guru.thread_kind
// (context-guru#1916) on the ping's event, from the report's own raw Thread.
func TestEventsKeepAliveSinkSetsThreadKindExtra(t *testing.T) {
	logger := &capturingLogger{}
	hasher, err := acevents.NewHasher(make([]byte, 32), "k1")
	if err != nil {
		t.Fatal(err)
	}
	producer, err := acevents.NewProducer("0123456789abcdef0123456789abcdef", "context-guru", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	em, err := acevents.New(logger, hasher, producer, cgevents.ThreadKindExtra())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Close)
	var s eventsKeepAliveSink
	s.em.Store(em)

	s.KeepAlivePing(components.KeepAliveReport{Tenant: "acme", Session: "s1", Thread: "a:sub-1", Status: 200})

	recs := logger.all()
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	if v, ok := recordAttr(recs[0], "x.context-guru.thread_kind"); !ok || v.AsString() != cgevents.ThreadKindAgent {
		t.Errorf("x.context-guru.thread_kind = %v (present %v), want %q", v, ok, cgevents.ThreadKindAgent)
	}
}
