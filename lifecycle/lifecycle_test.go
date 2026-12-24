package lifecycle

import (
	"bytes"
	"context"
	"github.com/rossoctl/context-guru/adjudicate"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

func TestCompactionGate(t *testing.T) {
	for _, c := range []struct {
		name          string
		header, agent bool
		n             int
		wantBy        bool
		wantGate      string
	}{
		{"plain request", false, false, 10, false, ""},
		{"header bypass", true, false, 10, true, ""},
		{"header bypass beats a compaction", true, true, 10, true, ""},
		{"compaction detected", false, true, 10, false, GateDetected},
		{"compaction at the limit", false, true, 100, false, GateDetected},
		{"compaction over the limit", false, true, 101, true, GateOversizeBypass},
	} {
		by, gate := CompactionGate(c.header, c.agent, c.n, 100)
		if by != c.wantBy || gate != c.wantGate {
			t.Errorf("%s: got (%v, %q), want (%v, %q)", c.name, by, gate, c.wantBy, c.wantGate)
		}
	}
}

func TestOversizeCompactionLimit(t *testing.T) {
	if OversizeCompactionLimit != 32<<20 {
		t.Fatalf("OversizeCompactionLimit = %d, want 32 MiB", OversizeCompactionLimit)
	}
	if by, gate := CompactionGate(false, true, int(OversizeCompactionLimit), OversizeCompactionLimit); by || gate != GateDetected {
		t.Errorf("at the limit: got (%v, %q), want (false, %q)", by, gate, GateDetected)
	}
	if by, gate := CompactionGate(false, true, int(OversizeCompactionLimit)+1, OversizeCompactionLimit); !by || gate != GateOversizeBypass {
		t.Errorf("over the limit: got (%v, %q), want (true, %q)", by, gate, GateOversizeBypass)
	}
}

func TestObservingAndEnforcing(t *testing.T) {
	if !Observing(components.ModeObserve, false) || Observing(components.ModeObserve, true) || Observing(components.ModeSync, false) {
		t.Error("Observing: only an unbypassed observe request is observed")
	}
	if Enforcing(components.ModeObserve, false) || Enforcing(components.ModeSync, true) || !Enforcing(components.ModeSync, false) {
		t.Error("Enforcing: only an unbypassed non-observe request is rewritten")
	}
}

func TestBilledTokens(t *testing.T) {
	for _, c := range []struct {
		name                                 string
		fresh, cacheRead, cacheWrite, output int64
		want                                 int64
	}{
		{"all zero", 0, 0, 0, 0, 0},
		{"fresh only", 100, 0, 0, 0, 100},
		{"fresh, cache read and cache write sum", 100, 20, 5, 0, 125},
		{"output is excluded", 100, 20, 5, 9000, 125},
	} {
		if got := BilledTokens(c.fresh, c.cacheRead, c.cacheWrite); got != c.want {
			t.Errorf("%s: BilledTokens(%d, %d, %d) = %d, want %d", c.name, c.fresh, c.cacheRead, c.cacheWrite, got, c.want)
		}
	}
}

type fakePricer map[string]modelinfo.Price

func (f fakePricer) Price(_ context.Context, m string) (modelinfo.Price, bool) {
	p, ok := f[m]
	return p, ok
}

func TestRates(t *testing.T) {
	p := fakePricer{"m": {Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25}, "zero": {}}
	ctx := context.Background()
	if got := SelfRates(ctx, p, "m"); got != (components.TokenRates{Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25}) {
		t.Errorf("SelfRates = %+v", got)
	}
	for _, m := range []string{"", "unknown", "zero"} {
		if got := SelfRates(ctx, p, m); got != (components.TokenRates{}) {
			t.Errorf("SelfRates(%q) = %+v, want the zero value (unknown, never free)", m, got)
		}
	}
	if SelfRates(ctx, nil, "m") != (components.TokenRates{}) || RatesFor(ctx, nil) != nil {
		t.Error("a nil pricer gives no rates and no lookup")
	}
	if got := RatesFor(ctx, p)("m"); got.Input != 1 {
		t.Errorf("RatesFor lookup = %+v", got)
	}
}

type plainWindow struct{ w int }

func (p plainWindow) Window(context.Context, string) (int, bool) { return p.w, p.w > 0 }

type exactWindow struct{ w int }

func (e exactWindow) Window(context.Context, string) (int, bool) { return e.w, e.w > 0 }
func (e exactWindow) WindowExact(context.Context, string) (int, bool, bool) {
	return e.w, true, e.w > 0
}
func (e exactWindow) CompactionPoint(context.Context, string) (int, bool) { return 123456, true }

func TestResolveWindow(t *testing.T) {
	ctx := context.Background()
	if w, ex := ResolveWindow(ctx, nil, "m"); w != 0 || ex {
		t.Errorf("nil resolver = (%d, %v)", w, ex)
	}
	if w, ex := ResolveWindow(ctx, plainWindow{200000}, "m"); w != 200000 || ex {
		t.Errorf("a resolver without the exact capability never claims exactness: (%d, %v)", w, ex)
	}
	if w, ex := ResolveWindow(ctx, exactWindow{1000000}, "m"); w != 1000000 || !ex {
		t.Errorf("exact resolver = (%d, %v)", w, ex)
	}
	if w, ex := ResolveWindow(ctx, exactWindow{0}, "m"); w != 0 || ex {
		t.Errorf("unknown = (%d, %v)", w, ex)
	}
}

func TestResolveCompactionPointUsesTheOperatorFigure(t *testing.T) {
	ctx := context.Background()
	got := ResolveCompactionPoint(ctx, exactWindow{1000000}, "claude-opus-5", 1000000)
	if got.Tokens(1000000) != 123456 {
		t.Errorf("operator figure ignored: %d", got.Tokens(1000000))
	}
	if ResolveCompactionPoint(ctx, nil, "claude-opus-5", 1000000).Tokens(1000000) == 123456 {
		t.Error("a nil resolver must not state a figure")
	}
}

func TestRequestOptsCarriesTheSharedFields(t *testing.T) {
	q := Request{Provider: bschemas.Anthropic, API: "a", Body: []byte("b"), Session: "s", Tenant: "t",
		Window: 5, WindowExact: true, CompactionPoint: 7, CompactionPointSource: "measured", CacheMode: "on"}
	o := q.Opts()
	if o.Provider != q.Provider || o.API != "a" || string(o.Body) != "b" || o.Session != "s" || o.Tenant != "t" ||
		o.Window != 5 || !o.WindowExact || o.CompactionPoint != 7 || o.CompactionPointSource != "measured" || o.CacheMode != "on" {
		t.Errorf("Opts lost a field: %+v", o)
	}
	if o.Bypass || o.ThreadOf != nil || o.Mode != "" {
		t.Error("the caller's own fields must stay unset")
	}
}

const toolsBody = `{"model":"m","tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`

func preFor(mode components.Mode, bypassed bool, log *[]string) Pre {
	orig := []byte(toolsBody)
	return Pre{
		Wire: schema.WireFor(string(bschemas.Anthropic), ""), Provider: bschemas.Anthropic, Mode: mode, Bypassed: bypassed,
		Pipe: components.NewPipeline(nil, nil), Store: persists(true), InjectExpand: expand.InjectAlways, Orig: orig,
		MakeThreadOf: func() func(string) thread.Result {
			*log = append(*log, "makeThreadOf")
			return func(s string) thread.Result { *log = append(*log, "threadOf:"+s); return thread.Result{ID: "t1"} }
		},
		RepairExpand: func(b []byte) ([]byte, int) { *log = append(*log, "repair"); return b, 1 },
		OnRepair:     func(int) { *log = append(*log, "onrepair") },
		Apply: func(b []byte, _ func(string) thread.Result) ([]byte, time.Duration, apply.Trace) {
			*log = append(*log, "apply")
			return b, time.Millisecond, apply.Trace{Session: "s"}
		},
		Applied:  func(apply.Trace, time.Duration) { *log = append(*log, "applied") },
		Observed: func(th thread.Result, tr apply.Trace, _ time.Duration) { *log = append(*log, "observed:"+th.ID) },
		Arrive:   func(s, th string) { *log = append(*log, "arrive:"+s+"/"+th) },
		Settled:  func(apply.Trace, time.Duration) { *log = append(*log, "settled") },
		ToolDefer: func(_ *apply.Trace, _ thread.Result, b []byte) []byte {
			*log = append(*log, "defer")
			return b
		},
		Done: func(_ thread.Result, _ []byte, _ apply.Trace) { *log = append(*log, "done") },
	}
}

type persists bool

func (p persists) Persists() bool { return bool(p) }

func join(l []string) string {
	var b bytes.Buffer
	for i, s := range l {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(s)
	}
	return b.String()
}

func TestPrepareOrder(t *testing.T) {
	var log []string
	out := Prepare(preFor(components.ModeSync, false, &log))
	// The thread comes from apply when it resolved it; here the fake apply did not, so Prepare resolves it.
	want := "repair onrepair makeThreadOf apply applied threadOf:s observed:t1 arrive:s/t1 settled defer done"
	if got := join(log); got != want {
		t.Fatalf("order\n got %s\nwant %s", got, want)
	}
	if out.Panic != nil || out.ThreadID != "t1" || out.Trace.Session != "s" || out.Added != time.Millisecond {
		t.Errorf("result: %+v", out)
	}
	if !expand.HasTool(schema.WireFor(string(bschemas.Anthropic), ""), out.Body) {
		t.Error("the expand tool was not injected")
	}
	if string(out.PreBody) != toolsBody {
		t.Error("PreBody must be the body the pipeline received")
	}
}

func TestPrepareDoesNotRewriteInObserveOrBypass(t *testing.T) {
	for _, c := range []struct {
		mode     components.Mode
		bypassed bool
	}{{components.ModeObserve, false}, {components.ModeSync, true}} {
		var log []string
		out := Prepare(preFor(c.mode, c.bypassed, &log))
		want := "makeThreadOf apply applied threadOf:s observed:t1 arrive:s/t1 settled done"
		if got := join(log); got != want {
			t.Errorf("%v bypass=%v: order\n got %s\nwant %s", c.mode, c.bypassed, got, want)
		}
		if string(out.Body) != toolsBody {
			t.Errorf("%v bypass=%v: the body must stay byte-identical", c.mode, c.bypassed)
		}
	}
}

func TestPrepareUsesTheThreadApplyResolved(t *testing.T) {
	var log []string
	p := preFor(components.ModeSync, false, &log)
	p.Apply = func(b []byte, _ func(string) thread.Result) ([]byte, time.Duration, apply.Trace) {
		return b, 0, apply.Trace{Session: "s", Thread: thread.Result{ID: "fromapply"}, ThreadResolved: true}
	}
	out := Prepare(p)
	if out.ThreadID != "fromapply" || bytes.Contains([]byte(join(log)), []byte("threadOf")) {
		t.Errorf("thread %q, log %s", out.ThreadID, join(log))
	}
}

func TestPrepareFailsOpenOnAPanic(t *testing.T) {
	for _, stage := range []string{"repair", "apply", "observed", "arrive", "defer"} {
		var log []string
		p := preFor(components.ModeSync, false, &log)
		boom := func() { panic("boom") }
		switch stage {
		case "repair":
			p.RepairExpand = func([]byte) ([]byte, int) { boom(); return nil, 0 }
		case "apply":
			p.Apply = func([]byte, func(string) thread.Result) ([]byte, time.Duration, apply.Trace) {
				boom()
				return nil, 0, apply.Trace{}
			}
		case "observed":
			p.Observed = func(thread.Result, apply.Trace, time.Duration) { boom() }
		case "arrive":
			p.Arrive = func(string, string) { boom() }
		case "defer":
			p.ToolDefer = func(*apply.Trace, thread.Result, []byte) []byte { boom(); return nil }
		}
		out := Prepare(p)
		if out.Panic == nil || string(out.Body) != toolsBody {
			t.Errorf("%s: panic=%v body=%q, want the original body", stage, out.Panic, out.Body)
		}
	}
}

func TestInjectGates(t *testing.T) {
	wire := schema.WireFor(string(bschemas.Anthropic), "")
	pipe := components.NewPipeline(nil, nil)
	b := []byte(toolsBody)
	// Auto injects only when the pipeline can mint a marker; this pipeline has no offload.
	if out := Inject(wire, bschemas.Anthropic, pipe, expand.InjectAuto, true, b); !bytes.Equal(out, b) {
		t.Error("auto must not inject for a pipeline without an offload")
	}
	if out := Inject(wire, bschemas.Anthropic, pipe, expand.InjectAlways, true, b); !expand.HasTool(wire, out) {
		t.Error("always must inject")
	}
	if out := Inject(wire, bschemas.Anthropic, pipe, expand.InjectNever, true, b); !bytes.Equal(out, b) {
		t.Error("never must not inject")
	}
}

// sweepComp stands in for extract_llm_sweep: the adjudication tool goes in for a pipeline that has it.
type sweepComp struct{}

func (sweepComp) Name() string                 { return "extract_llm_sweep" }
func (sweepComp) Enabled(*components.Ctx) bool { return true }

// The adjudication tool goes into the forwarded body by default, and not when the host turns it off.
func TestPrepareAdjudicationSwitch(t *testing.T) {
	for _, c := range []struct {
		name string
		mode string
		want bool
	}{
		{"default", "", true},
		{"auto", adjudicate.InjectAuto, true},
		{"never", adjudicate.InjectNever, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var log []string
			p := preFor(components.ModeSync, false, &log)
			p.Pipe = components.NewPipeline([]components.Component{sweepComp{}}, nil)
			p.InjectExpand = expand.InjectNever
			p.InjectAdjudicate = c.mode
			out := Prepare(p)
			if got := adjudicate.HasTool(p.Wire, out.Body); got != c.want {
				t.Fatalf("tool in body = %v, want %v: %s", got, c.want, out.Body)
			}
		})
	}
}

