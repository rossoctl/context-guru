package proxy

import (
	"context"
	"fmt"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/thread"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cachecause"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/dash"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/metrics"
	"github.com/rossoctl/context-guru/store"
)

type accTap struct {
	mu  sync.Mutex
	evs []dash.Event
}

func (c *accTap) add(e *dash.Event) { c.mu.Lock(); c.evs = append(c.evs, *e); c.mu.Unlock() }
func (c *accTap) all() []dash.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]dash.Event(nil), c.evs...)
}

// waitAll waits until the tap holds n events and returns them. The writer counts a batch as
// written before it calls Tap, so waitForRows alone can return before the tap has the event.
func (c *accTap) waitAll(t *testing.T, n int) []dash.Event {
	t.Helper()
	testutil.WaitForState(t, fmt.Sprintf("%d events on the tap", n),
		func() bool { return len(c.all()) >= n },
		func() string { return fmt.Sprintf("%d events on the tap", len(c.all())) })
	return c.all()
}

func accHandler(t *testing.T, up string) (*Handler, *dash.Recorder, *accTap) {
	t.Helper()
	return accHandlerYAML(t, up, "preset: conservative\n")
}

// accHandlerYAML is accHandler with the config document spelled out.
func accHandlerYAML(t *testing.T, up, yaml string) (*Handler, *dash.Recorder, *accTap) {
	t.Helper()
	return accHandlerOpts(t, up, yaml, nil)
}

// accHandlerOpts is accHandlerYAML with a hook that edits the handler options before New.
func accHandlerOpts(t *testing.T, up, yaml string, edit func(*Options)) (*Handler, *dash.Recorder, *accTap) {
	t.Helper()
	cfg, err := config.LoadBytes([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	agg := metrics.NewAggregator()
	pipe, err := cfg.Build(agg)
	if err != nil {
		t.Fatal(err)
	}
	tap := &accTap{}
	rec, err := dash.NewRecorder(dash.Options{DBPath: filepath.Join(t.TempDir(), "d.db"),
		BatchSize: 1, FlushInterval: time.Millisecond, Tap: tap.add})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rec.Close() })
	opts := Options{
		AnthropicUpstream: up, OpenAIUpstream: up, Preset: cfg.Preset,
		Dashboard: rec, Prices: fixedPricer{},
	}
	if edit != nil {
		edit(&opts)
	}
	h := New(pipe, store.NewMemory(store.Options{}), agg, opts)
	t.Cleanup(h.Close)
	return h, rec, tap
}

func accPost(t *testing.T, h *Handler, session string) {
	t.Helper()
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages",
		strings.NewReader(string(anthropicRequest("aws/claude-sonnet-5"))))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-context-guru-session", session)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestNoUsageMeansNoAccountantResult(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
	}))
	defer up.Close()
	h, _, tap := accHandler(t, up.URL)
	accPost(t, h, "sess-err")
	for _, e := range tap.waitAll(t, 1) {
		if e.HasAccountant() {
			t.Error("an event without usage carries an accountant result")
		}
	}
}

// accRunUsage posts two requests through a fake upstream that reports the given prompt usage and
// returns the second recorded event and the byte length of the body the upstream received.
func accRunUsage(t *testing.T, in, cr, cw int) ([]dash.Event, int) {
	evs, fwd := accRunUsageBody(t, in, cr, cw)
	return evs, len(fwd)
}

