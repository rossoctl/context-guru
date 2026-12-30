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

		split, ok := KeepAlivePluginSpend(r, pricer, at)
		if !ok {
			t.Fatalf("cacheRead=%d: want a sweep", cacheRead)
		}
		if split.EstimatedCostUSD != 0 {
			t.Errorf("cacheRead=%d: estimated = %v, want 0: aws/claude-sonnet-5 states its own cache-read rate", cacheRead, split.EstimatedCostUSD)
		}
		if want := (accountant.CallUsage{Usage: accountant.Usage{Input: 600}, Output: 300}); split.Usage != want {
			t.Errorf("cacheRead=%d: sweep usage = %+v, want %+v", cacheRead, split.Usage, want)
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
		if got, want := split.CostUSD+*pingCost, *wholeCost; math.Abs(got-want) > 1e-12 {
			t.Errorf("cacheRead=%d: sweep %v + ping %v = %v, want the whole call %v", cacheRead, split.CostUSD, *pingCost, got, want)
		}

		// r.CostUSD is 0 by default on splitReport() (no keeper price was set on the report), so the
		// clamp in PingCostUSD's own comment applies here: it floors at 0 rather than go negative.
		// TestKeepAlivePluginSpendPingShareMatchesTheReportsWholeCall below exercises the normal case,
		// with r.CostUSD set to the same whole call this test prices.
		if split.PingCostUSD != 0 {
			t.Errorf("cacheRead=%d: ping share = %v, want 0 (r.CostUSD is unset on this report)", cacheRead, split.PingCostUSD)
		}
	}
}

// TestKeepAlivePluginSpendPingShareMatchesTheReportsWholeCall: PingCostUSD is r.CostUSD minus the
// sweep's own share, the split the host no longer computes itself (#1888 round-1 review).
func TestKeepAlivePluginSpendPingShareMatchesTheReportsWholeCall(t *testing.T) {
	r := splitReport()
	r.Model = "aws/claude-sonnet-5"
	r.CacheRead, r.FreshInput, r.Output = 50_000, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}
	pricer := claudeTable(t)
	at := time.Now()

	split, ok := KeepAlivePluginSpend(r, pricer, at)
	if !ok {
		t.Fatal("want a sweep")
	}
	// The keeper's own whole-call price, independent of this split (as proxyapp.dashEmitter sets
	// ev.CostUSD = r.CostUSD): here the same number CallCostOf would give the whole usage, so the two
	// shares add up to it exactly.
	whole := accountant.ModelCall{Model: r.Model, PromptTokens: 50_600,
		Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 600, CacheRead: 50_000}, Output: 300}}
	wholeCost, _ := CallCostOf(pricer, whole, at)
	if wholeCost == nil {
		t.Fatal("the whole call did not price")
	}
	r.CostUSD = *wholeCost

	split, ok = KeepAlivePluginSpend(r, pricer, at)
	if !ok {
		t.Fatal("want a sweep")
	}
	if got, want := split.PingCostUSD, r.CostUSD-split.CostUSD; math.Abs(got-want) > 1e-12 {
		t.Errorf("ping share = %v, want %v (r.CostUSD - the sweep's own share)", got, want)
	}
	if got, want := split.PingCostUSD+split.CostUSD, r.CostUSD; math.Abs(got-want) > 1e-12 {
		t.Errorf("ping %v + sweep %v = %v, want r.CostUSD %v", split.PingCostUSD, split.CostUSD, got, want)
	}
}

// TestKeepAlivePluginSpendPingShareNeverGoesNegative: if the sweep's own share is somehow priced
// above r.CostUSD (a rate change between the keeper's own pricing and this emit-time pricing,
// PingCostUSD's own comment), PingCostUSD floors at 0 rather than go negative.
func TestKeepAlivePluginSpendPingShareNeverGoesNegative(t *testing.T) {
	r := splitReport()
	r.Model = "aws/claude-sonnet-5"
	r.CacheRead, r.FreshInput, r.Output = 50_000, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}
	r.CostUSD = 0 // smaller than any positive sweep share this prices

	split, ok := KeepAlivePluginSpend(r, claudeTable(t), time.Now())
	if !ok {
		t.Fatal("want a sweep")
	}
	if split.CostUSD <= 0 {
		t.Fatal("want a positive sweep share, to make the case interesting")
	}
	if split.PingCostUSD != 0 {
		t.Errorf("ping share = %v, want 0 (clamped, r.CostUSD %v < sweep share %v)", split.PingCostUSD, r.CostUSD, split.CostUSD)
	}
}