func newStore() store.Store { return store.NewMemory(store.Options{}) }

func billedOf(st store.Store, key string) string {
	b, _ := st.Get(key)
	return string(b)
}

func TestFinishOrderAndBilledInput(t *testing.T) {
	st := newStore()
	var log []string
	Finish(Fin{
		Store: st, Mode: components.ModeSync, Session: "s", ThreadID: "t1", UsageOK: true, Billed: 1234,
		Touch:  func() { log = append(log, "touch") },
		Ledger: func() { log = append(log, "ledger") },
	})
	if got := join(log); got != "touch ledger" {
		t.Errorf("order: %s", got)
	}
	if billedOf(st, store.BilledPrefix+"s") != "1234" {
		t.Error("the session's billed input was not kept")
	}
	if billedOf(st, store.BilledThreadPrefix+thread.Key("s", "t1")) != "1234" {
		t.Error("the thread's billed input was not kept under thread.Key(session, thread)")
	}
}

func TestFinishKeepsThePreviousFigureWithoutUsage(t *testing.T) {
	st := newStore()
	apply.RecordBilledInput(st, "s", 99)
	ran := false
	Finish(Fin{Store: st, Session: "s", ThreadID: "t1", UsageOK: false, Billed: 777, Touch: func() { ran = true }})
	if billedOf(st, store.BilledPrefix+"s") != "99" {
		t.Error("a response without usage must leave the previous figure")
	}
	if !ran {
		t.Error("Touch runs whether or not usage is OK")
	}
}