// accRunUsageBody is accRunUsage returning the forwarded body itself.
func accRunUsageBody(t *testing.T, in, cr, cw int) ([]dash.Event, []byte) {
	t.Helper()
	var fwd atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fwd.Store(b)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant",
		  "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		  "usage":{"input_tokens":%d,"output_tokens":34,
		           "cache_read_input_tokens":%d,"cache_creation_input_tokens":%d}}`, in, cr, cw)
	}))
	defer up.Close()
	h, _, tap := accHandler(t, up.URL)
	// Two requests: the first has no previous request to classify cache breaks against, so the
	// library leaves it with an unpriced "penalty_unknown" and the event keeps its legacy figures.
	accPost(t, h, "sess-cf")
	accPost(t, h, "sess-cf")
	b, _ := fwd.Load().([]byte)
	return tap.waitAll(t, 2)[1:], b
}

// costOnlyOf prices a copy of a recorded event with Event.Price alone: its cost and no saving,
// which is what an event the accountant library could not price carries.
func costOnlyOf(e dash.Event) dash.Event {
	e.Components = append([]dash.CompRow(nil), e.Components...)
	p, _ := fixedPricer{}.Price(context.Background(), e.Model)
	e.Price(p, true)
	return e
}

func extractRow(t *testing.T, e dash.Event) dash.CompRow {
	t.Helper()
	for _, c := range e.Components {
		if c.Component == "extract" {
			return c
		}
	}
	t.Fatal("no extract row")
	return dash.CompRow{}
}

// A usage consistent with the forwarded body: 70 tokens over the ~490 message bytes of the forwarded
// body, ~0.14 token per byte (real traffic is 0.25-0.33; what matters is that the usage bills the
// forwarded body, not a different one). Hand derivation of the extract figure:
//
//	positions    = the body's tools, system and messages elements (proxy accBodies); here only
//	               messages, so the envelope (model, max_tokens) is in no position
//	fwdBytes     = sum of the forwarded message elements' bytes
//	removed      = client message bytes - forwarded message bytes (one tool_result rewritten)
//	usage        = 20 input + 50 cache write = 70 tokens
//	ratio        = 70 tokens / fwdBytes                      (the library's bytes-to-tokens ratio)
//	saved tokens = floor(before*70/fwdBytes) - floor(after*70/fwdBytes), in the Input tier: the
//	               removed span was never cached (no previous request cached it). The request has no
//	               cache_control mark, so the provider caches nothing the client asked for and the
//	               library prices the removed span at the read tier (accountant#24)
//	SavedUSD     = saved tokens * 2e-7                       (fixedPricer CacheRead rate)
//
// The op sizes are wire bytes, so the derivation is exact up to the two floors (1 token).
// It runs through the real proxy path, and the Result must carry no failed check: before the op
// sizes were wire bytes, the sum check failed on every request (M1).
func TestRealisticUsageMatchesHandDerivation(t *testing.T) {
	evs, fwd := accRunUsageBody(t, 20, 0, 50)
	if len(evs) != 1 {
		t.Fatalf("events = %d", len(evs))
	}
	e := evs[0]
	r, ok := e.AccountantResult()
	if !ok || len(r.Checks) != 0 {
		t.Fatalf("Result attached %v, checks %+v: the real path must pass every library check", ok, r.Checks)
	}
	if fb := e.AccountantFallback(); fb != "" {
		t.Fatalf("the override must apply, fell back: %s", fb)
	}
	if e.AccFallback != "" {
		t.Fatalf("a priced request stored acc_fallback %q, want none", e.AccFallback)
	}
	msgBytes := func(b []byte) int {
		n := 0
		for _, m := range gjson.GetBytes(b, "messages").Array() {
			n += len(m.Raw)
		}
		return n
	}
	client, fb := msgBytes(anthropicRequest("aws/claude-sonnet-5")), msgBytes(fwd)
	want := float64((client-fb)*70/fb) * 2e-7
	got := extractRow(t, e).SavedUSD
	if math.Abs(got-want) > 2*2e-6 {
		t.Fatalf("extract SavedUSD = %v, hand-derived %v (client %d forwarded %d message bytes)", got, want, client, fb)
	}
	t.Logf("library %v hand %v", got, want)
}

// Usage far from the body's size: 10,512 prompt tokens for a few-hundred-byte forwarded body, 21
// tokens per byte. The library refuses it with the ratio_range check before it prices anything
// (accountant#28), so PriceMode books no saving and the event keeps the legacy figures. The reason
// is "unpriced": the Result is built, its checks name why. FallbackImplausibleSize is the second
// line of defence for a Result that passes every check (dash/accountant_switch_test.go).
func TestAbsurdUsageBooksNoSaving(t *testing.T) {
	cfs, _ := accRunUsage(t, 12, 9000, 1500)
	if got := extractRow(t, cfs[0]).SavedUSD; got != 0 || cfs[0].BaselineCostUSD != cfs[0].CostUSD {
		t.Fatalf("absurd usage booked a saving: component %v, baseline %v, cost %v",
			got, cfs[0].BaselineCostUSD, cfs[0].CostUSD)
	}
	r, ok := cfs[0].AccountantResult()
	if !ok {
		t.Fatal("the Result was not attached")
	}
	found := false
	for _, c := range r.Checks {
		found = found || c.Check == "ratio_range"
	}
	if !found {
		t.Fatalf("checks %+v, want a failed ratio_range", r.Checks)
	}
	if fb := cfs[0].AccountantFallback(); fb != dash.FallbackUnpriced {
		t.Fatalf("fallback reason %q, want %q", fb, dash.FallbackUnpriced)
	}
}

// The tracker does not need a dashboard (#1451): the accountant runs on every request, and the dashboard only stores
// and shows the Result.
func TestNoDashboardStillBuildsTheTracker(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	h := New(nil, store.NewMemory(store.Options{}), nil, Options{AnthropicUpstream: up.URL, Prices: fixedPricer{}})
	defer h.Close()
	if h.savings == nil {
		t.Error("a handler without a dashboard built no savings tracker")
	}
	hd, _, _ := accHandler(t, up.URL)
	if hd.savings == nil {
		t.Error("a handler with a dashboard must build the tracker")
	}
}

// TestAccCaptureMarksAHostedLeanCaptureHosted is the regression test for round-1 review of #1917:
// accCapture (the lean capture a hosted proxy with no recorder runs the accountant on, #1451) must
// set hosted the same way newCapture does, or a hosted server with the dashboard off sends its OWN
// zone as time.tz_offset_min (accrec.TZOffsetMin(c.start, !c.hosted) would see local=true).
func TestAccCaptureMarksAHostedLeanCaptureHosted(t *testing.T) {
	h := &Handler{opts: Options{Tenants: &TenantSource{}, Prices: fixedPricer{}}, savings: newSavingsTracker()}
	c := h.accCapture(nil, time.Now(), "anthropic", "/v1/messages", &Tenancy{}, agent.Client{}, "proj")
	if c == nil {
		t.Fatal("accCapture returned nil")
	}
	if !c.hosted {
		t.Fatal("a hosted deployment's lean capture must carry hosted=true, the same rule as newCapture")
	}
}

// A panic in the savings begin (a hostile body) is recovered: the record is dropped, the figure is lost, and the
// caller goes on (issue #918).
func TestAccBeginRecoversAndDrops(t *testing.T) {
	s := newSavingsTracker()
	s.Trackers = nil // BeginRequest on a nil Trackers panics
	c := &capture{savings: s}
	c.accBegin(accountant.RequestMeta{RequestID: "r1", Session: "s"}, benchBody())
	c.accEnd(thread.Result{ID: thread.Primary}, benchBody(), nil)
	c.accWait()
	if c.accReq != nil {
		t.Error("a panicked begin left a record")
	}
}

// The panic must not lose the request: the handler forwards it, and the event books no saving.
func TestAHostileBodyPanicInAccBeginStillForwardsTheRequest(t *testing.T) {
	var got int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got++
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer up.Close()
	h, _, _ := accHandler(t, up.URL)
	h.savings.Trackers = nil
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(string(anthropicRequest("aws/claude-sonnet-5"))))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-context-guru-session", "sess-panic")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || got != 1 {
		t.Errorf("status %d, upstream calls %d, want 200 and 1", resp.StatusCode, got)
	}
}

// accEndNow copies the reason the Recorder gives into the capture, and leaves the field alone when there is none.
func TestAccEndNowCopiesTheNoResultReason(t *testing.T) {
	body := []byte(`{"model":"m","tools":[{"name":"b","defer_loading":true}],"messages":[{"role":"user","content":"hi"}]}`)
	run := func(preDefer []byte) *capture {
		c := &capture{savings: newSavingsTracker(), accPreDefer: preDefer, accClient: body}
		c.accMeta = accountant.RequestMeta{RequestID: "r1", Session: "s"}
		c.accReq = c.savings.begin(c.accMeta, body)
		c.accEndNow(thread.Result{ID: thread.Primary}, body, nil)
		return c
	}
	if c := run([]byte(`{}`)); c.accNoResult != accDeferralUnplaced {
		t.Errorf("an unplaced deferral: accNoResult = %q, want %q", c.accNoResult, accDeferralUnplaced)
	}
	if c := run(nil); c.accNoResult != "" {
		t.Errorf("no deferral: accNoResult = %q, want none", c.accNoResult)
	}
}

// TestFinishAccountantHostMissReasonDashboardOff (issue #1912) drives attributeHostMissReason
// directly -- the method finishAccountant calls on the dashboard-off path -- across one thread's
// own requests, and checks c.accHostMissReason reaches each of the four declared values plus "" on
// a hit, the same matrix cachecause/history_test.go checks at the library level, now through the
// proxy's own capture fields and its one shared cachecause.History (c.savings.missHist).
func TestFinishAccountantHostMissReasonDashboardOff(t *testing.T) {
	savings := newSavingsTracker()
	const ttlMs = int64(300_000) // Anthropic's 5-minute default entry lifetime (apply.BilledLifetimeMs)
	base := time.UnixMilli(1_700_000_000_000)

	step := func(tsOffsetMs int64, bypassed bool, cacheRead, cacheWrite int64) string {
		c := &capture{
			savings: savings, provider: "anthropic", model: "claude-3",
			accMeta: accountant.RequestMeta{Session: "sess-miss-reason"}, accThread: "main",
			start: base.Add(time.Duration(tsOffsetMs) * time.Millisecond),
			trace: apply.Trace{Bypassed: bypassed, Messages: 5}, status: 200,
		}
		c.attributeHostMissReason(Usage{CacheRead: cacheRead, CacheWrite: cacheWrite}, true)
		return c.accHostMissReason
	}

	if got := step(0, false, 0, 100); got != cachecause.CacheColdStart {
		t.Errorf("1st request: accHostMissReason = %q, want %q", got, cachecause.CacheColdStart)
	}
	if got := step(ttlMs+1, false, 0, 100); got != cachecause.CacheTTLExpiry {
		t.Errorf("2nd request (past the TTL): accHostMissReason = %q, want %q", got, cachecause.CacheTTLExpiry)
	}
	third := ttlMs + 1 + ttlMs/2
	if got := step(third, true, 0, 100); got != cachecause.CachePrefixChange {
		t.Errorf("3rd request (bypass flip): accHostMissReason = %q, want %q", got, cachecause.CachePrefixChange)
	}
	fourth := third + ttlMs/2
	if got := step(fourth, true, 0, 100); got != cachecause.CacheUnknown {
		t.Errorf("4th request (no flip, still a miss): accHostMissReason = %q, want %q", got, cachecause.CacheUnknown)
	}
	if got := step(fourth+1_000, true, 500, 0); got != "" {
		t.Errorf("5th request (a hit): accHostMissReason = %q, want \"\" (no attribute)", got)
	}
}

// TestFinishAccountantHostMissReasonDashboardOffNilSafe checks the nil guards
// attributeHostMissReason needs for the same reasons every other accountant step does (#1504): a
// nil capture, a capture with no savings tracker, and one whose tracker predates missHist.
func TestFinishAccountantHostMissReasonDashboardOffNilSafe(t *testing.T) {
	var nilC *capture
	nilC.attributeHostMissReason(Usage{}, true) // must not panic

	bare := &capture{}
	bare.attributeHostMissReason(Usage{}, true) // savings is nil
	if bare.accHostMissReason != "" {
		t.Errorf("accHostMissReason = %q, want \"\" with no savings tracker", bare.accHostMissReason)
	}

	noHist := &capture{savings: &savingsTracker{}} // missHist left at its zero value, nil
	noHist.attributeHostMissReason(Usage{}, true)
	if noHist.accHostMissReason != "" {
		t.Errorf("accHostMissReason = %q, want \"\" with no history store", noHist.accHostMissReason)
	}
}
