package proxy

import (
	"log/slog"

	"github.com/rossoctl/accountant"
	acmetrics "github.com/rossoctl/accountant/metrics"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"go.opentelemetry.io/otel/metric"
)

// NewMetricsSink returns the accountant sink for the savings counters, priced from prices. A nil
// prices gives zero money and marks every figure estimated.
func NewMetricsSink(m metric.Meter, prices modelinfo.Pricer, components ...string) (acmetrics.Observer, error) {
	var opts []acmetrics.Option
	if len(components) > 0 {
		opts = append(opts, acmetrics.WithComponents(components...))
	}
	return acmetrics.New(m, modelinfo.ChainRates(prices), opts...)
}

// observeMetrics hands one priced request to the sink. It runs after the request is answered. A
// panic in the sink costs the metric only: the request has been served (R46, R20).
func (c *capture) observeMetrics(res accountant.Result, usage accountant.Usage, output int) {
	if c == nil || c.metrics == nil || c.accReq == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("metrics: Observe panicked; this request books no metric", "panic", p)
		}
	}()
	c.metrics.Observe(acmetrics.Observation{Meta: c.accMeta, Usage: usage, Result: res, Output: output})
}

// observeOperatorSpend books every context operator's own model-call spend this request's ledger
// priced (accrec.CallOperatorSpends), to llm.plugin.* -- the same instruments a split keep-alive's
// sweep share uses (#1888), so one dashboard query sums both (context-guru#1894, cortex#2635). It
// runs after Compute, so it sees exactly which ops Compute refused or left a dry run. The proxy has no
// subscription detection (accBegin sets Billing.Mode to BillingAPI on every request), so money is true
// here today; the gate is kept so a future billing mode does not silently start a dollar figure for a
// call the request itself was not billed for. A panic costs the metric only. Nil-safe.
func (c *capture) observeOperatorSpend(res accountant.Result) {
	if c == nil || c.inference == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("metrics: operator spend panicked; this request books no llm.plugin metric", "panic", p)
		}
	}()
	money := c.accMeta.Billing.Mode == accountant.BillingAPI
	c.inference.ObserveOperatorSpend(accrec.CallOperatorSpends(res, c.pricer, c.start, money))
}