func TestFinishObserveWritesTheShadowStore(t *testing.T) {
	live, shadow := newStore(), newStore()
	Finish(Fin{
		Store: live, Shadow: shadow, Mode: components.ModeObserve, Session: "", ThreadID: thread.Primary,
		UsageOK: true, Billed: 500, RatioTokens: 30, RatioBytes: 60,
		ObserveSession: func() string { return "sid" },
		ObserveThread:  func(string) thread.Result { return thread.Result{ID: "obs"} },
	})
	if billedOf(shadow, store.BilledPrefix+"sid") != "500" {
		t.Error("shadow session record missing")
	}
	if billedOf(shadow, store.BilledThreadPrefix+thread.Key("sid", "obs")) != "500" {
		t.Error("shadow thread record must use the resolved observe thread")
	}
	if billedOf(shadow, store.RatioThreadPrefix+thread.Key("sid", "obs")) != "30:60" {
		t.Error("shadow thread ratio missing: observe mode would keep the table")
	}
	if billedOf(live, store.BilledPrefix+"sid") != "" {
		t.Error("the live store must stay clean in observe mode")
	}
	// Without an ObserveThread the shadow thread record falls back to Fin.ThreadID.
	shadow3 := newStore()
	Finish(Fin{Store: live, Shadow: shadow3, Mode: components.ModeObserve, ThreadID: "fallback", UsageOK: true, Billed: 9,
		ObserveSession: func() string { return "sid" }})
	if billedOf(shadow3, store.BilledThreadPrefix+thread.Key("sid", "fallback")) != "9" {
		t.Error("with no ObserveThread the shadow thread record must use Fin.ThreadID")
	}
	// An enforcing request never writes the shadow store.
	shadow2 := newStore()
	Finish(Fin{Store: live, Shadow: shadow2, Mode: components.ModeSync, Session: "s", ThreadID: "m", UsageOK: true, Billed: 1,
		ObserveSession: func() string { return "sid" }})
	if billedOf(shadow2, store.BilledPrefix+"sid") != "" {
		t.Error("shadow written outside observe mode")
	}
}

