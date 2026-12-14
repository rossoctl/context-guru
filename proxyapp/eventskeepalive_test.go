package proxyapp

import (
	"context"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"

	acevents "github.com/rossoctl/accountant/events"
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

func TestEventsKeepAliveSinkForwardsToEmitterOnceWired(t *testing.T) {
	em, logger := newTestEmitter(t)
	var s eventsKeepAliveSink
	s.em.Store(em)

	s.KeepAlivePing(components.KeepAliveReport{Tenant: "acme", Session: "s1", Status: 200})

	if got := logger.all(); len(got) != 1 {
		t.Fatalf("got %d emitted ping records, want 1", len(got))
	}
}
