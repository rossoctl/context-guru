package accrec

import (
	"math"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// claudeTable prices the Claude model splitReport uses, long-context included (#1888 /
// cortex#2629): the same sample eventcost_test.go uses.
func claudeTable(t *testing.T) *modelinfo.Table {
	t.Helper()
	tb, err := modelinfo.ParseTable([]byte(`
models:
  - {match: "aws/claude-sonnet-5", in: 1.52, out: 7.60}
`))
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

// nonClaudeTable prices a model Resolved marks CacheReadFallback on (no source states a
// cache-read rate, and it is not a Claude model), so KeepAlivePluginSpend's estimated share is
// exercised.
func nonClaudeTable(t *testing.T) *modelinfo.Table {
	t.Helper()
	tb, err := modelinfo.ParseTable([]byte(`
models:
  - {match: "openai/gpt-4", in: 2.5, out: 10}
`))
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

// TestKeepAlivePluginSpendAddsUpToTheWholeCall is the regression case for the long-context
// threshold (accountant's TestSplitCallPromptTokensMatchesTheWholeCall, cortex#2622 review
// comment): at CacheRead 199,700 the whole call's prompt (200,300 with the 600 fresh input) sits
// above the 200k premium threshold; at 1,800 it sits below. Both must still split so the sweep's
// own share (KeepAlivePluginSpend) and the ping's own share add up to the whole call's cost,
// priced once at the SAME tier on both parts (#1888 / cortex#2629, #1844).
func TestKeepAlivePluginSpendAddsUpToTheWholeCall(t *testing.T) {
	for _, cacheRead := range []int64{199_700, 1_800} {
		r := splitReport()
		r.Model = "aws/claude-sonnet-5"
		r.CacheRead, r.FreshInput, r.Output = cacheRead, 600, 300
		r.SweepAnswerUSD = 0.01
		r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}
		pricer := claudeTable(t)
		at := time.Now()

		usd, est, usage, ok := KeepAlivePluginSpend(r, pricer, at)
		if !ok {
			t.Fatalf("cacheRead=%d: want a sweep", cacheRead)
		}
		if est != 0 {
			t.Errorf("cacheRead=%d: estimated = %v, want 0: aws/claude-sonnet-5 states its own cache-read rate", cacheRead, est)
		}
		if want := (accountant.CallUsage{Usage: accountant.Usage{Input: 600}, Output: 300}); usage != want {
			t.Errorf("cacheRead=%d: sweep usage = %+v, want %+v", cacheRead, usage, want)
		}

		ping, _ := KeepAliveEntriesAs(r, "h", "t")
		pingCall := accountant.ModelCall{Model: r.Model, PromptTokens: ping.PromptTokens, Usage: ping.Usage}
		pingCost, _ := CallCostOf(pricer, pingCall, at)
		if pingCost == nil {
			t.Fatalf("cacheRead=%d: the ping's own share did not price", cacheRead)
		}
		whole := accountant.ModelCall{Model: r.Model, PromptTokens: cacheRead + 600,
			Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 600, CacheRead: int(cacheRead)}, Output: 300}}
		wholeCost, _ := CallCostOf(pricer, whole, at)
		if wholeCost == nil {
			t.Fatalf("cacheRead=%d: the whole call did not price", cacheRead)
		}
		if got, want := usd+*pingCost, *wholeCost; math.Abs(got-want) > 1e-12 {
			t.Errorf("cacheRead=%d: sweep %v + ping %v = %v, want the whole call %v", cacheRead, usd, *pingCost, got, want)
		}
	}
}

// TestKeepAlivePluginSpendNoSweepIsNotOK: a plain keep-alive (no SweepAnswerUSD) carries no
// plugin spend, so a host pushes nothing new and keeps reporting the whole call as before.
func TestKeepAlivePluginSpendNoSweepIsNotOK(t *testing.T) {
	r := splitReport()
	r.Model = "aws/claude-sonnet-5"
	r.CacheRead, r.FreshInput, r.Output = 50_000, 600, 300
	if usd, est, usage, ok := KeepAlivePluginSpend(r, claudeTable(t), time.Now()); ok || usd != 0 || est != 0 || usage != (accountant.CallUsage{}) {
		t.Errorf("a plain keep-alive claimed a plugin spend: usd=%v est=%v usage=%+v ok=%v", usd, est, usage, ok)
	}
}

// TestKeepAlivePluginSpendNilPricerIsNotOK: no pricer, no money, same rule CallCostOf states.
func TestKeepAlivePluginSpendNilPricerIsNotOK(t *testing.T) {
	r := splitReport()
	r.Model = "aws/claude-sonnet-5"
	r.CacheRead, r.FreshInput, r.Output = 50_000, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}
	if _, _, _, ok := KeepAlivePluginSpend(r, nil, time.Now()); ok {
		t.Error("a nil pricer must not claim a plugin spend")
	}
}

// TestKeepAlivePluginSpendEstimatedIsTheFallbackPart: when the sweep's own read tier prices from a
// fallback rate (no source states one, and the model is not Claude), estimatedUSD is that part of
// usd, the same rule llm.inference.estimated_cost_usd uses for FallbackRateCostUSD (#1248).
func TestKeepAlivePluginSpendEstimatedIsTheFallbackPart(t *testing.T) {
	r := splitReport()
	r.Model = "openai/gpt-4"
	r.OneHour = true
	r.CacheRead, r.CacheWrite, r.CacheWrite1h, r.FreshInput, r.Output = 90_000, 30, 30, 600, 300
	r.SweepAnswerUSD = 0.02
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, CacheRead: 40_000, Output: 300}
	pricer := nonClaudeTable(t)

	usd, est, usage, ok := KeepAlivePluginSpend(r, pricer, time.Now())
	if !ok {
		t.Fatal("want a sweep")
	}
	if est <= 0 || est > usd {
		t.Errorf("estimated = %v, want a positive part of usd = %v (the sweep's own cache-read fallback)", est, usd)
	}
	if usage.CacheRead != 40_000 {
		t.Errorf("sweep usage cache read = %d, want 40,000", usage.CacheRead)
	}
}