// The order of side effects is the contract. These three pins each fail when two steps swap.

func TestPrepareOrderPinsThreadFallbackAfterTheApplyNotes(t *testing.T) {
	var log []string
	Prepare(preFor(components.ModeSync, false, &log))
	if i, j := index(log, "applied"), index(log, "threadOf:s"); i < 0 || j < 0 || i > j {
		t.Errorf("the thread fallback must run after the latency and trace notes: %s", join(log))
	}
}

func TestPrepareOrderPinsMakeThreadOfAfterRepairBeforeApply(t *testing.T) {
	var log []string
	Prepare(preFor(components.ModeSync, false, &log))
	r, m, a := index(log, "repair"), index(log, "makeThreadOf"), index(log, "apply")
	if r < 0 || !(r < m && m < a) {
		t.Errorf("makeThreadOf must run after repair and before apply: %s", join(log))
	}
}

func index(l []string, s string) int {
	for i, v := range l {
		if v == s {
			return i
		}
	}
	return -1
}

func TestFinishOrderPinsCountersBeforeBilledInput(t *testing.T) {
	st := newStore()
	var log []string
	Finish(Fin{
		Store: st, Session: "s", ThreadID: "t1", UsageOK: true, Billed: 10,
		Touch:  func() { log = append(log, "touch") },
		Ledger: func() { log = append(log, "ledger") },
		Counters: func() {
			if billedOf(st, store.BilledPrefix+"s") != "" {
				log = append(log, "counters-after-billed")
			}
			log = append(log, "counters")
		},
	})
	if got := join(log); got != "touch ledger counters" {
		t.Errorf("the counters run after the ledger and before the billed-input writes: %s", got)
	}
}

