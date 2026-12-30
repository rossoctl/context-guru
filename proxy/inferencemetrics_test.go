package proxy

import (
	"context"
	"testing"
	"time"

	sdk "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/cachecause"
	"github.com/rossoctl/context-guru/dash"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

func newInference(t *testing.T) (*InferenceMetrics, *sdk.ManualReader) {
	t.Helper()
	r := sdk.NewManualReader()
	im, err := NewInferenceMetrics(sdk.NewMeterProvider(sdk.WithReader(r)).Meter("test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return im, r
}

func collectAll(t *testing.T, r *sdk.ManualReader) map[string]metricdata.Aggregation {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]metricdata.Aggregation{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = m.Data
		}
	}
	return out
}

func intByLabel(agg metricdata.Aggregation, key string) map[string]int64 {
	out := map[string]int64{}
	if s, ok := agg.(metricdata.Sum[int64]); ok {
		for _, dp := range s.DataPoints {
			v, _ := dp.Attributes.Value(attrKey(key))
			out[v.Emit()] += dp.Value
		}
	}
	return out
}

func floatByLabel(agg metricdata.Aggregation, key string) map[string]float64 {
	out := map[string]float64{}
	if s, ok := agg.(metricdata.Sum[float64]); ok {
		for _, dp := range s.DataPoints {
			v, _ := dp.Attributes.Value(attrKey(key))
			out[v.Emit()] += dp.Value
		}
	}
	return out
}

func sumFloat(agg metricdata.Aggregation) (n float64) {
	if s, ok := agg.(metricdata.Sum[float64]); ok {
		for _, dp := range s.DataPoints {
			n += dp.Value
		}
	}
	return n
}

func goodEvent() *dash.Event {
	e := &dash.Event{
		Model: "claude-sonnet-5-5", Provider: "anthropic", Status: 200,
		FreshInput: 100, CacheRead: 2000, CacheWrite: 700, CacheWrite1h: 200, OutputTokens: 50,
		CostUSD: 0.02, TTFBMs: 400, UpstreamMs: 1500, CGLatencyMs: 12,
	}
	e.Stream = true // promoted from the embedded Meta: not allowed in a literal before Go 1.27
	return e
}

func TestTokensSplitIntoFiveTiers(t *testing.T) {
	im, r := newInference(t)
	im.Observe(goodEvent(), 2*time.Second)
	got := intByLabel(collectAll(t, r)["llm.inference.tokens"], "tier")
	want := map[string]int64{"input": 100, "cache_read": 2000, "cache_write_5m": 500, "cache_write_1h": 200, "output": 50}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("tier %s = %d, want %d (5m is CacheWrite minus the 1h part)", k, got[k], v)
		}
	}
}

func TestRequestsAndErrorsByStatus(t *testing.T) {
	im, r := newInference(t)
	for _, st := range []int{200, 200, 429, 502, 0} {
		e := goodEvent()
		e.Status = st
		im.Observe(e, time.Second)
	}
	all := collectAll(t, r)
	reqs := intByLabel(all["llm.inference.requests"], "status_class")
	if reqs["2xx"] != 2 || reqs["4xx"] != 1 || reqs["5xx"] != 1 || reqs["none"] != 1 {
		t.Errorf("requests by class = %v", reqs)
	}
	var errs int64
	for _, n := range intByLabel(all["llm.inference.errors"], "source") {
		errs += n
	}
	if errs != 2 {
		t.Errorf("errors = %d, want 2 (the 429 and the 502; status 0 is not an error)", errs)
	}
}

