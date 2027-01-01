package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"

	"github.com/rossoctl/accountant"
	acevents "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/agent/claudecode"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cachecause"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/compactionpoint"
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

// newTestEmitterWithBuiltinTools is newTestEmitter plus events.WithNames(Names{BuiltinTools:...}),
// for a test that needs tools.decl[].name to actually leave in clear the way a real Emitter wired
// with claudecode.BuiltinTools (eventsexport.go's own WithNames call, via proxyapp/main_run.go's
// Config.BuiltinTools) would.
func newTestEmitterWithBuiltinTools(t *testing.T, builtinTools []string) (*acevents.Emitter, *capturingLogger) {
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
	em, err := acevents.New(logger, hasher, producer, acevents.WithNames(acevents.Names{BuiltinTools: builtinTools}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Close)
	return em, logger
}

// newTestEmitterWithRealNames is newTestEmitter, but wired with the engine's own cgevents.Names()
// (issue #1912): a test that checks cache.host_miss_reason reaches the wire AS SENT, not folded
// into "other" by the encoder's own allowlist (events.Names.Enums), needs the real enum declared.
func newTestEmitterWithRealNames(t *testing.T) (*acevents.Emitter, *capturingLogger) {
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
	em, err := acevents.New(logger, hasher, producer, acevents.WithNames(cgevents.Names()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Close)
	return em, logger
}

// TestEmitEventHostMissReason (issue #1912): cache.host_miss_reason reaches the record AS SENT
// for each of the 4 declared values, never folded into "other" -- the encoder does that for any
// value outside cgevents.Names().Enums["cache.host_miss_reason"], so this guards the enum wiring
// as well as the field plumbing. A hit (accHostMissReason == "", set by
// cachecause.HostMissReason on a hit) sends no attribute at all (E4).
func TestEmitEventHostMissReason(t *testing.T) {
	for _, reason := range []string{
		cachecause.CacheColdStart, cachecause.CacheTTLExpiry, cachecause.CachePrefixChange, cachecause.CacheUnknown,
	} {
		t.Run(reason, func(t *testing.T) {
			em, logger := newTestEmitterWithRealNames(t)
			c := openedCapture(em)
			c.accHostMissReason = reason
			c.emitEvent(Usage{}, true)

			r := onlyRecord(t, logger)
			v, ok := attr(r, "cache.host_miss_reason")
			if !ok {
				t.Fatalf("cache.host_miss_reason is absent, want %q", reason)
			}
			if got := v.AsString(); got != reason {
				t.Errorf("cache.host_miss_reason = %q, want %q (not folded into other)", got, reason)
			}
		})
	}
}

// TestEmitEventHostMissReasonAbsentOnHitOrWhenUnset covers the two cases that must send no
// attribute at all (E4): a hit, and a capture the dashboard-on attribution never ran on (the
// dashboard is off, or AttributeCache was never reached) -- accHostMissReason stays its zero
// value, "", in both.
func TestEmitEventHostMissReasonAbsentOnHitOrWhenUnset(t *testing.T) {
	for name, reason := range map[string]string{
		"hit":   cachecause.HostMissReason(cachecause.CacheHit),
		"unset": "", // dashboard off: accHostMissReason was never set
	} {
		t.Run(name, func(t *testing.T) {
			em, logger := newTestEmitterWithRealNames(t)
			c := openedCapture(em)
			c.accHostMissReason = reason
			c.emitEvent(Usage{}, true)

			r := onlyRecord(t, logger)
			if v, ok := attr(r, "cache.host_miss_reason"); ok {
				t.Errorf("cache.host_miss_reason = %v, want absent", v)
			}
		})
	}
}

// TestEmitEventHostMissReasonDashboardOnEndToEnd (issue #1912): with the dashboard on, the first
// request of a brand-new session has nothing to hit -- cachecause.Attribute's own cold start --
// and that label reaches cache.host_miss_reason through the full request path (dashcapture.go's
// AttributeCache into emitEvent), not just the unit-level field set in
// TestEmitEventHostMissReason.
func TestEmitEventHostMissReasonDashboardOnEndToEnd(t *testing.T) {
	em, logger := newTestEmitterWithRealNames(t)
	// cacheRead 0: a real provider's first write for a session has nothing yet to read.
	up := fakeUpstreamUsage(t, 12, 0, 1500)
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-cold-start")

	r := waitOneRecord(t, logger)
	v, ok := attr(r, "cache.host_miss_reason")
	if !ok || v.AsString() != cachecause.CacheColdStart {
		t.Errorf("cache.host_miss_reason = %v (present %v), want %q", v, ok, cachecause.CacheColdStart)
	}
}

// TestEmitEventHostMissReasonDashboardOffEndToEnd (issue #1912): with no dashboard, billedUpstream
// bills a cache read on every request (80% of the billed prompt, including the first), so this
// request's own verdict is a hit either way -- cachecause.Attribute now runs on this path too
// (attributeHostMissReason, proxy/accountant_wire.go), but a hit sends no attribute (E4).
// TestFinishAccountantHostMissReasonDashboardOff covers the four miss values end to end instead.
func TestEmitEventHostMissReasonDashboardOffEndToEnd(t *testing.T) {
	em, logger := newTestEmitterWithRealNames(t)
	up := billedUpstream(t)
	defer up.Close()
	h := noDashHandler(t, up.URL, func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-no-dash")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "cache.host_miss_reason"); ok {
		t.Errorf("cache.host_miss_reason = %v, want absent: this fixture bills a cache read on every request, so the verdict is a hit", v)
	}
}

// TestEmitEventHostMissReasonDashboardOffFirstRequestIsColdStart (issue #1912) is the real
// dashboard-off wiring check: with a fixture that bills NO cache read (a real provider's first
// write for a session has nothing yet to read), the first request of a new session reaches
// cache.host_miss_reason as cold_start through the full no-dashboard path -- finishAccountant ->
// attributeHostMissReason -> emitEvent -- with no dash.Recorder anywhere in the chain.
func TestEmitEventHostMissReasonDashboardOffFirstRequestIsColdStart(t *testing.T) {
	em, logger := newTestEmitterWithRealNames(t)
	up := fakeUpstreamUsage(t, 12, 0, 1500)
	defer up.Close()
	h := noDashHandler(t, up.URL, func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-no-dash-cold-start")

	r := waitOneRecord(t, logger)
	v, ok := attr(r, "cache.host_miss_reason")
	if !ok || v.AsString() != cachecause.CacheColdStart {
		t.Errorf("cache.host_miss_reason = %v (present %v), want %q", v, ok, cachecause.CacheColdStart)
	}
}

// TestEmitEventHostMissReasonDashAndEventAgree (issue #1912) is the regression the dashboard-on
// path needs: the dashboard row's own verdict (dash.Event.CacheMissReason, from
// dash.Recorder.ObservePrefix/AttributeCache, unchanged by this PR) and the event's
// cache.host_miss_reason must still be the SAME value, via the one mapping (cachecause.
// HostMissReason), for the same request. Nothing about adding the dashboard-off path
// (cachecause.History) may make the two disagree, since the dashboard-on path never reads from
// History at all.
func TestEmitEventHostMissReasonDashAndEventAgree(t *testing.T) {
	em, logger := newTestEmitterWithRealNames(t)
	up := fakeUpstreamUsage(t, 12, 0, 1500) // no cache read: cold_start
	defer up.Close()
	h, _, tap := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-agree")

	rows := tap.waitAll(t, 1)
	r := waitOneRecord(t, logger)

	want := cachecause.HostMissReason(rows[0].CacheMissReason)
	if want != cachecause.CacheColdStart {
		t.Fatalf("test setup: the dashboard row's own reason is %q, want cold_start", rows[0].CacheMissReason)
	}
	got := ""
	if v, ok := attr(r, "cache.host_miss_reason"); ok {
		got = v.AsString()
	}
	if got != want {
		t.Errorf("event cache.host_miss_reason = %q, want %q (the dashboard row's own verdict via HostMissReason)", got, want)
	}
}

// TestEmitEventSendsARequestRecordWhenWired is the end-to-end check for Sub-plan C2's wiring:
// a capture with a real Emitter actually calls Emitter.Request, not just builds the struct.
func TestEmitEventSendsARequestRecordWhenWired(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)

	c.emitEvent(Usage{}, true)

	if got := logger.all(); len(got) != 1 {
		t.Fatalf("got %d emitted records, want 1 (one accountant.request record)", len(got))
	}
}

// openedCapture is a capture the accountant opened (accBegin ran), with the events stream wired.
func openedCapture(em *acevents.Emitter) *capture {
	return &capture{
		events:    em,
		accReq:    &accountant.Request{},
		accMeta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-3"},
		accThread: "main",
		provider:  "anthropic", model: "claude-3", tenant: "acme", project: "proj1",
		status: 200,
		agent:  agent.Client{Label: "claude-code", Version: "2.1.0"},
		timing: &reqTiming{t0: time.Now(), end: time.Now().Add(10 * time.Millisecond)},
	}
}

// onlyRecord returns the one record logger holds, or fails the test.
func onlyRecord(t *testing.T, logger *capturingLogger) log.Record {
	t.Helper()
	recs := logger.all()
	if len(recs) != 1 {
		t.Fatalf("got %d emitted records, want 1", len(recs))
	}
	return recs[0]
}

// TestEmitEventNilSafe covers the two off states: a nil capture, and a capture with no events
// stream wired (Options.Events nil, the default). Neither must panic or call Emit.
func TestEmitEventNilSafe(t *testing.T) {
	var nilC *capture
	nilC.emitEvent(Usage{}, true)

	_, logger := newTestEmitter(t)
	off := openedCapture(nil) // events left nil
	off.emitEvent(Usage{}, true)
	if got := logger.all(); len(got) != 0 {
		t.Fatalf("got %d emitted records with events off, want 0", len(got))
	}
}

// TestEmitEventNotOpenedIsANoOp: a request accBegin never opened (no session, /compact, a
// server-held history) has no RequestMeta, so there is no record to send.
func TestEmitEventNotOpenedIsANoOp(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := &capture{events: em, accReq: &accountant.Request{}} // accMeta empty
	c.emitEvent(Usage{}, true)
	if got := logger.all(); len(got) != 0 {
		t.Fatalf("got %d emitted records with no RequestMeta, want 0", len(got))
	}
}

// TestEmitEventSendsOnce: a second end path on the same capture sends no second record.
func TestEmitEventSendsOnce(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.emitEvent(Usage{}, true)
	c.emitEvent(Usage{}, true)
	onlyRecord(t, logger)
}

// TestEmitEventTZOffsetMin (context-guru#1911): a local capture's record carries time.tz_offset_min,
// and a hosted capture's record leaves it absent, matching the dashboard's own rule
// (dashcapture.go fillStrategyMeta) and the same accrec.TZOffsetMin function.
func TestEmitEventTZOffsetMin(t *testing.T) {
	start := time.Date(2026, 7, 1, 12, 0, 0, 0, time.FixedZone("x", 3*3600+1800))

	em, logger := newTestEmitter(t)
	local := openedCapture(em)
	local.start = start
	local.emitEvent(Usage{}, true)
	r := onlyRecord(t, logger)
	v, ok := attr(r, "time.tz_offset_min")
	if !ok || v.AsInt64() != 210 {
		t.Fatalf("time.tz_offset_min = %v (present %v), want 210", v, ok)
	}

	em2, logger2 := newTestEmitter(t)
	hosted := openedCapture(em2)
	hosted.start = start
	hosted.hosted = true
	hosted.emitEvent(Usage{}, true)
	r2 := onlyRecord(t, logger2)
	if _, ok := attr(r2, "time.tz_offset_min"); ok {
		t.Fatal("a hosted capture's record carries time.tz_offset_min, want absent")
	}
}

// TestEmitEventUnpricedHasNoResultAndNoUsage is Sub-plan C4's core case: a request with no figure
// and no billed usage still sends its record, with acct.computed false and no token counts (E4).
func TestEmitEventUnpricedHasNoResultAndNoUsage(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.status = 500
	c.emitEvent(Usage{}, false)

	r := onlyRecord(t, logger)
	if v, ok := attr(r, "acct.computed"); !ok || v.AsBool() {
		t.Errorf("acct.computed = %v (present %v), want false: the request has no figure", v, ok)
	}
	if _, ok := attr(r, "tokens.input"); ok {
		t.Error("tokens.input is present, want absent: the response billed no usage")
	}
	if v, ok := attr(r, "resp.status"); !ok || v.AsInt64() != 500 {
		t.Errorf("resp.status = %v (present %v), want 500", v, ok)
	}
}

// TestEmitEventPricedCarriesResultAndUsage: a priced request carries its figure and its usage.
func TestEmitEventPricedCarriesResultAndUsage(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.accRes = &accountant.Result{}
	c.emitEvent(Usage{FreshInput: 12, Output: 3}, true)

	r := onlyRecord(t, logger)
	if v, ok := attr(r, "acct.computed"); !ok || !v.AsBool() {
		t.Errorf("acct.computed = %v (present %v), want true", v, ok)
	}
	if v, ok := attr(r, "tokens.input"); !ok || v.AsInt64() != 12 {
		t.Errorf("tokens.input = %v (present %v), want 12", v, ok)
	}
}

// TestEmitEventContextWindow is the proxy-level check for context-guru#1913: the request record
// carries model.context_window/.context_window_exact off the library's own resolved window
// (apply.Trace.Limits, set on the capture by noteTrace), and leaves both absent when the window is
// unknown (Limits.Window 0), the same gate cgevents.SetContextWindow enforces.
func TestEmitEventContextWindow(t *testing.T) {
	cases := []struct {
		name       string
		limits     compactionpoint.Limits
		wantWindow int64
		wantExact  bool
		wantAbsent bool
	}{
		{"known exact window", compactionpoint.Limits{Window: 200000, WindowExact: true}, 200000, true, false},
		{"known estimated window", compactionpoint.Limits{Window: 128000, WindowExact: false}, 128000, false, false},
		{"unknown window", compactionpoint.Limits{}, 0, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			em, logger := newTestEmitter(t)
			c := openedCapture(em)
			c.trace = apply.Trace{Limits: tc.limits}
			c.emitEvent(Usage{}, true)

			r := onlyRecord(t, logger)
			v, ok := attr(r, "model.context_window")
			if tc.wantAbsent {
				if ok {
					t.Errorf("model.context_window = %v, want absent", v)
				}
				if _, ok := attr(r, "model.context_window_exact"); ok {
					t.Error("model.context_window_exact is present, want absent")
				}
				return
			}
			if !ok || v.AsInt64() != tc.wantWindow {
				t.Errorf("model.context_window = %v (present %v), want %d", v, ok, tc.wantWindow)
			}
			ev, ok := attr(r, "model.context_window_exact")
			if !ok || ev.AsBool() != tc.wantExact {
				t.Errorf("model.context_window_exact = %v (present %v), want %v", ev, ok, tc.wantExact)
			}
		})
	}
}

// TestEmitEventHostPhaseEndToEnd (context-guru#1912, PR A): cache.host_phase is apply's own cold
// verdict (c.trace.ColdCache/.ColdCacheKnown, set by noteTrace), mapped by apply.HostCachePhase —
// never recomputed in eventsemit.go. A capture that never called noteTrace at all (c.trace is the
// zero Trace) must still send "unknown", not omit the attribute: HostPhase is always set, so
// cacheacct.go's enumOrOther always has a value to encode.
func TestEmitEventHostPhaseEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name  string
		trace apply.Trace
		want  string
	}{
		{"cold", apply.Trace{ColdCache: true, ColdCacheKnown: true}, "cold"},
		{"hot", apply.Trace{ColdCache: false, ColdCacheKnown: true}, "hot"},
		{"unknown, new session or check never ran", apply.Trace{}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			em, logger := newTestEmitter(t)
			c := openedCapture(em)
			c.trace = tc.trace
			c.emitEvent(Usage{}, true)

			r := onlyRecord(t, logger)
			v, ok := attr(r, "cache.host_phase")
			if !ok {
				t.Fatalf("cache.host_phase absent, want %q", tc.want)
			}
			if v.AsString() != tc.want {
				t.Errorf("cache.host_phase = %q, want %q", v.AsString(), tc.want)
			}
		})
	}
}

