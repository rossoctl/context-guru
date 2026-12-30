package accrec

import (
	"math"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// promptSizeNear is this file's own float tolerance helper (accrec has none shared across files).
func promptSizeNear(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// sonnet45BundledPrice is Claude Sonnet 4.5's real bundled long-context tier: above 200,000 prompt
// tokens the WHOLE call bills at 2x input, 2x cache read, 2x cache write and 1.5x output
// (https://platform.claude.com/docs/en/about-claude/pricing). This is the tier cortex#2622's review
// comment names: a keep-alive sweep split that crosses the line undercounts the bill because each
// part, priced at its own (smaller) size, never sees the 2x/1.5x rate.
func sonnet45BundledPrice() modelinfo.Price {
	return modelinfo.Price{Input: 3e-6, CacheRead: 0.3e-6, CacheWrite: 3.75e-6, Output: 15e-6,
		Tiers: [modelinfo.MaxTiers]modelinfo.PriceTier{
			{AbovePromptTokens: 200_000, InputMult: 2, ReadMult: 2, WriteMult: 2, OutputMult: 1.5},
		}}
}

// callUSD is the CallUSD of pricing res's ops alone, through accountant.Figure, the path the proxy's
// dashboard uses (dash.AccountantFigure) and the one accountant.CallCost documents as equal to.
func callUSD(t *testing.T, model string, res accountant.Result, p modelinfo.Price) float64 {
	t.Helper()
	fig := accountant.Figure(accountant.FigureInput{Model: model, Result: res}, modelinfo.OneModel(model, p))
	return fig.CallUSD
}

// pingSavingsUSD runs the report through PingSavings, the proxy's real booking path (proxy.PingSavings
// and proxy.BookPing both call accrec.PingSavings with the library's own Ops/Standalone), and prices
// the result.
func pingSavingsUSD(t *testing.T, r components.KeepAliveReport, p modelinfo.Price) (usd float64, ops int) {
	t.Helper()
	res, ok := PingSavings(r, nil, PingCalls{})
	if !ok {
		t.Fatal("ping not converted")
	}
	return callUSD(t, r.Model, res, p), len(res.Ops)
}

// TestKeepAliveEntriesAsSplitPricesTheWholeCallOnceAboveTheLongContextLine is the cortex#2622 regression:
// a sweep split whose WHOLE call crosses 200,000 prompt tokens must cost, split between the ping and the
// sweep, exactly what the same call costs priced once, not less. The figures are the exact ones named in
// the issue: $0.066210 if the split undercounts (each part under the line on its own) vs. $0.130170 for
// the call priced once (the whole call is above the line).
func TestKeepAliveEntriesAsSplitPricesTheWholeCallOnceAboveTheLongContextLine(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.FreshInput, r.Output = 199_700, 600, 300 // whole call: 200,600 prompt tokens, above 200,000
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}

	price := sonnet45BundledPrice()
	splitUSD, n := pingSavingsUSD(t, r, price)
	if n != 2 {
		t.Fatalf("ops = %d, want 2 (ping + sweep)", n)
	}

	// The whole call, priced once (no sweep question: the ping alone is the whole call).
	whole := r
	whole.SweepAnswerUSD, whole.SweepAnswer = 0, components.SweepAnswerTokens{}
	wholeUSD, wholeN := pingSavingsUSD(t, whole, price)
	if wholeN != 1 {
		t.Fatalf("whole ops = %d, want 1", wholeN)
	}

	if !promptSizeNear(wholeUSD, 0.130170) {
		t.Errorf("whole call priced once = %.6f, want 0.130170", wholeUSD)
	}
	if !promptSizeNear(splitUSD, wholeUSD) {
		t.Errorf("split total = %.6f, whole call priced once = %.6f: the split must not undercount", splitUSD, wholeUSD)
	}
	// The undercount this guards against, named for diagnosis: each part priced at its own (smaller)
	// size falls under the line and totals $0.066210, visibly less than the whole call.
	if promptSizeNear(splitUSD, 0.066210) {
		t.Fatalf("split total %.6f == the under-the-line undercount; PromptTokens is not reaching the price call", splitUSD)
	}
}

// TestKeepAliveEntriesAsPromptTokensMutationCheck proves the assertion above is PromptTokens's doing,
// not some other effect: with PromptTokens forced back to 0 on both parts (the pre-fix shape), the split
// undercounts by the exact $0.066210 vs $0.130170 difference the issue named.
func TestKeepAliveEntriesAsPromptTokensMutationCheck(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.FreshInput, r.Output = 199_700, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}

	ping, sweep := KeepAliveEntriesAs(r, r.Route, r.Thread)
	if ping.PromptTokens == 0 || sweep.Call.PromptTokens == 0 {
		t.Fatalf("PromptTokens not set: ping %d, sweep %d", ping.PromptTokens, sweep.Call.PromptTokens)
	}
	ping.PromptTokens, sweep.Call.PromptTokens = 0, 0 // undo the fix, by hand, to show what it prevents

	billing := accountant.Billing{Mode: accountant.BillingAPI}
	ops, _ := accountant.PingOps(ping, billing)
	ops.Ops = append(ops.Ops, *sweep)
	res := accountant.ComputeStandalone(ops)

	price := sonnet45BundledPrice()
	usd := callUSD(t, r.Model, res, price)
	if !promptSizeNear(usd, 0.066210) {
		t.Fatalf("with PromptTokens zeroed: split total = %.6f, want the undercount 0.066210", usd)
	}
}

