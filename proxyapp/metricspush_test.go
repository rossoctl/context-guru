package proxyapp

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	acmetrics "github.com/rossoctl/accountant/metrics"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dash"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/proxy"
	"go.opentelemetry.io/otel/attribute"
	sdk "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type onePrice struct{}

func (onePrice) Price(context.Context, string) (modelinfo.Price, bool) {
	return modelinfo.Price{Input: 1e-6, Output: 5e-6, CacheRead: 1e-7, CacheWrite: 1.25e-6}, true
}

func observation() acmetrics.Observation {
	return acmetrics.Observation{
		Meta: accountant.RequestMeta{Model: "m", At: time.Now(), Billing: accountant.Billing{Mode: accountant.BillingAPI}},
		Result: accountant.Result{Ops: []accountant.PricedOp{{Kind: accountant.KindRewrite, Operator: "context-guru.mask",
			Saved: accountant.TierTokens{Input: 100}}}},
	}
}

func settings(t *testing.T, url string, off bool) metricsPushSettings {
	return metricsPushSettings{dashboard: true, dashboardDB: filepath.Join(t.TempDir(), "d.db"),
		url: url, token: "tok", interval: 20 * time.Millisecond, off: off}
}

// The sink reaches the collector with the token, and Stop flushes.
func TestStartMetricsPushReachesTheCollector(t *testing.T) {
	var hits atomic.Int32
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		auth.Store(r.Header.Get("Authorization"))
	}))
	defer srv.Close()

	got, stop := startMetricsPush(settings(t, srv.URL, false), onePrice{}, "codesafe")
	sink := got.savings
	if sink == nil || got.inference == nil {
		t.Fatal("no sink")
	}
	sink.Observe(observation())
	stop()
	if hits.Load() == 0 {
		t.Fatal("the collector got no push")
	}
	if auth.Load() != "Bearer tok" {
		t.Errorf("Authorization = %v, want Bearer tok", auth.Load())
	}
}

// Off makes no connection, and the proxy still gets a safe (nil or no-op) sink.
func TestStartMetricsPushOffMakesNoConnection(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	got, stop := startMetricsPush(settings(t, srv.URL, true), onePrice{}, "codesafe")
	if got.savings != nil {
		got.savings.Observe(observation())
	}
	stop()
	if hits.Load() != 0 {
		t.Fatalf("a disabled push made %d connection(s)", hits.Load())
	}
}

// No dashboard: the savings sink still runs, because the accountant does (#1451). The inference set reads a dashboard
// event, so it stays off.
func TestStartMetricsPushWithoutDashboardKeepsTheSavingsSink(t *testing.T) {
	s := settings(t, "http://127.0.0.1:1", false)
	s.dashboard = false
	got, stop := startMetricsPush(s, onePrice{}, "x")
	defer stop()
	if got.savings == nil {
		t.Fatal("a run with no dashboard built no savings sink")
	}
	if got.inference != nil {
		t.Fatal("a run with no dashboard built the inference set")
	}
}

// A bad URL must not stop the proxy: no sink, one log line (R20).
func TestStartMetricsPushBadURLFailsOpen(t *testing.T) {
	got, stop := startMetricsPush(settings(t, "http://collector.example.com", false), onePrice{}, "x")
	defer stop()
	if got.savings != nil {
		t.Fatal("a plain http URL to a remote host was accepted")
	}
}

// The install ID is kept beside the database and does not change between runs.
func TestMachineIDPath(t *testing.T) {
	for db, want := range map[string]string{
		"/var/cg/dash.db":       "/var/cg/machine-id",
		":memory:":              "",
		"":                      "",
		"file::memory:?cache=1": "",
	} {
		if got := machineIDPath(db); got != want {
			t.Errorf("machineIDPath(%q) = %q, want %q", db, got, want)
		}
	}
}

// No default URL: with none set, the proxy warns, reports nothing, and writes no machine ID.
func TestStartMetricsPushWithoutURLReportsNothing(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	s := settings(t, "", false)
	got, stop := startMetricsPush(s, onePrice{}, "x")
	defer stop()
	if got.savings != nil || got.inference != nil {
		t.Fatal("a sink was built with no collector URL")
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "no collector URL") {
		t.Fatalf("want one warning that names the missing URL, got: %q", logs.String())
	}
	if _, err := os.Stat(machineIDPath(s.dashboardDB)); err == nil {
		t.Fatal("a machine ID was written although nothing is reported")
	}
}