// TestEmitEventUsageWithNoResult: a multi-round request bills usage on a round that itself books
// no figure (accNoResult), so its record carries tokens.* but no acct.computed:true, the pairing
// round-1 review on #1710 (reviewer 2) noted had no test.
func TestEmitEventUsageWithNoResult(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.emitEvent(Usage{FreshInput: 12, Output: 3}, true)

	r := onlyRecord(t, logger)
	if v, ok := attr(r, "acct.computed"); !ok || v.AsBool() {
		t.Errorf("acct.computed = %v (present %v), want false: no accRes was set", v, ok)
	}
	if v, ok := attr(r, "tokens.input"); !ok || v.AsInt64() != 12 {
		t.Errorf("tokens.input = %v (present %v), want 12: the response billed usage", v, ok)
	}
}

// TestEmitEventDroppedRecordStillSends: a record dropped after a pipeline panic (accDrop clears
// accReq) still sends its request record, with no figure.
func TestEmitEventDroppedRecordStillSends(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.savings = newSavingsTracker()
	c.accDrop()
	c.emitEvent(Usage{}, false)
	onlyRecord(t, logger)
}

// TestEmitEventDroppedRecordBeforeAccEndNowUsesNotedThread is the regression test for round-2
// review (reviewer 1): a record dropped BEFORE accEndNow ever ran (accThread still "") must fall
// back to the thread noteThread already set, resolved through accrec.ThreadID — not the literal
// "main", which is what the lean (dashboard-off) capture's zero-valued accThread would otherwise
// read as for any thread, right or wrong.
func TestEmitEventDroppedRecordBeforeAccEndNowUsesNotedThread(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.accThread = "" // accEndNow never ran: this is the state right after accBegin/accDrop, not C1's fixture value
	c.thread = "sub-1"
	c.emitEvent(Usage{}, false)
	subAgentID, ok := attr(onlyRecord(t, logger), "thread.id")
	if !ok {
		t.Fatal("thread.id is absent, want present (the noted thread, hashed)")
	}

	em2, logger2 := newTestEmitter(t)
	c2 := openedCapture(em2)
	c2.accThread = accrec.ThreadID("sub-1") // what accEndNow would have set, had it run
	c2.emitEvent(Usage{}, false)
	wantID, _ := attr(onlyRecord(t, logger2), "thread.id")

	if subAgentID.AsString() != wantID.AsString() {
		t.Errorf("thread.id = %q for the dropped record, want %q (the hash of the noted thread, same as a completed record on the same thread)", subAgentID.AsString(), wantID.AsString())
	}
}