// TestKeepAliveEntriesAsSplitUnderTheLineIsUnchanged is the small-split case the issue's fix must leave
// alone: a sweep split whose whole call stays under 200,000 prompt tokens prices the same whether
// PromptTokens is set or not, so the fix changes nothing for the common case.
func TestKeepAliveEntriesAsSplitUnderTheLineIsUnchanged(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.FreshInput, r.Output = 50_000, 600, 300 // whole call: 50,600 tokens, well under 200,000
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, Output: 300}

	ping, sweep := KeepAliveEntriesAs(r, r.Route, r.Thread)
	if ping.PromptTokens != 50_600 || sweep.Call.PromptTokens != 50_600 {
		t.Fatalf("PromptTokens = ping %d, sweep %d, want 50600 on both", ping.PromptTokens, sweep.Call.PromptTokens)
	}

	price := sonnet45BundledPrice()
	splitUSD, _ := pingSavingsUSD(t, r, price)

	whole := r
	whole.SweepAnswerUSD, whole.SweepAnswer = 0, components.SweepAnswerTokens{}
	wholeUSD, _ := pingSavingsUSD(t, whole, price)

	if !promptSizeNear(splitUSD, wholeUSD) {
		t.Errorf("under the line: split %.6f != whole %.6f", splitUSD, wholeUSD)
	}
}

// TestKeepAliveEntriesAsSetsPromptTokensOnSplitAndZeroOnFallback extends the existing split/fallback
// coverage (TestKeepAliveEntriesSplitsAFiveMinuteQuestion, TestKeepAliveEntriesAsFallsBackToTheWholeCallPing)
// with the new field: PromptTokens is the whole call's prompt size on both halves of a split, and 0 (not
// split: own size) on the fallback whole-call ping.
func TestKeepAliveEntriesAsSetsPromptTokensOnSplitAndZeroOnFallback(t *testing.T) {
	r := splitReport()
	r.CacheRead, r.CacheWrite, r.FreshInput, r.Output = 50000, 40, 600, 300
	r.SweepAnswerUSD = 0.01
	r.SweepAnswer = components.SweepAnswerTokens{FreshInput: 600, CacheWrite: 40, Output: 300}

	want := r.FreshInput + r.CacheRead + r.CacheWrite // 50,640
	p, s := KeepAliveEntries(r)
	if p.PromptTokens != want {
		t.Errorf("split ping PromptTokens = %d, want %d", p.PromptTokens, want)
	}
	if s == nil || s.Call.PromptTokens != want {
		t.Fatalf("split sweep PromptTokens = %+v, want %d", s, want)
	}

	// The fallback (no question): PromptTokens stays 0, the "not split" default.
	r.SweepAnswerUSD, r.SweepAnswer = 0, components.SweepAnswerTokens{}
	p, s = KeepAliveEntries(r)
	if s != nil {
		t.Fatalf("fallback sweep = %+v, want nil", s)
	}
	if p.PromptTokens != 0 {
		t.Errorf("fallback ping PromptTokens = %d, want 0", p.PromptTokens)
	}
}
