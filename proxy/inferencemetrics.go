package proxy

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/cachecause"
	"github.com/rossoctl/context-guru/dash"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// InferenceMetrics is the common inference set (metrics spec 5.1): requests, errors, tokens by tier,
// cost, and timing. It reads the finished dash.Event, so it needs no measurement of its own on the
// request path. Each Observe is a few counter adds and histogram records (R46).
//
// Not here yet: llm_inference_request_bytes_total and llm_inference_response_bytes_total. The proxy
// does not count the four body sizes on every response path, and a wrong byte count is worse than
// none.
type InferenceMetrics struct {
	requests, errors    metric.Int64Counter
	tokens              metric.Int64Counter
	cost, estimatedCost metric.Float64Counter
	duration, ttfb      metric.Float64Histogram
	added               metric.Float64Histogram

	// Cache health (spec 5.4) and keep-alive (spec 5.3), read from the same finished event.
	cacheMisses   metric.Int64Counter
	cacheMissCost metric.Float64Counter
	pings         metric.Int64Counter
	pingCost      metric.Float64Counter
	// pingEstimatedCost is the part of pingCost that is a projection, not a billed figure (#754).
	pingEstimatedCost metric.Float64Counter
	// pluginTokens, pluginCost and pluginEstimatedCost book a host's own context-operator spend (today only a
	// split keep-alive's sweep share, #1888 / cortex#2629): never the ping part, which stays in pings/pingCost
	// above, and never an agent's own call, which stays in tokens/cost above.
	pluginTokens        metric.Int64Counter
	pluginCost          metric.Float64Counter
	pluginEstimatedCost metric.Float64Counter
	prices              modelinfo.Pricer // nil: no money for a miss
	// Proxy health (spec 5.5). The info gauge and the export-failure counter live with the push.
	compDuration metric.Float64Histogram
	compFailures metric.Int64Counter
	failOpen     metric.Int64Counter
	// components bounds the `component` label to the shipped list. Nil keeps every name (a test).
	components map[string]bool
	// operators bounds the "operator" label on llm.plugin.* to the shipped list, the same way
	// components bounds "component". Nil keeps every name (a test).
	operators map[string]bool
}

// compactRoute is the route of POST /compact. It reaches finish, but it never calls a provider.
const compactRoute = "/compact"

// Seconds buckets. The OpenTelemetry default bounds are tuned for milliseconds (0, 5, 10 ... 10000):
// a request of 0.2 s and one of 3 s would share the first bucket.
var secondsBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}

// addedBuckets suit the time the proxy adds: milliseconds to a few seconds.
var addedBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}