// TestEmitEventDroppedRecordOnPrimaryThreadUsesMain: the primary thread's id is "" on the wire
// (thread.Primary), so the fallback must still normalize it to "main" through accrec.ThreadID, not
// treat "" as "no thread was ever noted" and silently drop the field.
func TestEmitEventDroppedRecordOnPrimaryThreadUsesMain(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.accThread = ""
	c.thread = "" // the primary thread's own id
	c.emitEvent(Usage{}, false)
	got, ok := attr(onlyRecord(t, logger), "thread.id")
	if !ok {
		t.Fatal("thread.id is absent, want present (the primary thread, hashed as \"main\")")
	}

	em2, logger2 := newTestEmitter(t)
	c2 := openedCapture(em2) // accThread left at the helper's own "main"
	c2.emitEvent(Usage{}, false)
	want, _ := attr(onlyRecord(t, logger2), "thread.id")

	if got.AsString() != want.AsString() {
		t.Errorf("thread.id = %q for the dropped primary-thread record, want %q (the same hash as a completed main-thread record)", got.AsString(), want.AsString())
	}
}

// TestEmitEventErrorKind: a transport failure's kind wins; else 429/529 map from the status; else any
// other upstream status of 400 or above is upstream_error (accountant v0.28.1); else resp.error_kind is
// absent (E4).
func TestEmitEventErrorKind(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		upFailure acevents.Failure
		want      string // "" = absent
	}{
		{"transport failure", 502, acevents.FailureUpstreamRefused, "upstream_refused"},
		{"rate limited", 429, "", "rate_limited"},
		{"overloaded", 529, "", "overloaded"},
		{"upstream error status", 500, "", "upstream_error"},
		{"upstream 4xx", 400, "", "upstream_error"},
		{"ok", 200, "", ""},
	}
	for _, tc := range cases {
		em, logger := newTestEmitter(t)
		c := openedCapture(em)
		c.status, c.upFailure = tc.status, tc.upFailure
		c.emitEvent(Usage{}, false)
		v, ok := attr(onlyRecord(t, logger), "resp.error_kind")
		switch {
		case tc.want == "" && ok:
			t.Errorf("%s: resp.error_kind = %q, want absent", tc.name, v.AsString())
		case tc.want != "" && (!ok || v.AsString() != tc.want):
			t.Errorf("%s: resp.error_kind = %v (present %v), want %q", tc.name, v, ok, tc.want)
		}
	}
}