func TestStartMetricsPushWhitespaceURLIsNoURL(t *testing.T) {
	if got, _ := startMetricsPush(settings(t, "   ", false), onePrice{}, "x"); got.savings != nil {
		t.Fatal("a blank URL built a sink")
	}
}

// llm_proxy_info is always 1 and carries the version and the preset.
func TestProxyInfoGauge(t *testing.T) {
	r := sdk.NewManualReader()
	m := sdk.NewMeterProvider(sdk.WithReader(r)).Meter("t")
	if err := registerProxyInfo(m, "v9.9", "codesafe"); err != nil {
		t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	g, ok := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Gauge[int64])
	if !ok || len(g.DataPoints) != 1 || g.DataPoints[0].Value != 1 {
		t.Fatalf("gauge = %+v, want one point of value 1", rm.ScopeMetrics[0].Metrics[0].Data)
	}
	v, _ := g.DataPoints[0].Attributes.Value("version")
	p, _ := g.DataPoints[0].Attributes.Value("preset")
	if v.AsString() != "v9.9" || p.AsString() != "codesafe" {
		t.Errorf("labels = %v, %v", v.AsString(), p.AsString())
	}
}

func pingRecorder(t *testing.T) *dash.Recorder {
	t.Helper()
	rec, err := dash.NewRecorder(dash.Options{DBPath: filepath.Join(t.TempDir(), "dash.db"), BatchSize: 1, FlushInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rec.Close() })
	return rec
}

func counterNames(t *testing.T, r *sdk.ManualReader) map[string]bool {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = true
		}
	}
	return out
}

// The ping does not pass through the handler's finish. This drives one through the real emitter and
// checks that the keep-alive metrics appear and that no inference request is counted. The first version of
// the metrics booked pings only in unit tests: the production path never reached them.
func TestKeepAlivePingReachesTheMetrics(t *testing.T) {
	reader := sdk.NewManualReader()
	provider := sdk.NewMeterProvider(sdk.WithReader(reader))
	inf, err := proxy.NewInferenceMetrics(provider.Meter("t"), onePrice{})
	if err != nil {
		t.Fatal(err)
	}
	sav, err := proxy.NewMetricsSink(provider.Meter("t"), onePrice{})
	if err != nil {
		t.Fatal(err)
	}
	em := &dashEmitter{rec: pingRecorder(t), pings: proxy.NewPingStore()}
	em.metrics.Store(&metricsSinks{savings: sav, inference: inf})

	em.KeepAlivePing(components.KeepAliveReport{
		Tenant: "t1", Session: "s1", Thread: "main", Model: "aws/claude-sonnet-5", Provider: "anthropic",
		Route: "/v1/messages", Pings: 1, CacheRead: 48576, Status: 200, DurationMs: 120,
		TS: time.Now().UnixMilli(), CostUSD: 0.004,
	})

	names := counterNames(t, reader)
	if !names["llm.keepalive.pings"] || !names["llm.keepalive.cost.usd"] {
		t.Fatalf("a ping reached the emitter and booked no keep-alive metric: %v", names)
	}
	if names["llm.inference.requests"] {
		t.Error("a ping was counted as a request the user made")
	}
}

// collectMetrics is counterNames's sibling that keeps the raw ResourceMetrics, for a test that also
// needs a value or an attribute, not only a metric's presence.
func collectMetrics(t *testing.T, r *sdk.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	return rm
}

// sumFloatMetric sums every data point of a Float64Counter named name, 0 if the series does not exist.
func sumFloatMetric(rm metricdata.ResourceMetrics, name string) (n float64) {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if s, ok := m.Data.(metricdata.Sum[float64]); ok {
				for _, dp := range s.DataPoints {
					n += dp.Value
				}
			}
		}
	}
	return n
}