// NewInferenceMetrics builds every instrument once.
//
// prices gives the miss cost its model rates (R47). Nil, or a model with no rate, books the miss
// count and no money: a blended rate in a cost is the defect this project has hit before.
func NewInferenceMetrics(m metric.Meter, prices modelinfo.Pricer, components ...string) (*InferenceMetrics, error) {
	im := &InferenceMetrics{prices: prices}
	if len(components) > 0 {
		im.components = make(map[string]bool, len(components))
		for _, c := range components {
			im.components[c] = true
		}
		// operators bounds the "operator" label on llm.plugin.* the same way im.components bounds
		// "component": a registered component's own operator name (accwire.Operator), every operator
		// outside the registry (accwire.OperatorsOutsideRegistry), and the sweep's own operator
		// (accrec.SweepOperator, #1888). Nil (no components given, a test) keeps every name, as
		// im.components does.
		im.operators = make(map[string]bool, len(components)+len(accwire.OperatorsOutsideRegistry())+1)
		for _, c := range components {
			im.operators[accwire.Operator(c)] = true
		}
		for _, op := range accwire.OperatorsOutsideRegistry() {
			im.operators[op] = true
		}
		im.operators[accrec.SweepOperator] = true
	}
	var err error
	i64 := func(dst *metric.Int64Counter, name, desc string) {
		if err == nil {
			*dst, err = m.Int64Counter(name, metric.WithDescription(desc))
		}
	}
	f64 := func(dst *metric.Float64Counter, name, desc string) {
		if err == nil {
			// No unit: the exporter appends a unit as written, and "USD" would give a name ending _USD_total.
			// The unit is part of the name instead ("usd"), as the spec spells it.
			*dst, err = m.Float64Counter(name, metric.WithDescription(desc))
		}
	}
	hist := func(dst *metric.Float64Histogram, name, desc string, b []float64) {
		if err == nil {
			*dst, err = m.Float64Histogram(name, metric.WithDescription(desc), metric.WithUnit("s"),
				metric.WithExplicitBucketBoundaries(b...))
		}
	}
	i64(&im.requests, "llm.inference.requests", "Requests that reached the proxy.")
	i64(&im.errors, "llm.inference.errors", "Requests that failed, by who caused it.")
	i64(&im.tokens, "llm.inference.tokens", "Provider-billed tokens, by tier.")
	f64(&im.cost, "llm.inference.cost.usd", "Provider cost at request time.")
	f64(&im.estimatedCost, "llm.inference.estimated_cost.usd", "Part of the cost priced from a fallback rate.")
	hist(&im.duration, "llm.inference.duration", "Total time, from request to last byte.", secondsBuckets)
	hist(&im.ttfb, "llm.inference.ttfb", "Time to first byte, for streamed answers.", secondsBuckets)
	hist(&im.added, "llm.inference.added", "Time the proxy added on top of the upstream time.", addedBuckets)
	i64(&im.cacheMisses, "llm.cache.misses", "Cache misses, by cause.")
	f64(&im.cacheMissCost, "llm.cache.miss_cost.usd", "Extra cost of those misses: the write premium on the re-written prefix.")
	hist(&im.compDuration, "llm.proxy.component_duration", "Time spent in each component.", addedBuckets)
	i64(&im.compFailures, "llm.proxy.component_failures", "A component error or panic, or a change the pipeline reverted.")
	i64(&im.failOpen, "llm.proxy.fail_open", "Requests the proxy forwarded unchanged because its own work failed.")
	i64(&im.pings, "llm.keepalive.pings", "Keep-alive pings the proxy sent, by outcome (ok, failed, timeout).")
	f64(&im.pingCost, "llm.keepalive.cost.usd", "What the pings cost.")
	f64(&im.pingEstimatedCost, "llm.keepalive.estimated_cost.usd",
		"Part of the ping cost that is the keeper's projection, for pings that timed out with no answer.")
	i64(&im.pluginTokens, "llm.plugin.tokens", "Provider-billed tokens of a host's own context-operator spend, by tier.")
	// llm.plugin.cost.usd and llm.plugin.estimated_cost.usd follow this repo's own naming for a USD counter
	// (llm.inference.cost.usd, llm.keepalive.cost.usd), not Cortex's llm.plugin.cost_usd: the Prometheus
	// exporter maps both dotted and underscored names to the same series, llm_plugin_cost_usd_total, so the
	// two hosts still push the one series (#1893 PR discussion).
	f64(&im.pluginCost, "llm.plugin.cost.usd", "What a host's own context-operator spend cost.")
	f64(&im.pluginEstimatedCost, "llm.plugin.estimated_cost.usd", "Part of the plugin cost priced from a fallback rate.")
	if err != nil {
		return nil, err
	}
	return im, nil
}

// Observe books one finished request. elapsed is the time from the request's arrival to now. It makes
// no network call and takes no blocking lock.
func (im *InferenceMetrics) Observe(e *dash.Event, elapsed time.Duration) {
	if im == nil || e == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("metrics: inference Observe panicked; this request books no inference metric", "panic", p)
		}
	}()
	ctx := context.Background()
	model, provider := label(e.Model), label(e.Provider)
	if e.KeepAlive {
		im.observePing(ctx, e, model)
		return // a ping is the proxy's own traffic: it is not a request the user made
	}
	if e.Route == compactRoute {
		return // /compact calls no provider: it is not an inference request and has no tokens to bill
	}
	class := statusClass(e.Status)

	im.requests.Add(ctx, 1, metric.WithAttributes(
		attribute.String("model", model), attribute.String("provider", provider),
		attribute.String("status_class", class), attribute.Bool("stream", e.Stream)))
	if src := errorSource(e.Status); src != "" {
		im.errors.Add(ctx, 1, metric.WithAttributes(
			attribute.String("model", model), attribute.String("provider", provider),
			attribute.String("status_class", class), attribute.String("source", src)))
	}

	mp := metric.WithAttributes(attribute.String("model", model), attribute.String("provider", provider))
	im.tokens.Add(ctx, e.FreshInput, withTier(model, provider, "input"))
	im.tokens.Add(ctx, e.CacheRead, withTier(model, provider, "cache_read"))
	im.tokens.Add(ctx, e.CacheWrite-e.CacheWrite1h, withTier(model, provider, "cache_write_5m"))
	im.tokens.Add(ctx, e.CacheWrite1h, withTier(model, provider, "cache_write_1h"))
	im.tokens.Add(ctx, e.OutputTokens, withTier(model, provider, "output"))

	if e.CostUSD > 0 {
		im.cost.Add(ctx, e.CostUSD, mp)
		// Only the dollars of the tiers priced from a fallback rate (#1248). It is often 0: add it
		// anyway, so the series exists and the panel reads 0 and not "no data". Do not feed it
		// PriceEstimated: that marks the SAVING (penalty_unknown), not the rate.
		im.estimatedCost.Add(ctx, e.FallbackRateCostUSD, mp)
	}

	if elapsed > 0 {
		im.duration.Record(ctx, elapsed.Seconds(), metric.WithAttributes(
			attribute.String("model", model), attribute.String("provider", provider), attribute.Bool("stream", e.Stream)))
	}
	if e.Stream && e.TTFBMs > 0 && !e.SSEBuffered {
		im.ttfb.Record(ctx, e.TTFBMs/1000, mp)
	}
	if e.CGLatencyMs > 0 {
		im.added.Record(ctx, e.CGLatencyMs/1000, metric.WithAttributes(attribute.String("model", model)))
	}
	im.observeCacheMiss(ctx, e, model)
	im.observeComponents(ctx, e)
}