// TestEmitEventStopReason (Sub-plan C5): the response's own dialect decides the mapping, and an
// empty raw stays absent (E4), never guessed as end_turn.
func TestEmitEventStopReason(t *testing.T) {
	cases := []struct {
		name       string
		provider   string
		route      string
		stopReason string
		want       string // "" = absent
	}{
		{"anthropic passthrough", "anthropic", "", "end_turn", "end_turn"},
		{"openai chat mapped", "openai", "", "stop", "end_turn"},
		{"openai chat tool_calls", "openai", "", "tool_calls", "tool_use"},
		{"responses mapped", "openai", "responses", "max_output_tokens", "max_tokens"},
		{"no terminal reason read", "anthropic", "", "", ""},
	}
	for _, tc := range cases {
		em, logger := newTestEmitter(t)
		c := openedCapture(em)
		c.provider, c.route = tc.provider, tc.route
		c.emitEvent(Usage{StopReason: tc.stopReason}, false)
		v, ok := attr(onlyRecord(t, logger), "resp.stop_reason")
		switch {
		case tc.want == "" && ok:
			t.Errorf("%s: resp.stop_reason = %q, want absent", tc.name, v.AsString())
		case tc.want != "" && (!ok || v.AsString() != tc.want):
			t.Errorf("%s: resp.stop_reason = %v (present %v), want %q", tc.name, v, ok, tc.want)
		}
	}
}

// TestEmitEventSSEBuffered (Sub-plan C5): absent when the request was never streamed
// (observeSSE never ran), present and accurate once it has.
func TestEmitEventSSEBuffered(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.emitEvent(Usage{}, false)
	if _, ok := attr(onlyRecord(t, logger), "resp.sse_buffered"); ok {
		t.Error("resp.sse_buffered is present, want absent: observeSSE never ran")
	}

	em2, logger2 := newTestEmitter(t)
	c2 := openedCapture(em2)
	c2.observeSSE(12.5, true)
	c2.emitEvent(Usage{}, false)
	v, ok := attr(onlyRecord(t, logger2), "resp.sse_buffered")
	if !ok || !v.AsBool() {
		t.Errorf("resp.sse_buffered = %v (present %v), want true", v, ok)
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

// waitOneRecord waits for the one accountant.request record of a request the handler served.
func waitOneRecord(t *testing.T, logger *capturingLogger) log.Record {
	t.Helper()
	testutil.WaitForState(t, "one accountant.request record",
		func() bool { return len(logger.all()) >= 1 },
		func() string { return "waiting for emitEvent" })
	return onlyRecord(t, logger)
}

// TestEmitEventUpstreamErrorStatusDashboardOn is Sub-plan C4's regression test on the dashboard
// path (finish): an upstream 500 bills no usage and books no figure, and before C4 sent no record.
func TestEmitEventUpstreamErrorStatusDashboardOn(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-500")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "resp.status"); !ok || v.AsInt64() != 500 {
		t.Errorf("resp.status = %v (present %v), want 500", v, ok)
	}
	if v, ok := attr(r, "acct.computed"); !ok || v.AsBool() {
		t.Errorf("acct.computed = %v (present %v), want false", v, ok)
	}
}

// TestEmitEventStopReasonEndToEnd (Sub-plan C5): a real Anthropic-shaped response's stop_reason
// reaches the record through the full request path, not only the unit-level emitEvent call.
func TestEmitEventStopReasonEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"max_tokens",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-stop-reason")

	v, ok := attr(waitOneRecord(t, logger), "resp.stop_reason")
	if !ok || v.AsString() != "max_tokens" {
		t.Errorf("resp.stop_reason = %v (present %v), want max_tokens", v, ok)
	}
}