// floatByAttr sums a Float64Counter's data points by the value of one attribute key.
func floatByAttr(rm metricdata.ResourceMetrics, name, key string) map[string]float64 {
	out := map[string]float64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if s, ok := m.Data.(metricdata.Sum[float64]); ok {
				for _, dp := range s.DataPoints {
					v, _ := dp.Attributes.Value(attribute.Key(key))
					out[v.Emit()] += dp.Value
				}
			}
		}
	}
	return out
}

// namesOfMetrics is counterNames over an already-collected ResourceMetrics.
func namesOfMetrics(rm metricdata.ResourceMetrics) map[string]bool {
	out := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = true
		}
	}
	return out
}

// noPrice answers every model as unpriced: the same shape KeepAlivePluginSpend sees when the
// pricer has no rate for the model.
type noPrice struct{}

func (noPrice) Price(context.Context, string) (modelinfo.Price, bool) {
	return modelinfo.Price{}, false
}

// TestSplitKeepAlivePingReachesLlmPlugin drives a split keep-alive (a sweep question standing in
// for the ping, #1888 / cortex#2629) through the REAL emitter, the same way
// TestKeepAlivePingReachesTheMetrics guards a plain ping: accrec.KeepAlivePluginSpend and
// proxy.InferenceMetrics.observePlugin are each tested on their own elsewhere, but neither test
// drives components.KeepAliveReport -> dashEmitter.KeepAlivePing -> llm.plugin.* as production
// does (round-1 review).
func TestSplitKeepAlivePingReachesLlmPlugin(t *testing.T) {
	reader := sdk.NewManualReader()
	provider := sdk.NewMeterProvider(sdk.WithReader(reader))
	inf, err := proxy.NewInferenceMetrics(provider.Meter("t"), onePrice{})
	if err != nil {
		t.Fatal(err)
	}
	sav, err := proxy.NewMetricsSink(provider.Meter("t"), onePrice{})
	if err != nil {
		t.Fatal(err)
	}
	em := &dashEmitter{rec: pingRecorder(t), pings: proxy.NewPingStore(), prices: onePrice{}}
	em.metrics.Store(&metricsSinks{savings: sav, inference: inf})

	// onePrice's flat rates: Input 1e-6, Output 5e-6, CacheRead 1e-7. The sweep takes the fresh input
	// and the output (as accrec's own split tests do); the ping keeps only the cache read.
	const whole = 600*1e-6 + 48576*1e-7 + 300*5e-6
	const sweepShare = 600*1e-6 + 300*5e-6
	const pingShare = whole - sweepShare

	em.KeepAlivePing(components.KeepAliveReport{
		Tenant: "t1", Session: "s1", Thread: "main", Model: "aws/claude-sonnet-5", Provider: "anthropic",
		Route: "/v1/messages", Pings: 1, CacheRead: 48576, FreshInput: 600, Output: 300, Status: 200, DurationMs: 120,
		TS: time.Now().UnixMilli(), CostUSD: whole,
		SweepAnswerUSD: 0.002, SweepAnswer: components.SweepAnswerTokens{FreshInput: 600, Output: 300},
	})

	rm := collectMetrics(t, reader)
	names := namesOfMetrics(rm)
	if !names["llm.plugin.cost.usd"] || !names["llm.plugin.tokens"] {
		t.Fatalf("a split ping reached the emitter and booked no plugin metric: %v", names)
	}
	if got := sumFloatMetric(rm, "llm.keepalive.cost.usd"); math.Abs(got-pingShare) > 1e-9 {
		t.Errorf("llm.keepalive.cost.usd = %v, want %v (the ping's own share)", got, pingShare)
	}
	if got := sumFloatMetric(rm, "llm.plugin.cost.usd"); math.Abs(got-sweepShare) > 1e-9 {
		t.Errorf("llm.plugin.cost.usd = %v, want %v (the sweep's own share)", got, sweepShare)
	}
	if got := sumFloatMetric(rm, "llm.keepalive.cost.usd") + sumFloatMetric(rm, "llm.plugin.cost.usd"); math.Abs(got-whole) > 1e-9 {
		t.Errorf("keepalive + plugin = %v, want the whole call %v", got, whole)
	}
	byOp := floatByAttr(rm, "llm.plugin.cost.usd", "operator")
	if v, ok := byOp[accrec.SweepOperator]; !ok || math.Abs(v-sweepShare) > 1e-9 {
		t.Errorf("operator attribute = %v, want %q with %v", byOp, accrec.SweepOperator, sweepShare)
	}
	if names["llm.inference.requests"] {
		t.Error("a ping was counted as a request the user made")
	}
}