// observeComponents books the time and the failures of each component that ran on this request.
// A request whose components acted but were all reverted was forwarded unchanged, which is the
// fail-open (spec 5.5). A bypass is the user's choice and is not one.
func (im *InferenceMetrics) observeComponents(ctx context.Context, e *dash.Event) {
	for _, c := range e.Components {
		name := im.component(c.Component)
		if c.DurationMs > 0 {
			im.compDuration.Record(ctx, c.DurationMs/1000, metric.WithAttributes(attribute.String("component", name)))
		}
		if reason := componentFailure(c); reason != "" {
			im.compFailures.Add(ctx, 1, metric.WithAttributes(
				attribute.String("component", name), attribute.String("reason", reason)))
		}
	}
	if e.UncompressedReason == dash.ReasonReverted {
		im.failOpen.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", "all_reverted")))
	}
}

// componentFailure names why a component row counts as a failure, or "" when it does not.
// A panic is told from an error by the text the pipeline gives it ("panic: ...").
func componentFailure(c dash.CompRow) string {
	switch {
	case strings.HasPrefix(c.Err, "panic:"):
		return "panic"
	case c.Err != "":
		return "error"
	case c.Reverted:
		return "reverted"
	}
	return ""
}

// component keeps the label inside the shipped list: any other name is "other".
func (im *InferenceMetrics) component(name string) string {
	if im.components == nil || im.components[name] {
		return name
	}
	return "other"
}

// operator bounds the "operator" label on llm.plugin.* the same way component bounds "component"
// (round-1 review, non-blocking): a value outside the shipped list (a registered component's own
// operator name, every operator outside the registry, or the sweep's own operator) reads "other",
// so an unbounded operator name never opens a new series.
func (im *InferenceMetrics) operator(name string) string {
	if im.operators == nil || im.operators[name] {
		return name
	}
	return "other"
}

// observePing books one keep-alive ping row as ok, failed or timeout. A ping that ran to the
// keeper's timeout writes a row marked dash.StopTimeoutEstimated (#754), so it is reported as
// timeout, and its cost is the keeper's projection, not a measured figure. A skipped ping leaves no
// row, so skipped is not reported here.
//
// A split keep-alive (e.PluginOperator set, #1888 / cortex#2629) books only the reduced ping's own
// share here (e.KeepAlivePingCostUSD, already split and clamped in accrec -- see
// accrec.KeepAlivePluginSplit.PingCostUSD -- so this reads a field and does no cost math of its own,
// #1888 round-1 review), and its sweep share goes to observePlugin, llm.plugin.*, never here and never
// to llm.inference.*. A plain keep-alive keeps reporting the whole call, as before this PR: e.PluginOperator
// is then "" and pingCostUSD falls back to e.CostUSD.
func (im *InferenceMetrics) observePing(ctx context.Context, e *dash.Event, model string) {
	outcome := "ok"
	switch {
	case e.StopReason == dash.StopTimeoutEstimated:
		outcome = "timeout"
	case e.Status < 200 || e.Status > 299:
		outcome = "failed"
	}
	im.pings.Add(ctx, 1, metric.WithAttributes(attribute.String("model", model), attribute.String("outcome", outcome)))
	pingCostUSD := e.CostUSD
	if e.PluginOperator != "" {
		pingCostUSD = e.KeepAlivePingCostUSD
	}
	if pingCostUSD > 0 {
		attrs := metric.WithAttributes(attribute.String("model", model))
		im.pingCost.Add(ctx, pingCostUSD, attrs)
		if outcome == "timeout" {
			im.pingEstimatedCost.Add(ctx, pingCostUSD, attrs) // a sub-set of pingCost, never added to it
		}
	}
	if e.PluginOperator != "" {
		im.observePlugin(ctx, model, e.PluginOperator, e.PluginUsage, e.PluginCostUSD, e.PluginEstimatedCostUSD)
	}
}