// TestEmitEventBodyStructureEndToEnd (Sub-plan C6a): the record's body.in/body.out counts reach the
// wire from the real client and forwarded bodies accEndNow's Record call already parses, not a
// second parse in emitEvent. anthropicRequest has 3 messages and no tools or system block.
func TestEmitEventBodyStructureEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-body-structure")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "body.in.messages.count"); !ok || v.AsInt64() != 3 {
		t.Errorf("body.in.messages.count = %v (present %v), want 3", v, ok)
	}
	if v, ok := attr(r, "body.in.tools.count"); !ok || v.AsInt64() != 0 {
		t.Errorf("body.in.tools.count = %v (present %v), want 0", v, ok)
	}
	if _, ok := attr(r, "body.out.messages.count"); !ok {
		t.Error(`"body.out.messages.count" is missing: Forwarded must reach the record too`)
	}
}

// TestEmitEventMessageShapeEndToEnd (Sub-plan C6b): the H-sourced message-shape breakdown reaches
// the wire from a real request through the full path, not only the unit-level BuildMessageShape
// call. anthropicRequest has 2 user messages (one plain text, one tool_result) and one assistant
// message with one tool_use.
func TestEmitEventMessageShapeEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-message-shape")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "body.in.msg.user"); !ok || v.AsInt64() != 2 {
		t.Errorf("body.in.msg.user = %v (present %v), want 2", v, ok)
	}
	if v, ok := attr(r, "body.in.msg.assistant"); !ok || v.AsInt64() != 1 {
		t.Errorf("body.in.msg.assistant = %v (present %v), want 1", v, ok)
	}
	if v, ok := attr(r, "body.in.blk.tool_use"); !ok || v.AsInt64() != 1 {
		t.Errorf("body.in.blk.tool_use = %v (present %v), want 1", v, ok)
	}
	if v, ok := attr(r, "body.in.blk.tool_result"); !ok || v.AsInt64() != 1 {
		t.Errorf("body.in.blk.tool_result = %v (present %v), want 1", v, ok)
	}
	if v, ok := attr(r, "body.in.tool_result.bytes"); !ok || v.AsInt64() != int64(len(bigToolOutput())) {
		t.Errorf("body.in.tool_result.bytes = %v (present %v), want %d", v, ok, len(bigToolOutput()))
	}
	if _, ok := attr(r, "body.out.msg.user"); !ok {
		t.Error(`"body.out.msg.user" is missing: the forwarded body's own shape must reach the record too`)
	}
}

// TestEmitEventMessageShapeDroppedRecordKeepsClientShapeButNotForwarded (Sub-plan C6b, round-1
// review fix) isolates the Shape group's own absence rule from the A-sourced count fix below: with
// accForwardedRaw left nil (its state right after accBegin, before anything sets it) and accReq
// still non-nil (so the known-gap fallback below does not fire), StructureOut.Shape is genuinely
// absent (Parsed=false, which the events module encodes as nothing at all). A real drop no longer
// reaches emitEvent in quite this shape — proxy.go/accountant_wire.go now always set
// accForwardedRaw and nil accReq together — see
// TestEmitEventBodyCountsOnADroppedRecordAreNotAFalseZero for that case.
func TestEmitEventMessageShapeDroppedRecordKeepsClientShapeButNotForwarded(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.accClient = anthropicRequest("claude-3") // accBegin's own precondition: set whenever accMeta is
	// accForwardedRaw left nil: accEndNow never ran, as on a drop

	c.emitEvent(Usage{}, false)

	r := onlyRecord(t, logger)
	if v, ok := attr(r, "body.in.msg.user"); !ok || v.AsInt64() != 2 {
		t.Errorf("body.in.msg.user = %v (present %v), want 2 (accClient is always set once accMeta is)", v, ok)
	}
	if _, ok := attr(r, "body.out.msg.user"); ok {
		t.Error(`"body.out.msg.user" is present with no forwarded body captured, want absent`)
	}
}

// TestEmitEventBodyCountsOnADroppedRecordAreNotAFalseZero is the fix for the known gap C6a/C6d
// left documented in docs/data-dependence/features/events-stream.md: a record dropped before
// accEndNow completed (accReq back to nil via accDrop) used to send body.in/body.out.*.count as a
// false 0 (accClientBody/accForwardedBody never left the zero value), reading as "the body was
// empty" rather than "never captured". emitEvent now falls back to re-parsing accClient/
// accForwardedRaw itself (accrec.FallbackBody) whenever accReq is nil, giving the real counts
// instead.
func TestEmitEventBodyCountsOnADroppedRecordAreNotAFalseZero(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.savings = newSavingsTracker()
	c.accClient = anthropicRequest("claude-3") // 3 messages, no tools (TestEmitEventBodyStructureEndToEnd)
	c.accForwardedRaw = c.accClient            // the fail-open guarantee: the original went upstream unchanged
	c.accDrop()                                // the real drop path: nils accReq, leaves accClientBody/accForwardedBody zero

	c.emitEvent(Usage{}, false)

	r := onlyRecord(t, logger)
	if v, ok := attr(r, "body.in.messages.count"); !ok || v.AsInt64() != 3 {
		t.Errorf("body.in.messages.count = %v (present %v), want 3, not a false 0", v, ok)
	}
	if v, ok := attr(r, "body.out.messages.count"); !ok || v.AsInt64() != 3 {
		t.Errorf("body.out.messages.count = %v (present %v), want 3, not a false 0", v, ok)
	}
}

// TestEmitEventBodyCountsOnADroppedRecordWithNoForwardedRawStayZero: a drop where accForwardedRaw
// itself was never captured either (accBegin ran, but neither known drop site's fix applies — a
// defensive case, not one this host's own call sites reach today) gives body.out's real zero value,
// not a panic: accrec.FallbackBody of a nil/empty raw returns the zero Body, same as the caller
// already had.
func TestEmitEventBodyCountsOnADroppedRecordWithNoForwardedRawStayZero(t *testing.T) {
	em, logger := newTestEmitter(t)
	c := openedCapture(em)
	c.savings = newSavingsTracker()
	c.accClient = anthropicRequest("claude-3")
	c.accDrop()

	c.emitEvent(Usage{}, false)

	r := onlyRecord(t, logger)
	if v, ok := attr(r, "body.in.messages.count"); !ok || v.AsInt64() != 3 {
		t.Errorf("body.in.messages.count = %v (present %v), want 3, not a false 0", v, ok)
	}
	if v, ok := attr(r, "body.out.messages.count"); !ok || v.AsInt64() != 0 {
		t.Errorf("body.out.messages.count = %v (present %v), want a real 0 (no forwarded raw captured at all)", v, ok)
	}
}