func TestRatesCarryTheTiers(t *testing.T) {
	p := modelinfo.Price{Input: 5, Output: 30, CacheRead: 0.5, CacheWrite: 6.25}.WithTiers("gpt-5.6")
	got := RatesOf(p)
	if line, ok := got.LineBelow(300_000); !ok || line != 272_000 {
		t.Fatalf("line = %d %v", line, ok)
	}
	if r := got.At(300_000); r.Input != 10 || r.CacheRead != 1 || r.Output != 45 {
		t.Fatalf("rates above the line = %+v", r)
	}
	if _, ok := RatesOf(modelinfo.Price{Input: 5, Output: 30}).LineBelow(900_000); ok {
		t.Fatal("a flat price has no line")
	}
}

// TokenRates.At and Price.At pick the same tier on every prompt size, the lines and just either side.
func TestRatesAtMatchesPriceAt(t *testing.T) {
	for _, m := range []string{"gpt-5.6", "claude-haiku-5-5", "claude-sonnet-5-5"} {
		p := modelinfo.Price{Input: 5, Output: 30, CacheRead: 0.5, CacheWrite: 6.25}.WithTiers(m)
		r := RatesOf(p)
		for _, n := range []int64{0, 1, 99_999, 100_000, 100_001, 271_999, 272_000, 272_001, 1_000_000} {
			q := p.At(n)
			want := components.TokenRates{Input: q.Input, Output: q.Output, CacheRead: q.CacheRead, CacheWrite: q.CacheWrite}
			if got := r.At(n); got != want {
				t.Fatalf("%s at %d: %+v, want %+v", m, n, got, want)
			}
		}
	}
}

