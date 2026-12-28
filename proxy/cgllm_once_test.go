package proxy

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/dash"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/thread"
)

// A model call of context-guru is booked twice, on purpose: as an accountant spend op (#1870), and in the request's
// own sink, which the dashboard stores as cg_llm_cost_usd. The dashboard must take the cost off the saving once.
//
// It does, because the spend is outside the figure's delta: accountant.Figure books the usage of a spend call in
// USDFigure.CallUSD, "a separate bill ... in neither DeltaUSD nor TotalUSD" (accountant internal/engine/usd.go).
// The dashboard sets baseline = cost + DeltaUSD, so the baseline holds no call cost, and NetSavedUSD, the Overview
// net and the fallback figure each subtract cg_llm_cost_usd one time. Tool deferral is the one spend the dashboard
// subtracts by hand, because it sits on a component row. If the accountant ever moved call spends into DeltaUSD,
// these tests would fail: the cost would come off twice.
func TestSummarizerCostComesOffTheSavingOnceEndToEnd(t *testing.T) {
	cheap, cheapCalls := fakeCheapModel(t, 10_000, 2_000)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":%d,"output_tokens":34}}`, len(b)/4)
	}))
	defer up.Close()
	h, rec := cgLLMHandler(t, up.URL, cheap.URL, "m")
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()
	postChat(t, srv, "sess-once")
	waitForRows(t, rec, 1)
	testutil.WaitFor(t, "the summarizer to call the cheap model", func() bool { return cheapCalls.Load() > 0 })
	if !offload.WaitForAllSummariesForTest(30 * time.Second) {
		t.Fatal("no summary")
	}
	postChat(t, srv, "sess-once")
	waitForRows(t, rec, 2)
	page, err := rec.DB().Requests(dash.Filter{}, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	var cg, gross float64
	for _, r := range page.Requests {
		cg += r.CGLLMCostUSD
		gross += r.BaselineCostUSD - r.CostUSD
	}
	if cg <= 0 {
		t.Fatal("no row carries the summarizer's cost, so the test proves nothing")
	}
	// The accountant books the call as a spend, but its figure's delta leaves the spend out. The summarizer's
	// call costs far more than the splice saves here, so a spend inside the baseline would make the gross negative.
	if gross <= 0 || gross >= cg {
		t.Errorf("baseline-cost = %v with a call cost of %v: the call spend is in the baseline", gross, cg)
	}
	o, err := rec.DB().Overview(dash.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if want := gross - cg; math.Abs(o.NetSavedUSD-want) > 1e-9 {
		t.Errorf("overview net = %v, want gross %v minus the call cost %v = %v", o.NetSavedUSD, gross, cg, want)
	}
}

// onlyPriced prices one model and no other: a request on any other model is unpriced (a fallback row).
type onlyPriced struct{ model string }

func (p onlyPriced) Price(_ context.Context, m string) (modelinfo.Price, bool) {
	if m != p.model {
		return modelinfo.Price{}, false
	}
	return fixedPricer{}.Price(context.Background(), m)
}

// callCapture runs two requests of one session through the real capture and the real accountant. The first has no
// call. It gives the second a history: with none, the library holds the figure as an estimate and the row books no
// baseline delta, so the test would prove nothing. The second has one model call in its run (reason) that its sink
// holds too: 10000 fresh and 2000 output tokens, $0.04 at fixedPricer's rates. A request whose model has no price
// is a fallback row. It returns the recorder once both rows are written.
func callCapture(t *testing.T, reason string, requestModel string) *dash.Recorder {
	t.Helper()
	rec, err := dash.NewRecorder(dash.Options{DBPath: filepath.Join(t.TempDir(), "d.db"), BatchSize: 1, FlushInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rec.Close() })
	body := []byte(`{"model":"` + requestModel + `","system":[{"type":"text","text":"sys"}],"messages":[{"role":"user","content":"hi"}]}`)
	sv := newSavingsTracker()
	run := func(id string, withCall bool) {
		c := &capture{rec: rec, savings: sv, pricer: onlyPriced{model: "m"}, llm: &cheapmodel.Sink{},
			tenant: "t1", provider: "anthropic", model: requestModel, route: "/v1/messages", start: time.Now(), status: 200}
		tr := apply.Trace{Session: "s"}
		if withCall {
			call := cheapmodel.BeginCall(cheapmodel.WithSink(context.Background(), c.llm), "m")
			call.End(cheapmodel.CallOutcome{Status: 200, Usage: &cheapmodel.CallUsage{Model: "m", Fresh: 10_000, Output: 2_000}})
			tr.Run = &components.RunReport{Components: []components.Report{
				{Component: "extract_llm", Calls: []components.ModelCall{{ID: "call-" + id, Component: "extract_llm", Model: "m",
					PromptTokens: 10_000, CompletionTokens: 2_000, Reason: reason}}}}}
		}
		c.noteTrace(tr)
		c.accBegin(accountant.RequestMeta{RequestID: id, Session: "s", Model: requestModel, At: time.Now()}, body)
		c.accEnd(thread.Result{ID: thread.Primary}, body, nil)
		c.finish(Usage{FreshInput: 100, Output: 10}, true, false, 0, 0)
	}
	run("r1", false)
	run("r2", true)
	waitForRows(t, rec, 2)
	return rec
}

func TestACallCostComesOffTheSavingOnce(t *testing.T) {
	const cg = 0.04
	near := func(t *testing.T, what string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s = %v, want %v", what, got, want)
		}
	}
	for _, tc := range []struct {
		name, reason, model string
		priced              bool
	}{
		{"an inline call", components.ReasonInline, "m", true},
		{"a late call, booked as a detached spend", components.ReasonDeferred, "m", true},
		{"an inline call on an unpriced request (fallback)", components.ReasonInline, "no-price", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := callCapture(t, tc.reason, tc.model)
			all := dash.Filter{TenantAll: true}
			page, err := rec.DB().Requests(all, 0, 10)
			if err != nil || len(page.Requests) != 2 {
				t.Fatalf("rows %v, err %v", page.Requests, err)
			}
			r := page.Requests[0] // the newest: the request with the call
			if r.CGLLMCostUSD == 0 {
				r = page.Requests[1]
			}
			near(t, "cg_llm_cost_usd", r.CGLLMCostUSD, cg)
			if r.AccountantPriced != tc.priced || r.PriceEstimated {
				t.Fatalf("accountant priced = %v (want %v), estimated = %v (want false: a held figure books no baseline delta, "+
					"so this test would prove nothing)", r.AccountantPriced, tc.priced, r.PriceEstimated)
			}
			// No operation saved anything, so the gross saving is 0: a call spend inside the baseline would show here.
			near(t, "baseline - cost", r.BaselineCostUSD-r.CostUSD, 0)

			v, err := rec.ValueMetrics(0)
			if err != nil {
				t.Fatal(err)
			}
			near(t, "ValueMetrics.NetSavedUSD", v.NetSavedUSD, -cg)

			o, err := rec.DB().Overview(all)
			if err != nil {
				t.Fatal(err)
			}
			near(t, "Overview.NetSavedUSD", o.NetSavedUSD, -cg)
			steps := map[string]float64{}
			for _, s := range o.Waterfall {
				steps[s.Key] = s.DeltaUSD
			}
			near(t, "waterfall cg_llm", steps["cg_llm"], cg)
			near(t, "waterfall net", steps["net"], o.CostUSD+cg)
			near(t, "waterfall net_saved", steps["net_saved"], -cg)
			if !tc.priced {
				// A fallback row books no saving, so its own-model cost is its whole saving, one time.
				near(t, "FallbackSaved.CompactionUSD", o.FallbackSaved.CompactionUSD, -cg)
			}
		})
	}
}