// #1248: the estimated cost is the part of the cost priced from a fallback rate (FallbackRateCostUSD).
// PriceEstimated marks the saving (penalty_unknown), not the rate, so it books nothing here.
func TestCostAndEstimatedCost(t *testing.T) {
	im, r := newInference(t)
	e := goodEvent()
	e.PriceEstimated = true
	im.Observe(e, time.Second)
	all := collectAll(t, r)
	est, ok := all["llm.inference.estimated_cost.usd"]
	if !ok {
		t.Fatal("no estimated cost series: the panel would read no data, not 0")
	}
	if c := sumFloat(est); c != 0 {
		t.Errorf("estimated cost = %v, want 0 (PriceEstimated is about the saving, not the rate)", c)
	}

	fb := goodEvent()
	fb.FallbackRateCostUSD = 0.005
	im.Observe(fb, time.Second)
	all = collectAll(t, r)
	if c := sumFloat(all["llm.inference.cost.usd"]); c < 0.0399 || c > 0.0401 {
		t.Errorf("cost = %v, want 0.04", c)
	}
	if c := sumFloat(all["llm.inference.estimated_cost.usd"]); c < 0.00499 || c > 0.00501 {
		t.Errorf("estimated cost = %v, want 0.005 (only the fallback part of the cost)", c)
	}
}

// The default OpenTelemetry bounds are for milliseconds. A 0.2 s and a 3 s request must not share a bucket.
func TestDurationHistogramHasSecondBuckets(t *testing.T) {
	im, r := newInference(t)
	im.Observe(goodEvent(), 200*time.Millisecond)
	im.Observe(goodEvent(), 3*time.Second)
	h, ok := collectAll(t, r)["llm.inference.duration"].(metricdata.Histogram[float64])
	if !ok || len(h.DataPoints) == 0 {
		t.Fatal("no duration histogram")
	}
	dp := h.DataPoints[0]
	var filled int
	for _, c := range dp.BucketCounts {
		if c > 0 {
			filled++
		}
	}
	if filled != 2 {
		t.Errorf("a 0.2 s and a 3 s request fell into %d bucket(s) of %v, want 2", filled, dp.Bounds)
	}
}

func TestTTFBOnlyForStreamedAndNotBuffered(t *testing.T) {
	im, r := newInference(t)
	e := goodEvent()
	e.Stream = false
	im.Observe(e, time.Second)
	b := goodEvent()
	b.SSEBuffered = true // a buffered stream's first byte is its last byte: a different measurement
	im.Observe(b, time.Second)
	if _, has := collectAll(t, r)["llm.inference.ttfb"]; has {
		t.Fatal("ttfb recorded for a non-stream or a buffered stream")
	}
}

func TestMissingModelAndProviderGetUnknown(t *testing.T) {
	im, r := newInference(t)
	e := goodEvent()
	e.Model, e.Provider = "", ""
	im.Observe(e, time.Second)
	if got := intByLabel(collectAll(t, r)["llm.inference.requests"], "model"); got["unknown"] != 1 {
		t.Errorf("model labels = %v, want unknown (never an empty value)", got)
	}
}

func TestNilInferenceMetricsIsSafe(t *testing.T) {
	var im *InferenceMetrics
	im.Observe(goodEvent(), time.Second)
	im2, _ := newInference(t)
	im2.Observe(nil, time.Second)
}

// A nil event field must not take the request down.
func TestInferenceObserveSurvivesAPanic(t *testing.T) {
	im, _ := newInference(t)
	im.requests = nil // a nil instrument panics on Add
	im.Observe(goodEvent(), time.Second)
}

type ratePricer map[string]modelinfo.Price

func (r ratePricer) Price(_ context.Context, model string) (modelinfo.Price, bool) {
	p, ok := r[model]
	return p, ok
}

func newInferenceWith(t *testing.T, prices modelinfo.Pricer) (*InferenceMetrics, *sdk.ManualReader) {
	t.Helper()
	r := sdk.NewManualReader()
	im, err := NewInferenceMetrics(sdk.NewMeterProvider(sdk.WithReader(r)).Meter("test"), prices)
	if err != nil {
		t.Fatal(err)
	}
	return im, r
}

func missEvent(reason, cause string) *dash.Event {
	e := goodEvent()
	e.CacheRead, e.CacheWrite, e.CacheWrite1h = 0, 1000, 0
	e.CacheMissReason, e.CacheMissCause, e.PrefixCompared = reason, cause, true
	return e
}