// #1510: a panic in one step after the response costs that step only. Every later step still runs.
func TestFinishRunsLaterStepsAfterAPanic(t *testing.T) {
	for _, panicIn := range []string{"touch", "ledger", "counters"} {
		t.Run(panicIn, func(t *testing.T) {
			ran := map[string]bool{}
			step := func(name string) func() {
				return func() {
					ran[name] = true
					if name == panicIn {
						panic("boom " + name)
					}
				}
			}
			Finish(Fin{Store: store.NewMemory(store.Options{}), Session: "s", ThreadID: "t", UsageOK: true, Billed: 7,
				Touch: step("touch"), Ledger: step("ledger"), Counters: step("counters")})
			for _, n := range []string{"touch", "ledger", "counters"} {
				if !ran[n] {
					t.Errorf("step %s did not run after a panic in %s", n, panicIn)
				}
			}
		})
	}
}

// The thread's request ratio is kept for its next turn (#1533), only on a response with usage, and only when
// the host has one.
func TestFinishKeepsTheRequestRatioForTheNextTurn(t *testing.T) {
	st := newStore()
	key := store.RatioThreadPrefix + thread.Key("s", "t1")
	Finish(Fin{Store: st, Session: "s", ThreadID: "t1", UsageOK: true, Billed: 100, RatioTokens: 3000, RatioBytes: 6000})
	if got := billedOf(st, key); got != "3000:6000" {
		t.Fatalf("ratio = %q, want 3000:6000", got)
	}
	Finish(Fin{Store: st, Session: "s", ThreadID: "t1", UsageOK: true, Billed: 100}) // a host with no ratio
	Finish(Fin{Store: st, Session: "s", ThreadID: "t1", UsageOK: false, Billed: 100, RatioTokens: 1, RatioBytes: 2})
	if got := billedOf(st, key); got != "3000:6000" {
		t.Fatalf("ratio = %q, want the last known one to stay", got)
	}
}

const offerBody = `{"model":"claude-opus-5-5","thinking":{"type":"adaptive"},"messages":[` +
	`{"role":"user","content":"task"},` +
	`{"role":"assistant","content":[{"type":"text","text":"Switch to low? [cg:effort-offer=low]"}]},` +
	`{"role":"user","content":[{"type":"text","text":"yes"}]}]}`

// The effort offer runs last, after Done, and only when the config turns it on and the host
// rewrites the request.
func TestPrepareEffortOffer(t *testing.T) {
	for _, c := range []struct {
		name     string
		on       bool
		mode     components.Mode
		bypassed bool
		want     int
	}{
		{"on", true, components.ModeSync, false, 1},
		{"off by default", false, components.ModeSync, false, 0},
		{"observe mode", true, components.ModeObserve, false, 0},
		{"bypassed", true, components.ModeSync, true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var log []string
			p := preFor(c.mode, c.bypassed, &log)
			p.Orig = []byte(offerBody)
			p.InjectExpand = expand.InjectNever
			p.Pipe = components.NewPipeline(nil, nil)
			p.Pipe.SetEffortOffer(c.on)
			var doneBody []byte
			p.Done = func(_ thread.Result, b []byte, _ apply.Trace) { doneBody = b }
			out := Prepare(p)
			if out.EffortOffer.Applied != c.want {
				t.Fatalf("applied = %d, want %d", out.EffortOffer.Applied, c.want)
			}
			if c.want == 0 {
				if string(out.Body) != offerBody {
					t.Fatal("the body must stay byte-identical")
				}
				return
			}
			if !bytes.Contains(out.Body, []byte(`"output_config":{"effort":"low"}`)) {
				t.Fatalf("no marker in %s", out.Body)
			}
			if string(doneBody) != offerBody {
				t.Fatalf("Done saw the marker: %s", doneBody)
			}
		})
	}
}