// TestKeepAlivePingWithASweepButNoRateStaysWhole is the joined case a split keep-alive and an
// unpriced model together make: KeepAlivePluginSpend returns ok=false (CallCostOf has no rate for
// the model), so the row must keep the whole call on llm.keepalive.cost.usd and push nothing to
// llm.plugin.* (R2 non-blocking, #1888 round-1 review).
func TestKeepAlivePingWithASweepButNoRateStaysWhole(t *testing.T) {
	reader := sdk.NewManualReader()
	provider := sdk.NewMeterProvider(sdk.WithReader(reader))
	inf, err := proxy.NewInferenceMetrics(provider.Meter("t"), noPrice{})
	if err != nil {
		t.Fatal(err)
	}
	em := &dashEmitter{rec: pingRecorder(t), pings: proxy.NewPingStore(), prices: noPrice{}}
	em.metrics.Store(&metricsSinks{inference: inf})

	const whole = 0.005
	em.KeepAlivePing(components.KeepAliveReport{
		Tenant: "t1", Session: "s1", Thread: "main", Model: "no-rate-model", Provider: "anthropic",
		Route: "/v1/messages", Pings: 1, CacheRead: 48576, FreshInput: 600, Output: 300, Status: 200, DurationMs: 120,
		TS: time.Now().UnixMilli(), CostUSD: whole,
		SweepAnswerUSD: 0.002, SweepAnswer: components.SweepAnswerTokens{FreshInput: 600, Output: 300},
	})

	rm := collectMetrics(t, reader)
	names := namesOfMetrics(rm)
	if names["llm.plugin.cost.usd"] || names["llm.plugin.tokens"] {
		t.Fatalf("an unpriced model's sweep still reached llm.plugin.*: %v", names)
	}
	if got := sumFloatMetric(rm, "llm.keepalive.cost.usd"); math.Abs(got-whole) > 1e-9 {
		t.Errorf("llm.keepalive.cost.usd = %v, want %v (the whole call, unpriced sweep share)", got, whole)
	}
}

// With the push off the emitter has no sinks, and the ping row is still recorded.
func TestKeepAlivePingWithNoMetricsStillRecords(t *testing.T) {
	rec := pingRecorder(t)
	em := &dashEmitter{rec: rec}
	em.KeepAlivePing(components.KeepAliveReport{Tenant: "t1", Session: "s1", Model: "m", Provider: "anthropic",
		Pings: 1, CacheRead: 100, Status: 200, TS: time.Now().UnixMilli()})
	page, err := waitForRow(t, rec)
	if err != nil || len(page.Requests) != 1 || !page.Requests[0].KeepAlive {
		t.Fatalf("the ping row was not recorded: %v %+v", err, page)
	}
}

type panicObserver struct{}

func (panicObserver) Observe(acmetrics.Observation) { panic("boom") }

// A panic in a metrics sink must cost the metric only. The keeper's goroutine must live, and the row is recorded.
func TestKeepAlivePingSurvivesAPanickingSink(t *testing.T) {
	rec := pingRecorder(t)
	em := &dashEmitter{rec: rec}
	em.metrics.Store(&metricsSinks{savings: panicObserver{}})
	// A Window makes the ping convertible, so the savings sink really runs (and panics).
	em.KeepAlivePing(components.KeepAliveReport{Tenant: "t1", Session: "s1", Model: "m", Provider: "anthropic",
		Pings: 1, CacheRead: 100, Status: 200, TS: time.Now().UnixMilli(), Window: time.Now().Add(-4 * time.Minute)})
	if page, err := waitForRow(t, rec); err != nil || len(page.Requests) != 1 {
		t.Fatalf("the ping row was lost to a panic in the sink: %v", err)
	}
}
