package proxy

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"

	"github.com/rossoctl/accountant"
	acevents "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
)

// capturingLogger is a minimal OTel log.Logger that keeps every record Emit was called with,
// so a test can assert an events.Request call actually reached the wire-shaped encoder.
type capturingLogger struct {
	embedded.Logger
	records []log.Record
}

func (l *capturingLogger) Emit(_ context.Context, r log.Record) { l.records = append(l.records, r) }

func (l *capturingLogger) Enabled(context.Context, log.EnabledParameters) bool { return true }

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

// TestEmitEventSendsARequestRecordWhenWired is the end-to-end check for Sub-plan C2's wiring:
// a capture with a real Emitter actually calls Emitter.Request, not just builds the struct.
func TestEmitEventSendsARequestRecordWhenWired(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := &capture{
		events:    em,
		accReq:    &accountant.Request{},
		accMeta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-3"},
		accThread: "main",
		provider:  "anthropic", model: "claude-3", tenant: "acme", project: "proj1",
		status: 200,
		agent:  agent.Client{Label: "claude-code", Version: "2.1.0"},
		timing: &reqTiming{t0: time.Now(), end: time.Now().Add(10 * time.Millisecond)},
	}

	c.emitEvent(accountant.Result{}, Usage{})

	if len(logger.records) != 1 {
		t.Fatalf("got %d emitted records, want 1 (one accountant.request record)", len(logger.records))
	}
}

// TestEmitEventNilSafe covers the two off states: a nil capture, and a capture with no events
// stream wired (Options.Events nil, the default). Neither must panic or call Emit.
func TestEmitEventNilSafe(t *testing.T) {
	var nilC *capture
	nilC.emitEvent(accountant.Result{}, Usage{})

	_, logger := newTestEmitter(t)
	off := &capture{accReq: &accountant.Request{}} // events left nil
	off.emitEvent(accountant.Result{}, Usage{})
	if len(logger.records) != 0 {
		t.Fatalf("got %d emitted records with events off, want 0", len(logger.records))
	}
}

// TestEmitEventNoAccReqIsANoOp: accCompute never reaches AfterCompute without a begun record, but
// emitEvent's own guard must hold even if called directly with no accReq (nothing to report yet).
func TestEmitEventNoAccReqIsANoOp(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := &capture{events: em} // accReq nil
	c.emitEvent(accountant.Result{}, Usage{})
	if len(logger.records) != 0 {
		t.Fatalf("got %d emitted records with no accReq, want 0", len(logger.records))
	}
}