// anyRefused is a store that says the upstream refused a marker on every thread.
type anyRefused struct{}

func (anyRefused) Get(string) ([]byte, bool) { return []byte{1}, true }
func (anyRefused) Put(string, []byte)        {}

// After the upstream refused a marker on a thread, Prepare inserts none there. Without a refusal
// the step gives back the body from before it.
func TestPrepareEffortOfferStopsAfterARefusal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store effortoffer.KV
		want  int
	}{
		{"no refusal on record", nil, 1},
		{"a refusal on record", anyRefused{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			p := preFor(components.ModeSync, false, &log)
			p.Orig = []byte(offerBody)
			p.InjectExpand = expand.InjectNever
			p.Pipe = components.NewPipeline(nil, nil)
			p.Pipe.SetEffortOffer(true)
			p.EffortStore = tc.store
			out := Prepare(p)
			if out.EffortOffer.Applied != tc.want {
				t.Fatalf("applied = %d, want %d", out.EffortOffer.Applied, tc.want)
			}
			if tc.want == 1 && string(out.BeforeEffort) != offerBody {
				t.Fatalf("BeforeEffort = %s", out.BeforeEffort)
			}
			if tc.want == 0 && (out.BeforeEffort != nil || string(out.Body) != offerBody) {
				t.Fatal("the body must stay byte-identical, with no BeforeEffort")
			}
		})
	}
}

// Each host gate vetoes the effort step. A nil gate keeps today's behavior. The gate for the body
// write runs after Done, so a host can note there whether its write took effect.
func TestPrepareEffortOfferHostGates(t *testing.T) {
	yes, no := func() bool { return true }, func() bool { return false }
	for _, tc := range []struct {
		name            string
		canResend, done func() bool
		want            int
	}{
		{"no gates", nil, nil, 1},
		{"both say yes", yes, yes, 1},
		{"cannot resend", no, yes, 0},
		{"body write not applied", yes, no, 0},
		{"both veto", no, no, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			p := preFor(components.ModeSync, false, &log)
			p.Orig = []byte(offerBody)
			p.InjectExpand = expand.InjectNever
			p.Pipe = components.NewPipeline(nil, nil)
			p.Pipe.SetEffortOffer(true)
			p.EffortCanResend, p.EffortBodyApplied = tc.canResend, tc.done
			out := Prepare(p)
			if out.EffortOffer.Applied != tc.want {
				t.Fatalf("applied = %d, want %d", out.EffortOffer.Applied, tc.want)
			}
			if tc.want == 0 && (out.BeforeEffort != nil || string(out.Body) != offerBody) {
				t.Fatal("a veto must leave the body byte-identical, with no BeforeEffort")
			}
		})
	}
}

// The body-applied gate runs after Done, and the can-resend gate before any content is read.
func TestPrepareEffortOfferGateOrder(t *testing.T) {
	var order []string
	var log []string
	p := preFor(components.ModeSync, false, &log)
	p.Orig = []byte(offerBody)
	p.InjectExpand = expand.InjectNever
	p.Pipe = components.NewPipeline(nil, nil)
	p.Pipe.SetEffortOffer(true)
	p.Done = func(thread.Result, []byte, apply.Trace) { order = append(order, "done") }
	p.EffortCanResend = func() bool { order = append(order, "resend"); return true }
	p.EffortBodyApplied = func() bool { order = append(order, "applied"); return true }
	Prepare(p)
	if got := strings.Join(order, ","); got != "done,resend,applied" {
		t.Fatalf("order = %s", got)
	}
}