// Every reason and cause the event can carry lands in the spec's set, and a hit is not a miss.
func TestMissCauseMapsIntoTheSpecSet(t *testing.T) {
	for _, tc := range []struct {
		reason, cause, want string
		miss                bool
	}{
		{cachecause.CacheHit, "", "", false},
		{"", "", "", false},
		{cachecause.CacheColdStart, "", "cold_start", true},
		{cachecause.CacheTTLExpiry, "", "ttl_expiry", true},
		{cachecause.CacheUnknown, cachecause.CauseModelChanged, "model_changed", true},
		{cachecause.CacheUnknown, cachecause.CauseCompactionAfterRewrite, "compaction_after_rewrite", true},
		{cachecause.CacheUnknown, cachecause.CauseBypassFlip, "bypass_flip", true},
		{cachecause.CacheUnknown, cachecause.CauseToolsChanged, "prefix_change", true},
		{cachecause.CacheUnknown, cachecause.CauseSystemChanged, "prefix_change", true},
		{cachecause.CacheUnknown, cachecause.CauseEffortChanged, "prefix_change", true},
		{cachecause.CacheUnknown, cachecause.CauseConcurrent, "concurrent", true},
		{cachecause.CacheUnknown, "", "unexplained", true},
		{cachecause.CacheUnknown, "some_new_cause", "other", true},
		{cachecause.CachePrefixChange, "some_new_cause", "other", true},
	} {
		got, miss := missCause(missEvent(tc.reason, tc.cause))
		if got != tc.want || miss != tc.miss {
			t.Errorf("(%q,%q) = (%q,%v), want (%q,%v)", tc.reason, tc.cause, got, miss, tc.want, tc.miss)
		}
	}
}

// A miss with no measured difference that wrote nothing re-created no prefix: it is other, not
// unexplained, and a concurrent miss stays concurrent with or without a write.
func TestMissCauseNoWriteIsOther(t *testing.T) {
	e := missEvent(cachecause.CacheUnknown, "")
	e.CacheWrite = 0
	if got, miss := missCause(e); got != "other" || !miss {
		t.Errorf("unknown, no write = (%q,%v), want (other,true)", got, miss)
	}
	e.CacheMissCause = cachecause.CauseConcurrent
	if got, _ := missCause(e); got != "concurrent" {
		t.Errorf("concurrent, no write = %q, want concurrent", got)
	}
}

// A miss with nothing to compare with (the first of a live thread after a restart) is other, not
// unexplained, even when it wrote cache tokens: no comparison ran, so the proxy does not guess.
func TestMissCauseWithNoBaselineIsOther(t *testing.T) {
	e := missEvent(cachecause.CacheUnknown, "")
	e.PrefixCompared = false
	if got, miss := missCause(e); got != "other" || !miss {
		t.Errorf("unknown, no baseline = (%q,%v), want (other,true)", got, miss)
	}
}

// The miss cost is the write premium on the written prefix, with the model's own rates.
func TestMissCostIsTheWritePremium(t *testing.T) {
	im, r := newInferenceWith(t, ratePricer{"claude-sonnet-5-5": {CacheWrite: 3.75e-6, CacheRead: 0.3e-6}})
	im.Observe(missEvent(cachecause.CacheTTLExpiry, ""), time.Second)
	all := collectAll(t, r)
	if got := intByLabel(all["llm.cache.misses"], "cause"); got["ttl_expiry"] != 1 {
		t.Errorf("misses = %v, want one ttl_expiry", got)
	}
	want := 1000 * (3.75e-6 - 0.3e-6) // 1000 written tokens
	if got := sumFloat(all["llm.cache.miss_cost.usd"]); got < want*0.999 || got > want*1.001 {
		t.Errorf("miss cost = %v, want %v (1000 x (write - read))", got, want)
	}
}

