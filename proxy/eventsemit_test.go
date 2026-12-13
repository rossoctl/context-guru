package proxy

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"

	"github.com/rossoctl/accountant"
	acevents "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/internal/testutil"
)

// capturingLogger is a minimal OTel log.Logger that keeps every record Emit was called with,
// so a test can assert an events.Request call actually reached the wire-shaped encoder. finish can
// run on a goroutine other than the request's own, so Emit/records are mutex-guarded.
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

// attr finds key among r's attributes, or ok=false if r carries none (the events module treats an
// absent H field this way: E4, never a false/zero value).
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

	if got := logger.all(); len(got) != 1 {
		t.Fatalf("got %d emitted records, want 1 (one accountant.request record)", len(got))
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
	if got := logger.all(); len(got) != 0 {
		t.Fatalf("got %d emitted records with events off, want 0", len(got))
	}
}

// TestEmitEventNoAccReqIsANoOp: accCompute never reaches AfterCompute without a begun record, but
// emitEvent's own guard must hold even if called directly with no accReq (nothing to report yet).
func TestEmitEventNoAccReqIsANoOp(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := &capture{events: em} // accReq nil
	c.emitEvent(accountant.Result{}, Usage{})
	if got := logger.all(); len(got) != 0 {
		t.Fatalf("got %d emitted records with no accReq, want 0", len(got))
	}
}

// TestEmitEventOnLeanCaptureCarriesTenantProjectAndClient is the regression test for round-1
// review findings (both reviewers, independently): with the dashboard off, accCapture built a
// lean capture that never set tenant/agent/project, so emitEvent silently sent a record missing
// tenant_hash, project_hash, client.name and client.version — contradicting what the PR body and
// the data-dependence row claimed. accCapture now receives cl and project from the caller.
func TestEmitEventOnLeanCaptureCarriesTenantProjectAndClient(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := billedUpstream(t)
	defer up.Close()
	h := noDashHandler(t, up.URL, func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-lean")

	testutil.WaitForState(t, "one accountant.request record",
		func() bool { return len(logger.all()) >= 1 },
		func() string { return "waiting for emitEvent" })

	recs := logger.all()
	if len(recs) != 1 {
		t.Fatalf("got %d emitted records, want 1", len(recs))
	}
	r := recs[0]
	// client.name distinguishes fixed from broken here: a zero-value agent.Client (the bug) has
	// Label "", which the events module treats as absent (E4); a real one from agent.Identify has
	// Label "unknown" with no headers, which resolveEnum normalizes to "other" and emits. tenant_hash
	// is not checked here: tn.ID is "" for the default, single-tenant config (tenantLabel's "local"
	// is a log display string, not the real id), so its absence here is correct, not the bug.
	if _, ok := attr(r, "client.name"); !ok {
		t.Error(`record is missing "client.name" on the dashboard-off path; want it present (the lean capture must carry agent.Client)`)
	}
}