// observePlugin books one host-own context-operator spend to llm.plugin.*: today a split keep-alive's
// sweep share (observePing, e.PluginOperator == accrec.SweepOperator, #1888 / cortex#2629) and every
// other context operator's own model call (ObserveOperatorSpend, accrec.CallOperatorSpends, #1894 /
// cortex#2635) share this one path, so neither needs its own metric. Attributes match the Cortex
// counterpart's (cortex#2629) exactly, so the two hosts push the same series: "model", "tier" on the
// token counter, plus "operator" on every instrument. No unit: a Prometheus remote-write series name
// must stay the same in both hosts, and a unit would change it.
func (im *InferenceMetrics) observePlugin(ctx context.Context, model, operator string, usage accountant.CallUsage, costUSD, estimatedCostUSD float64) {
	op := attribute.String("operator", im.operator(operator))
	tier := func(name string) metric.AddOption {
		return metric.WithAttributes(attribute.String("model", model), attribute.String("tier", name), op)
	}
	im.pluginTokens.Add(ctx, int64(usage.Input), tier("input"))
	im.pluginTokens.Add(ctx, int64(usage.CacheRead), tier("cache_read"))
	im.pluginTokens.Add(ctx, int64(usage.CacheWrite-usage.CacheWrite1h), tier("cache_write_5m"))
	im.pluginTokens.Add(ctx, int64(usage.CacheWrite1h), tier("cache_write_1h"))
	im.pluginTokens.Add(ctx, int64(usage.Output), tier("output"))
	if costUSD > 0 {
		attrs := metric.WithAttributes(attribute.String("model", model), op)
		im.pluginCost.Add(ctx, costUSD, attrs)
		im.pluginEstimatedCost.Add(ctx, estimatedCostUSD, attrs)
	}
}

// ObserveOperatorSpend books every context operator's own model-call spend a request's ledger priced
// (accrec.CallOperatorSpends), beyond a keep-alive's sweep share, which observePing already books
// (#1888): the two never overlap, since a keep-alive's calls never reach a request's own ops (#1894,
// cortex#2635). A panic costs the metric only: the caller recovers it, as every other Observe* does.
func (im *InferenceMetrics) ObserveOperatorSpend(spends []accrec.OperatorSpend) {
	if im == nil {
		return
	}
	ctx := context.Background()
	for _, s := range spends {
		im.observePlugin(ctx, label(s.Model), s.Operator, s.Usage, s.CostUSD, s.EstimatedCostUSD)
	}
}

// observeCacheMiss counts a real request that missed the cache, by cause, and prices the miss.
func (im *InferenceMetrics) observeCacheMiss(ctx context.Context, e *dash.Event, model string) {
	cause, miss := missCause(e)
	if !miss {
		return
	}
	attrs := metric.WithAttributes(attribute.String("model", model), attribute.String("cause", cause))
	im.cacheMisses.Add(ctx, 1, attrs)
	if usd := im.missCostUSD(e); usd > 0 {
		im.cacheMissCost.Add(ctx, usd, attrs)
	}
}

// missCostUSD is the avoidable write premium (docs/metrics/spec.md 5.4). The verdict and the
// pricing math are cachecause.MissCostUSD (issue #1398); this is a thin call into it with the
// event's own fields.
func (im *InferenceMetrics) missCostUSD(e *dash.Event) float64 {
	return cachecause.MissCostUSD(context.Background(), im.prices, e.Model, time.UnixMilli(e.TS), e.FreshInput, e.CacheRead, e.CacheWrite, e.CacheWrite1h)
}

// missCause maps the event's reason and cause to the spec's set: ttl_expiry, prefix_change,
// model_changed, compaction_after_rewrite, bypass_flip, concurrent, unexplained, cold_start,
// other. The verdict is cachecause.MissCause (issue #1398); this is a thin call into it with the
// event's own fields.
func missCause(e *dash.Event) (string, bool) {
	return cachecause.MissCause(e.CacheMissReason, e.CacheMissCause, e.PrefixCompared, e.CacheWrite)
}

func withTier(model, provider, tier string) metric.AddOption {
	return metric.WithAttributes(attribute.String("model", model), attribute.String("provider", provider),
		attribute.String("tier", tier))
}

// label keeps an empty model or provider from becoming an empty label value.
func label(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// statusClass groups an HTTP status. Status 0 means no upstream answer was recorded.
func statusClass(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500:
		return "5xx"
	}
	return "none"
}

// errorSource says who caused a failed request, as far as the proxy knows. Status 0 is not an error:
// the request never reached the upstream path (a refusal at the door, a bypass). dashcapture.go's
// failed() makes the same call.
//
//	5xx   upstream  the provider failed, or the proxy could not reach it (the proxy writes the 502)
//	4xx   upstream  the provider refused the request
//
// The proxy does not record a client that hung up, so no request is labelled "client" yet. Each 4xx
// is labelled upstream because the provider is the one that answered. A later change can split a
// client cancel out once the proxy records it (spec 5.1, `source`).
func errorSource(status int) string {
	if status >= 400 {
		return "upstream"
	}
	return ""
}