// A token written at the 1-hour tier costs more than one at the 5-minute tier, so its premium over
// a read is larger. The miss cost prices each tier at its own rate, as the bill does. The 1-hour
// rate is 2.0x input (modelinfo.AnthropicCacheWrite1hFrac), so 6e-6 here.
func TestMissCostPricesTheOneHourTierAtItsOwnRate(t *testing.T) {
	p := modelinfo.Price{Input: 3e-6, CacheWrite: 3.75e-6, CacheRead: 0.3e-6}
	im, r := newInferenceWith(t, ratePricer{"claude-sonnet-5-5": p})
	e := missEvent(cachecause.CacheTTLExpiry, "")
	e.CacheWrite1h = 400 // 400 of the 1000 written tokens were billed at the 1-hour tier
	im.Observe(e, time.Second)
	want := 600*(3.75e-6-0.3e-6) + 400*(6e-6-0.3e-6) // 0.00435
	if got := sumFloat(collectAll(t, r)["llm.cache.miss_cost.usd"]); got < want*0.999 || got > want*1.001 {
		t.Errorf("miss cost = %v, want %v (600 x (5m - read) + 400 x (1h - read))", got, want)
	}
}

// A 1-hour count above the whole write is a bad row. It is clamped to the write, so no token is
// priced twice.
func TestMissCostClampsTheOneHourPartToTheWrite(t *testing.T) {
	p := modelinfo.Price{Input: 3e-6, CacheWrite: 3.75e-6, CacheRead: 0.3e-6}
	im, r := newInferenceWith(t, ratePricer{"claude-sonnet-5-5": p})
	e := missEvent(cachecause.CacheTTLExpiry, "")
	e.CacheWrite1h = 5000 // more than the 1000 written
	im.Observe(e, time.Second)
	want := 1000 * (6e-6 - 0.3e-6) // all 1000 at the 1-hour premium, none twice
	if got := sumFloat(collectAll(t, r)["llm.cache.miss_cost.usd"]); got < want*0.999 || got > want*1.001 {
		t.Errorf("miss cost = %v, want %v", got, want)
	}
}

// A model with no rate counts the miss and books no money. It never falls back to another rate.
func TestUnpricedMissBooksNoMoney(t *testing.T) {
	im, r := newInferenceWith(t, ratePricer{})
	im.Observe(missEvent(cachecause.CacheTTLExpiry, ""), time.Second)
	all := collectAll(t, r)
	if intByLabel(all["llm.cache.misses"], "cause")["ttl_expiry"] != 1 {
		t.Error("the miss was not counted")
	}
	if _, has := all["llm.cache.miss_cost.usd"]; has {
		t.Error("a miss on an unpriced model booked money")
	}
}

func TestHitIsNotAMiss(t *testing.T) {
	im, r := newInferenceWith(t, ratePricer{})
	e := goodEvent()
	e.CacheMissReason = cachecause.CacheHit
	im.Observe(e, time.Second)
	if _, has := collectAll(t, r)["llm.cache.misses"]; has {
		t.Fatal("a hit was counted as a miss")
	}
}

// A ping is the proxy's own traffic: it books pings and cost, and nothing in the request metrics.
func TestPingBooksKeepAliveAndNoRequest(t *testing.T) {
	im, r := newInferenceWith(t, nil)
	ok := goodEvent()
	ok.KeepAlive, ok.CostUSD = true, 0.003
	bad := goodEvent()
	bad.KeepAlive, bad.Status, bad.CostUSD = true, 529, 0 // a refused ping costs nothing
	// #754: a ping that ran to its timeout has status 0 and a projected cost. It is a timeout, not
	// a failure the provider returned.
	slow := goodEvent()
	slow.KeepAlive, slow.Status, slow.CostUSD = true, 0, 0.002
	slow.StopReason = dash.StopTimeoutEstimated
	im.Observe(ok, time.Second)
	im.Observe(bad, time.Second)
	im.Observe(slow, time.Second)
	all := collectAll(t, r)
	got := intByLabel(all["llm.keepalive.pings"], "outcome")
	if got["ok"] != 1 || got["failed"] != 1 || got["timeout"] != 1 {
		t.Errorf("pings = %v, want one ok, one failed and one timeout", got)
	}
	if c := sumFloat(all["llm.keepalive.cost.usd"]); c < 0.0049 || c > 0.0051 {
		t.Errorf("ping cost = %v, want 0.005 (the timeout's projected cost included)", c)
	}
	if c := sumFloat(all["llm.keepalive.estimated_cost.usd"]); c < 0.0019 || c > 0.0021 {
		t.Errorf("estimated ping cost = %v, want 0.002 (the timeout's projection only)", c)
	}
	for _, name := range []string{"llm.inference.requests", "llm.inference.tokens", "llm.inference.cost.usd"} {
		if _, has := all[name]; has {
			t.Errorf("a ping reached %s: it is not a request the user made", name)
		}
	}
}