// TestEmitEventRateLimitedDashboardOff: an upstream 429 on the dashboard-off path
// (finishAccountant) sends a record with resp.error_kind rate_limited.
func TestEmitEventRateLimitedDashboardOff(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"slow down"}`, http.StatusTooManyRequests)
	}))
	defer up.Close()
	h := noDashHandler(t, up.URL, func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-429")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "resp.error_kind"); !ok || v.AsString() != "rate_limited" {
		t.Errorf("resp.error_kind = %v (present %v), want rate_limited", v, ok)
	}
}

// TestEmitEventUpstreamRefusedDashboardOff: an upstream that refuses the connection gets the
// client a 502, and the record names the failure, never its text.
func TestEmitEventUpstreamRefusedDashboardOff(t *testing.T) {
	em, logger := newTestEmitter(t)
	gone := httptest.NewServer(http.NotFoundHandler())
	url := gone.URL
	gone.Close() // nothing listens on url now: the dial is refused
	h := noDashHandler(t, url, func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-refused")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "resp.status"); !ok || v.AsInt64() != http.StatusBadGateway {
		t.Errorf("resp.status = %v (present %v), want 502", v, ok)
	}
	if v, ok := attr(r, "resp.error_kind"); !ok || v.AsString() != "upstream_refused" {
		t.Errorf("resp.error_kind = %v (present %v), want upstream_refused", v, ok)
	}
}

// TestEmitEventTriggerToolResultEndToEnd (Sub-plan C6c): a real request through the full
// pipeline, whose body's own last message is a pure tool_result (anthropicRequest's own shape:
// an assistant tool_use followed by a user message holding only that call's tool_result), reaches
// the record as trigger.kind=tool_result/trigger.basis=structure.
func TestEmitEventTriggerToolResultEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-trigger")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "trigger.kind"); !ok || v.AsString() != "tool_result" {
		t.Errorf("trigger.kind = %v (present %v), want tool_result", v, ok)
	}
	if v, ok := attr(r, "trigger.basis"); !ok || v.AsString() != "structure" {
		t.Errorf("trigger.basis = %v (present %v), want structure", v, ok)
	}
}

// TestEmitEventTriggerRetryOnIdenticalBody (Sub-plan C6c): the exact same body sent twice on the
// same thread is a retry on the second request (events.md §6.5.1's structural retry clause: "the
// client body hash equals the previous request's in the thread").
func TestEmitEventTriggerRetryOnIdenticalBody(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-trigger-retry")
	testutil.WaitForState(t, "first accountant.request record",
		func() bool { return len(logger.all()) >= 1 },
		func() string { return "waiting for emitEvent" })
	accPost(t, h, "sess-events-trigger-retry")
	testutil.WaitForState(t, "second accountant.request record",
		func() bool { return len(logger.all()) >= 2 },
		func() string { return "waiting for emitEvent" })

	recs := logger.all()
	if len(recs) != 2 {
		t.Fatalf("got %d emitted records, want 2", len(recs))
	}
	if v, ok := attr(recs[0], "trigger.kind"); !ok || v.AsString() == "retry" {
		t.Errorf("first request trigger.kind = %v, want anything but retry (no previous request yet)", v)
	}
	if v, ok := attr(recs[1], "trigger.kind"); !ok || v.AsString() != "retry" {
		t.Errorf("second request trigger.kind = %v (present %v), want retry (identical body, same thread)", v, ok)
	}
	if v, ok := attr(recs[1], "trigger.basis"); !ok || v.AsString() != "structure" {
		t.Errorf("second request trigger.basis = %v (present %v), want structure", v, ok)
	}
}

// TestEmitEventToolDeclsEndToEnd (Sub-plan C6d): a real request whose client body declares a
// builtin tool (Bash, allowlisted via claudecode.BuiltinTools) and a custom one reaches the
// record with tools.decl_known=true and a tools.decl list naming the builtin tool in clear.
func TestEmitEventToolDeclsEndToEnd(t *testing.T) {
	em, logger := newTestEmitterWithBuiltinTools(t, claudecode.BuiltinTools)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	body := `{"model":"claude-3","max_tokens":64,"tools":[
		{"name":"Bash","input_schema":{"type":"object"}},
		{"name":"my_custom_tool","input_schema":{"type":"object"}}
	],"messages":[{"role":"user","content":"please run the tests"}]}`
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-context-guru-session", "sess-events-tooldecl")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "tools.decl_known"); !ok || !v.AsBool() {
		t.Errorf("tools.decl_known = %v (present %v), want true", v, ok)
	}
	v, ok := attr(r, "tools.decl")
	if !ok {
		t.Fatal(`"tools.decl" is missing`)
	}
	var decls []map[string]any
	if err := json.Unmarshal([]byte(v.AsString()), &decls); err != nil {
		t.Fatalf("tools.decl is not valid JSON: %v (%s)", err, v.AsString())
	}
	var sawBash bool
	for _, d := range decls {
		if d["name"] == "Bash" {
			sawBash = true
			if d["kind"] != "builtin" || d["state"] != "sent" {
				t.Errorf("Bash decl = %+v, want kind=builtin state=sent", d)
			}
		}
		if _, hasName := d["name"]; hasName && d["name"] == "my_custom_tool" {
			t.Error("my_custom_tool's name leaked in clear: a non-allowlisted name must stay absent")
		}
	}
	if !sawBash {
		t.Errorf("tools.decl = %+v, want an entry named Bash", decls)
	}
}

// TestEmitEventTokenCountsEndToEnd (Sub-plan C7): a real request's record carries an estimate of
// each §6.5 section's tokens on both bodies, plus tokens_basis="estimate" on each.
func TestEmitEventTokenCountsEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	body := `{"model":"claude-3","max_tokens":64,"tools":[{"name":"Bash","input_schema":{"type":"object"}}],
		"system":"be helpful","messages":[{"role":"user","content":"please run the tests"}]}`
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-context-guru-session", "sess-events-tokens")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "body.in.tokens_basis"); !ok || v.AsString() != "estimate" {
		t.Errorf("body.in.tokens_basis = %v (present %v), want estimate", v, ok)
	}
	if v, ok := attr(r, "body.out.tokens_basis"); !ok || v.AsString() != "estimate" {
		t.Errorf("body.out.tokens_basis = %v (present %v), want estimate", v, ok)
	}
	if v, ok := attr(r, "body.in.tools.tokens"); !ok || v.AsInt64() <= 0 {
		t.Errorf("body.in.tools.tokens = %v (present %v), want a positive count", v, ok)
	}
	if v, ok := attr(r, "body.in.system.tokens"); !ok || v.AsInt64() <= 0 {
		t.Errorf("body.in.system.tokens = %v (present %v), want a positive count", v, ok)
	}
	if v, ok := attr(r, "body.in.messages.tokens"); !ok || v.AsInt64() <= 0 {
		t.Errorf("body.in.messages.tokens = %v (present %v), want a positive count", v, ok)
	}
	if v, ok := attr(r, "body.out.messages.tokens"); !ok || v.AsInt64() <= 0 {
		t.Errorf("body.out.messages.tokens = %v (present %v), want a positive count", v, ok)
	}
}

// TestEmitEventToolUseByEndToEnd (Sub-plan C8): a response that calls two tools, one of them
// twice, reaches the record with resp.tool_use_by counting each by name.
func TestEmitEventToolUseByEndToEnd(t *testing.T) {
	em, logger := newTestEmitterWithBuiltinTools(t, claudecode.BuiltinTools)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","content":[
		  {"type":"tool_use","id":"tu_1","name":"Read","input":{}},
		  {"type":"tool_use","id":"tu_2","name":"Bash","input":{}},
		  {"type":"tool_use","id":"tu_3","name":"Bash","input":{}}
		],"stop_reason":"tool_use",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-tool-use-by")

	r := waitOneRecord(t, logger)
	v, ok := attr(r, "resp.tool_use_by")
	if !ok {
		t.Fatal(`"resp.tool_use_by" is missing`)
	}
	var by map[string]int
	if err := json.Unmarshal([]byte(v.AsString()), &by); err != nil {
		t.Fatalf("resp.tool_use_by is not valid JSON: %v (%s)", err, v.AsString())
	}
	if by["Read"] != 1 || by["Bash"] != 2 {
		t.Errorf("resp.tool_use_by = %+v, want Read=1 Bash=2", by)
	}
}

// TestEmitEventTokensCostEndToEnd (Sub-plan C9): a real request's record carries tokens.output
// always, and tokens.reasoning only when the provider reported a thinking-token count.
func TestEmitEventTokensCostEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","content":[
		  {"type":"thinking","thinking":"...","signature":"sig-1"},
		  {"type":"text","text":"ok"}
		],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":56,
		    "output_tokens_details":{"thinking_tokens":21}}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-tokens-cost")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "tokens.output"); !ok || v.AsInt64() != 56 {
		t.Errorf("tokens.output = %v (present %v), want 56", v, ok)
	}
	if v, ok := attr(r, "tokens.reasoning"); !ok || v.AsInt64() != 21 {
		t.Errorf("tokens.reasoning = %v (present %v), want 21", v, ok)
	}
}

// TestEmitEventTokensCostReasoningAbsentWithoutThinking (Sub-plan C9): tokens.reasoning stays
// absent, not a guessed 0, when the provider reports no thinking-token count at all.
func TestEmitEventTokensCostReasoningAbsentWithoutThinking(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-tokens-cost-no-thinking")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "tokens.output"); !ok || v.AsInt64() != 34 {
		t.Errorf("tokens.output = %v (present %v), want 34", v, ok)
	}
	if v, ok := attr(r, "tokens.reasoning"); ok {
		t.Errorf("tokens.reasoning = %v, want absent when the provider reports no thinking tokens", v)
	}
}

// TestEmitEventCostEndToEnd (Sub-plan C10): a real priced request's record carries cost.amount,
// cost.estimated, cost.source and cost.currency. accHandlerOpts' fixedPricer has no SourcedPricer
// capability, so cost.provenance is honestly absent here (see
// TestEmitEventCostProvenanceFromPriceSource for a Pricer that does have one).
func TestEmitEventCostEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-cost")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "cost.amount"); !ok || v.AsFloat64() <= 0 {
		t.Errorf("cost.amount = %v (present %v), want a positive figure", v, ok)
	}
	if _, ok := attr(r, "cost.estimated"); !ok {
		t.Error(`"cost.estimated" is missing, want a real bool once a price was found`)
	}
	if v, ok := attr(r, "cost.source"); !ok || v.AsString() != "modelled" {
		t.Errorf("cost.source = %v (present %v), want \"modelled\"", v, ok)
	}
	if v, ok := attr(r, "cost.currency"); !ok || v.AsString() != "usd" {
		t.Errorf("cost.currency = %v (present %v), want \"usd\"", v, ok)
	}
	if v, ok := attr(r, "cost.provenance"); ok {
		t.Errorf("cost.provenance = %v, want absent: fixedPricer has no SourcedPricer capability", v)
	}
	if v, ok := attr(r, "cost.refused"); ok {
		t.Errorf("cost.refused = %v, want absent: nothing here refuses a cost figure", v)
	}
}

// TestEmitEventModelKeyNormalizesGatewayAndDatedIDs (context-guru#1913): a gateway id and a
// dated id of the same model give the same model.key on the emitted request event, because
// proxy.go now fills RequestMeta.ModelKey with accrec.ModelKey (accountant.ModelKeyOf).
func TestEmitEventModelKeyNormalizesGatewayAndDatedIDs(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()

	em1, logger1 := newTestEmitter(t)
	h1, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em1 })
	accPostBody(t, h1, "sess-modelkey-gateway", anthropicRequest("aws/claude-sonnet-4-5"))
	r1 := waitOneRecord(t, logger1)

	em2, logger2 := newTestEmitter(t)
	h2, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em2 })
	accPostBody(t, h2, "sess-modelkey-dated", anthropicRequest("claude-sonnet-4-5-20250929"))
	r2 := waitOneRecord(t, logger2)

	v1, ok1 := attr(r1, "model.key")
	v2, ok2 := attr(r2, "model.key")
	if !ok1 || !ok2 {
		t.Fatalf("model.key present = (%v, %v), want both present", ok1, ok2)
	}
	if v1.AsString() == "" {
		t.Error("model.key is empty, want a real key")
	}
	if v1.AsString() != v2.AsString() {
		t.Errorf("model.key = %q (gateway id) vs %q (dated id), want equal", v1.AsString(), v2.AsString())
	}
}

// TestEmitEventModelKeyAbsentWithNoModelID (context-guru#1913, non-blocking): an empty model id
// gives no model.key on the emitted request event. accountant.ModelKeyOf("") is "", and the
// events module's encodeModelID skips an empty value (never a false empty string).
func TestEmitEventModelKeyAbsentWithNoModelID(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()

	em, logger := newTestEmitter(t)
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })
	accPostBody(t, h, "sess-modelkey-empty", anthropicRequest(""))
	r := waitOneRecord(t, logger)

	if v, ok := attr(r, "model.key"); ok {
		t.Errorf("model.key = %v, want absent for an empty model id", v)
	}
}

// sourcedFixedPricer is fixedPricer plus a fixed SourcedPricer answer, so a test can assert
// cost.provenance actually reaches the wire from a Pricer that has an opinion.
type sourcedFixedPricer struct{ fixedPricer }

func (sourcedFixedPricer) PriceProvenance() string { return "configured" }

// TestEmitEventCostProvenanceFromPriceSource (Sub-plan C10): cost.provenance reaches the wire
// when the configured Pricer implements modelinfo.SourcedPricer.
func TestEmitEventCostProvenanceFromPriceSource(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) {
		o.Events = em
		o.Prices = sourcedFixedPricer{}
	})

	accPost(t, h, "sess-events-cost-provenance")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "cost.provenance"); !ok || v.AsString() != "configured" {
		t.Errorf("cost.provenance = %v (present %v), want \"configured\"", v, ok)
	}
}

// TestEmitEventResponseBlocksEndToEnd (gap 3 fix): a real buffered response with a thinking block
// carries resp.bytes (the body's own size) and resp.blk.thinking (one, the thinking block) on the
// wire.
func TestEmitEventResponseBlocksEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	body := `{"id":"msg_1","type":"message","role":"assistant","content":[
	  {"type":"thinking","thinking":"...","signature":"sig-1"},
	  {"type":"text","text":"ok"}
	],"stop_reason":"end_turn",
	  "usage":{"input_tokens":12,"output_tokens":56,
	    "output_tokens_details":{"thinking_tokens":21}}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-response-blocks")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "resp.bytes"); !ok || v.AsInt64() != int64(len(body)) {
		t.Errorf("resp.bytes = %v (present %v), want %d", v, ok, len(body))
	}
	if v, ok := attr(r, "resp.blk.thinking"); !ok || v.AsInt64() != 1 {
		t.Errorf("resp.blk.thinking = %v (present %v), want 1", v, ok)
	}
}