// TestKeepAlivePluginSpendNoSweepIsNotOK: a plain keep-alive (no SweepAnswerUSD) carries no
// plugin spend, so a host pushes nothing new and keeps reporting the whole call as before.
func TestKeepAlivePluginSpendNoSweepIsNotOK(t *testing.T) {
	r := splitReport()
	r.Model = "aws/claude-sonnet-5"
	r.CacheRead, r.FreshInput, r.Output = 50_000, 600, 300
	if split, ok := KeepAlivePluginSpend(r, claudeTable(t), time.Now()); ok || split != (KeepAlivePluginSplit{}) {
		t.Errorf("a plain keep-alive claimed a plugin spend: %+v ok=%v", split, ok)
	}
}

// TestKeepAlivePluginSpendNilPricerIsNotOK: no pricer, no money, same rule CallCostOf states.
func TestKeepAlivePluginSpendNilPricerIsNotOK(t *testing.T) {
	r := splitReport()
	r.Model = "aws/claude-sonnet-5"
	r.CacheRead, r.FreshInput, r.Output = 50_000, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}
	if _, ok := KeepAlivePluginSpend(r, nil, time.Now()); ok {
		t.Error("a nil pricer must not claim a plugin spend")
	}
}

// TestKeepAlivePluginSpendEstimatedIsTheFallbackPart: when the sweep's own read tier prices from a
// fallback rate (no source states one, and the model is not Claude), EstimatedCostUSD is that part
// of CostUSD, the same rule llm.inference.estimated_cost.usd uses for FallbackRateCostUSD (#1248).
func TestKeepAlivePluginSpendEstimatedIsTheFallbackPart(t *testing.T) {
	r := splitReport()
	r.Model = "openai/gpt-4"
	r.OneHour = true
	r.CacheRead, r.CacheWrite, r.CacheWrite1h, r.FreshInput, r.Output = 90_000, 30, 30, 600, 300
	r.SweepAnswerUSD = 0.02
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, CacheRead: 40_000, Output: 300}
	pricer := nonClaudeTable(t)

	split, ok := KeepAlivePluginSpend(r, pricer, time.Now())
	if !ok {
		t.Fatal("want a sweep")
	}
	if split.EstimatedCostUSD <= 0 || split.EstimatedCostUSD > split.CostUSD {
		t.Errorf("estimated = %v, want a positive part of the sweep's own cost %v", split.EstimatedCostUSD, split.CostUSD)
	}
	if split.Usage.CacheRead != 40_000 {
		t.Errorf("sweep usage cache read = %d, want 40,000", split.Usage.CacheRead)
	}
}

// TestKeepAlivePluginSpendEstimatedTiersWithTheWholeCall is the round-1 review regression: a
// tiered non-Claude model (the built-in OpenAI long-prompt tier, 2x cache-read above 272,000
// prompt tokens) whose whole call sits above that line must price the fallback part at the
// TIER-ADJUSTED rate, the same tier CostUSD itself prices at (CallCostOf picks its rate at
// sweep.Call.PromptTokens, the whole call's prompt) -- not at the base, untiered rate.
func TestKeepAlivePluginSpendEstimatedTiersWithTheWholeCall(t *testing.T) {
	tb, err := modelinfo.ParseTable([]byte("models:\n  - match: gpt-5.5\n    in: 2.5\n    out: 10\n"))
	if err != nil {
		t.Fatal(err)
	}
	r := splitReport()
	r.Model = "gpt-5.5"
	// 280,600 whole prompt tokens: above the built-in 272,000 long-prompt line (modelinfo.BuiltinTier).
	r.CacheRead, r.FreshInput, r.Output = 280_000, 600, 300
	r.SweepAnswerUSD = 0.05
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, CacheRead: 40_000, Output: 300}

	split, ok := KeepAlivePluginSpend(r, tb, time.Now())
	if !ok {
		t.Fatal("want a sweep")
	}
	baseFallback := 40_000.0 * 2.5e-6 * modelinfo.AnthropicCacheReadFrac
	wantTiered := baseFallback * 2 // openAILongPromptTier's ReadMult
	if math.Abs(split.EstimatedCostUSD-wantTiered) > 1e-12 {
		t.Errorf("estimated = %v, want %v (the tier-adjusted fallback; the base, untiered rate would give %v)",
			split.EstimatedCostUSD, wantTiered, baseFallback)
	}
	if split.EstimatedCostUSD > split.CostUSD {
		t.Errorf("estimated %v exceeds the sweep's own cost %v", split.EstimatedCostUSD, split.CostUSD)
	}
}