// splitKeepAliveEvent is a ping row whose keep-alive carried a sweep question (accrec.KeepAliveEntriesAs,
// #1888 / cortex#2629): e.CostUSD is the WHOLE call, e.PluginCostUSD and e.PluginUsage are the sweep's own
// share, already split and priced by the accrec layer (accrec.KeepAlivePluginSpend, tested on its own).
func splitKeepAliveEvent(wholeUSD, pluginUSD, pluginEstUSD float64) *dash.Event {
	e := goodEvent()
	e.KeepAlive, e.CostUSD = true, wholeUSD
	e.PluginOperator = accrec.SweepOperator
	e.PluginCostUSD, e.PluginEstimatedCostUSD = pluginUSD, pluginEstUSD
	e.PluginUsage = accountant.CallUsage{Usage: accountant.Usage{Input: 600, CacheRead: 40_000}, Output: 300}
	// The split is computed in accrec (KeepAlivePluginSplit.PingCostUSD), not re-derived here:
	// observePing now only reads KeepAlivePingCostUSD, round 1 review.
	e.KeepAlivePingCostUSD = wholeUSD - pluginUSD
	return e
}

// TestSplitKeepAliveSendsTheSweepToPlugin is the host side of #1888 / cortex#2629: llm.keepalive.* keeps
// only the reduced ping's own share, llm.plugin.* carries the sweep's, and the two numbers add up to the
// whole call the accrec layer already priced. Nothing from the ping reaches llm.inference.*.
func TestSplitKeepAliveSendsTheSweepToPlugin(t *testing.T) {
	im, r := newInference(t)
	e := splitKeepAliveEvent(0.0521, 0.0021, 0.0001)
	im.Observe(e, 0)
	all := collectAll(t, r)

	if c := sumFloat(all["llm.keepalive.cost.usd"]); c < 0.0499 || c > 0.0501 {
		t.Errorf("keep-alive cost = %v, want 0.05 (the whole call minus the sweep's own share)", c)
	}
	if c := sumFloat(all["llm.plugin.cost.usd"]); c < 0.0020 || c > 0.0022 {
		t.Errorf("plugin cost = %v, want 0.0021 (the sweep's own share)", c)
	}
	if c := sumFloat(all["llm.keepalive.cost.usd"]) + sumFloat(all["llm.plugin.cost.usd"]); c < 0.0519 || c > 0.0523 {
		t.Errorf("keep-alive + plugin = %v, want the whole call 0.0521", c)
	}
	if c := sumFloat(all["llm.plugin.estimated_cost.usd"]); c < 0.00009 || c > 0.00011 {
		t.Errorf("plugin estimated cost = %v, want 0.0001", c)
	}

	byOp := floatByLabel(all["llm.plugin.cost.usd"], "operator")
	if got := byOp[accrec.SweepOperator]; got < 0.0020 || got > 0.0022 {
		t.Errorf("plugin cost by operator = %v, want it under operator %q", byOp, accrec.SweepOperator)
	}

	tiers := intByLabel(all["llm.plugin.tokens"], "tier")
	if tiers["input"] != 600 || tiers["cache_read"] != 40_000 || tiers["output"] != 300 {
		t.Errorf("plugin tokens by tier = %v, want input 600, cache_read 40000, output 300", tiers)
	}

	for _, name := range []string{"llm.inference.requests", "llm.inference.tokens", "llm.inference.cost.usd"} {
		if _, has := all[name]; has {
			t.Errorf("a split ping reached %s: it is not a request the user made", name)
		}
	}
}