// TestEmitEventResponseBlocksThinkingRealZeroWithoutThinkingBlock: a plain response with no
// thinking block carries resp.blk.thinking = 0, a real zero, not absent.
func TestEmitEventResponseBlocksThinkingRealZeroWithoutThinkingBlock(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	accPost(t, h, "sess-events-response-blocks-no-thinking")

	r := waitOneRecord(t, logger)
	if v, ok := attr(r, "resp.blk.thinking"); !ok || v.AsInt64() != 0 {
		t.Errorf("resp.blk.thinking = %v (present %v), want a real 0", v, ok)
	}
	if v, ok := attr(r, "resp.bytes"); !ok || v.AsInt64() <= 0 {
		t.Errorf("resp.bytes = %v (present %v), want a positive byte count", v, ok)
	}
}

// TestEmitEventUserHashEndToEnd is context-guru#1908's own regression test: a Claude Code body
// whose metadata.user_id carries an empty account_uuid (real API-key-billed traffic, the issue's
// own finding) must still produce a user_hash on the request record, from the device-id fallback
// (session.UserKey's option 2, the owner's decision on the issue).
func TestEmitEventUserHashEndToEnd(t *testing.T) {
	em, logger := newTestEmitter(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":12,"output_tokens":34}}`)
	}))
	defer up.Close()
	h, _, _ := accHandlerOpts(t, up.URL, "preset: conservative\n", func(o *Options) { o.Events = em })

	body, err := json.Marshal(map[string]any{
		"model":      "aws/claude-sonnet-5",
		"max_tokens": 64,
		"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
		"metadata":   map[string]any{"user_id": `{"account_uuid":"","device_id":"dev-42"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	accPostBody(t, h, "sess-events-user-hash", body)

	r := waitOneRecord(t, logger)
	if _, ok := attr(r, "user_hash"); !ok {
		t.Error(`record is missing "user_hash": an empty account_uuid must still fall back to the device id (context-guru#1908, option 2)`)
	}
}

// newTestEmitterWithThreadKind is newTestEmitter plus cgevents.ThreadKindExtra(), the declaration
// proxyapp/eventsexport.Start makes on a real Emitter (context-guru#1916). A test that checks the
// x.context-guru.thread_kind attribute needs this declared, or WithExtra's own undeclared-key rule
// drops the value silently (events/extravalue.go's own encodeExtraValues).
func newTestEmitterWithThreadKind(t *testing.T) (*acevents.Emitter, *capturingLogger) {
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
	em, err := acevents.New(logger, hasher, producer, cgevents.ThreadKindExtra())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Close)
	return em, logger
}

// TestEmitEventSetsThreadKindExtra checks emitEvent sets x.context-guru.thread_kind (context-
// guru#1916) from c.accThread, for each of the 3 shapes this engine's thread package produces.
func TestEmitEventSetsThreadKindExtra(t *testing.T) {
	cases := []struct {
		name      string
		accThread string
		want      string
	}{
		{"primary thread, host-translated main", "main", cgevents.ThreadKindMain},
		{"agent-header thread", "a:agent-1", cgevents.ThreadKindAgent},
		{"prefix thread", "p:aabbccddeeff", cgevents.ThreadKindPrefix},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			em, logger := newTestEmitterWithThreadKind(t)
			c := openedCapture(em)
			c.accThread = tc.accThread

			c.emitEvent(Usage{}, true)

			rec := onlyRecord(t, logger)
			got, ok := attr(rec, "x.context-guru.thread_kind")
			if !ok {
				t.Fatalf("x.context-guru.thread_kind absent, want %q", tc.want)
			}
			if got.AsString() != tc.want {
				t.Fatalf("x.context-guru.thread_kind = %q, want %q", got.AsString(), tc.want)
			}
		})
	}
}