// TestPlainKeepAliveStillBooksTheWholeCall: a keep-alive with no sweep (PluginOperator "") keeps
// reporting the whole call on llm.keepalive.cost.usd, exactly as before this PR, and pushes nothing
// to llm.plugin.*.
func TestPlainKeepAliveStillBooksTheWholeCall(t *testing.T) {
	im, r := newInference(t)
	e := goodEvent()
	e.KeepAlive, e.CostUSD = true, 0.003
	im.Observe(e, 0)
	all := collectAll(t, r)
	if c := sumFloat(all["llm.keepalive.cost.usd"]); c < 0.0029 || c > 0.0031 {
		t.Errorf("keep-alive cost = %v, want 0.003 (no sweep: the whole call, unchanged)", c)
	}
	for _, name := range []string{"llm.plugin.tokens", "llm.plugin.cost.usd", "llm.plugin.estimated_cost.usd"} {
		if _, has := all[name]; has {
			t.Errorf("a plain keep-alive reached %s: it carries no sweep", name)
		}
	}
}

// TestObserveOperatorSpendBooksEachOperatorToPlugin checks ObserveOperatorSpend (context-guru#1894,
// cortex#2635): every accrec.OperatorSpend reaches llm.plugin.*, tagged by its own operator and its
// own model, and never llm.inference.*.
func TestObserveOperatorSpendBooksEachOperatorToPlugin(t *testing.T) {
	im, r := newInference(t)
	im.ObserveOperatorSpend([]accrec.OperatorSpend{
		{Operator: "context-guru.summarize", Model: "aws/claude-sonnet-5",
			CostUSD: 0.01, EstimatedCostUSD: 0.002,
			Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 1000, CacheRead: 500}, Output: 100}},
		{Operator: "context-guru.extract", Model: "openai/gpt-4",
			CostUSD: 0.02, EstimatedCostUSD: 0,
			Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 2000}, Output: 200}},
	})
	all := collectAll(t, r)

	byOp := floatByLabel(all["llm.plugin.cost.usd"], "operator")
	if got := byOp["context-guru.summarize"]; got < 0.0099 || got > 0.0101 {
		t.Errorf("summarize plugin cost = %v, want 0.01", got)
	}
	if got := byOp["context-guru.extract"]; got < 0.0199 || got > 0.0201 {
		t.Errorf("extract plugin cost = %v, want 0.02", got)
	}
	if got := sumFloat(all["llm.plugin.estimated_cost.usd"]); got < 0.0019 || got > 0.0021 {
		t.Errorf("plugin estimated cost = %v, want 0.002", got)
	}
	tiers := intByLabel(all["llm.plugin.tokens"], "tier")
	if tiers["input"] != 3000 || tiers["cache_read"] != 500 || tiers["output"] != 300 {
		t.Errorf("plugin tokens by tier = %v, want input 3000, cache_read 500, output 300", tiers)
	}
	for _, name := range []string{"llm.inference.requests", "llm.inference.tokens", "llm.inference.cost.usd"} {
		if _, has := all[name]; has {
			t.Errorf("operator spend reached %s: it is not the agent's own call", name)
		}
	}
}

// TestObserveOperatorSpendNoSpendsBooksNothing checks the empty case: no panic, no data points.
func TestObserveOperatorSpendNoSpendsBooksNothing(t *testing.T) {
	im, r := newInference(t)
	im.ObserveOperatorSpend(nil)
	all := collectAll(t, r)
	for _, name := range []string{"llm.plugin.tokens", "llm.plugin.cost.usd", "llm.plugin.estimated_cost.usd"} {
		if _, has := all[name]; has {
			t.Errorf("no operator spends, but %s has a point", name)
		}
	}
}

// TestObserveOperatorSpendBoundsTheOperatorLabel mirrors im.component's own bound (round-1 review,
// non-blocking): an operator name outside the shipped list reads "other", a registered component's
// own operator name (accwire.Operator) reads as itself.
func TestObserveOperatorSpendBoundsTheOperatorLabel(t *testing.T) {
	r := sdk.NewManualReader()
	im, err := NewInferenceMetrics(sdk.NewMeterProvider(sdk.WithReader(r)).Meter("test"), nil, "summarize")
	if err != nil {
		t.Fatal(err)
	}
	im.ObserveOperatorSpend([]accrec.OperatorSpend{
		{Operator: "context-guru.summarize", Model: "claude-3", CostUSD: 0.01,
			Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 100}}},
		{Operator: "context-guru.not-shipped", Model: "claude-3", CostUSD: 0.02,
			Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 100}}},
	})
	all := collectAll(t, r)
	byOp := floatByLabel(all["llm.plugin.cost.usd"], "operator")
	if got := byOp["context-guru.summarize"]; got < 0.0099 || got > 0.0101 {
		t.Errorf("a shipped operator's cost = %v, want 0.01 under its own name", got)
	}
	if got := byOp["other"]; got < 0.0199 || got > 0.0201 {
		t.Errorf("an unshipped operator's cost = %v, want 0.02 under \"other\"", got)
	}
	if _, has := byOp["context-guru.not-shipped"]; has {
		t.Errorf("an unshipped operator name reached the series directly: %v", byOp)
	}
}

func healthEvent(rows ...dash.CompRow) *dash.Event {
	e := goodEvent()
	e.Components = rows
	return e
}

func TestComponentTimeAndFailureReasons(t *testing.T) {
	r := sdk.NewManualReader()
	im, err := NewInferenceMetrics(sdk.NewMeterProvider(sdk.WithReader(r)).Meter("test"), nil, "mask", "dedup")
	if err != nil {
		t.Fatal(err)
	}
	im.Observe(healthEvent(
		dash.CompRow{Component: "mask", DurationMs: 12},
		dash.CompRow{Component: "dedup", Err: "panic: boom"},
		dash.CompRow{Component: "mask", Err: "bad input"},
		dash.CompRow{Component: "dedup", Reverted: true},
		dash.CompRow{Component: "not-shipped", Err: "x"},
	), time.Second)
	all := collectAll(t, r)
	got := intByLabel(all["llm.proxy.component_failures"], "reason")
	if got["panic"] != 1 || got["error"] != 2 || got["reverted"] != 1 {
		t.Errorf("failures by reason = %v, want panic 1, error 2 (one of them from a name outside the list), reverted 1", got)
	}
	comps := intByLabel(all["llm.proxy.component_failures"], "component")
	if comps["other"] != 1 || comps["not-shipped"] != 0 {
		t.Errorf("failures by component = %v, want the unlisted name folded into other", comps)
	}
	if _, ok := all["llm.proxy.component_duration"]; !ok {
		t.Error("no component duration was recorded")
	}
}

// All-reverted is a fail-open. A bypass is the user's choice and is not.
func TestFailOpenIsAllRevertedNotBypass(t *testing.T) {
	im, r := newInferenceWith(t, nil)
	rev := healthEvent()
	rev.UncompressedReason = dash.ReasonReverted
	byp := healthEvent()
	byp.UncompressedReason = dash.ReasonBypassed
	none := healthEvent()
	im.Observe(rev, time.Second)
	im.Observe(byp, time.Second)
	im.Observe(none, time.Second)
	got := intByLabel(collectAll(t, r)["llm.proxy.fail_open"], "reason")
	if got["all_reverted"] != 1 || len(got) != 1 {
		t.Errorf("fail_open = %v, want only one all_reverted", got)
	}
}

func TestHealthyRequestBooksNoFailure(t *testing.T) {
	im, r := newInferenceWith(t, nil)
	im.Observe(healthEvent(dash.CompRow{Component: "mask", DurationMs: 3, Acted: true}), time.Second)
	all := collectAll(t, r)
	if _, has := all["llm.proxy.component_failures"]; has {
		t.Error("a healthy component was counted as a failure")
	}
	if _, has := all["llm.proxy.fail_open"]; has {
		t.Error("a healthy request was counted as a fail-open")
	}
}

// /compact reaches finish but calls no provider. It must not count as a request or add tokens.
func TestCompactIsNotAnInferenceRequest(t *testing.T) {
	im, r := newInferenceWith(t, nil)
	e := goodEvent()
	e.Route = "/compact"
	im.Observe(e, time.Second)
	if all := collectAll(t, r); len(all) != 0 {
		t.Fatalf("a /compact row booked metrics: %v", all)
	}
	im.Observe(goodEvent(), time.Second) // an ordinary request still counts
	if _, has := collectAll(t, r)["llm.inference.requests"]; !has {
		t.Fatal("an ordinary request was not counted")
	}
}
