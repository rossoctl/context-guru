package dash

import (
	"context"
	"math"

	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// Read-time valuation of figures the store recorded without pricing.
//
// The store holds absolutes, the rates live outside it, and a dollar figure is therefore computed
// on every query rather than frozen into a row. Two things are valued here.
//
// 1. request_components.saved_usd on a row the accountant library did not price: priced_by 'none'
// (a fallback) or '' (written before the accountant switch). Both book no first-removal/replay
// split and are counted apart as unpriced (SavedUSDUnpricedRows), not valued at read time — a row
// with priced_by '' used to be valued here by a read-time formula over its own tokens
// (Event.ComponentSavedUSD), but context-guru#1123 dropped that: such rows are old enough now that
// read-time support for them was removed rather than replaced. A '' row that already carries a
// real stored saved_usd (most of them, written by the pre-accountant pricing code) keeps that
// figure in the component's plain SavedUSD total; only the split and the decomposition's
// cross-check are unknown for it.
//
// 2. The bill split by tier. Nothing stores per-tier cost, only per-tier TOKENS, so "how much
// of this bill could compaction ever have touched?" was unanswerable — and every savings
// percentage on the page was therefore divided by a bill that is mostly OUTPUT tokens, which
// no input-side transformation can reach. Measured on production: 67% of the bill is output,
// so a saving reported as 0.28% of spend is 0.87% of the spend it could address.

// TierCosts is the filtered window's bill split into the four tiers the provider charges on,
// priced on read. Absent (nil) rather than zeroed when no rates are available.
type TierCosts struct {
	FreshUSD      float64 `json:"fresh_usd"`
	CacheReadUSD  float64 `json:"cache_read_usd"`
	CacheWriteUSD float64 `json:"cache_write_usd"`
	OutputUSD     float64 `json:"output_usd"`
	// AddressableUSD is the INPUT side — fresh + cache read + cache write. It is the only
	// part of the bill a context transformation can act on, and so the only denominator a
	// compaction saving may honestly be expressed as a percentage of. Output tokens are the
	// model's own generation; removing transcript content does not shorten them.
	AddressableUSD float64 `json:"addressable_usd"`
	// TotalUSD is all four tiers at today's rates. StoredUSD is SUM(cost_usd) over the same
	// rows, priced when each request was served. They are shown together on purpose: the gap
	// between them is rate drift over the window, and a split that silently disagreed with
	// the billed total would be worse than no split at all.
	TotalUSD  float64 `json:"total_usd"`
	StoredUSD float64 `json:"stored_usd"`
	// FrozenReadUSD prices the tokens cache-aware compaction deliberately left alone at the
	// cache-READ rate they were actually billed at — per row, min(frozen_tokens, cache_read).
	// The clamp is load-bearing, not defensive: the frozen count is what compaction DECLINED to
	// touch and cache_read is what the provider actually served from cache, and the first is not
	// bounded by the second. On 4.0% of the rows that recorded a freeze (3,004 of 75,185) the
	// frozen count EXCEEDS that request's cache_read, by 73.2M tokens in total; those tokens were
	// billed fresh or written, so pricing them at the read rate prices a tier they were never
	// charged at. Clamped rather than dropped, which is the conservative direction this file
	// already errs in. This is the benefit half of SafetyCost, which the panel has always
	// promised ("its benefit is the cache reads it preserved") and never computed.
	// FrozenWriteRiskUSD is what re-creating that same prefix instead would have ADDED — the
	// spread between the write and read rates, i.e. what the freeze bought. It is built from the
	// same clamped count, so it inherits the clamp rather than the error.
	FrozenReadUSD      float64 `json:"frozen_read_usd"`
	FrozenWriteRiskUSD float64 `json:"frozen_write_risk_usd"`
	// Requests is how many priced requests are behind these figures; Uncovered is how many
	// were left out because their model has no rate or their accounting was incomplete.
	Requests  int64 `json:"requests"`
	Uncovered int64 `json:"uncovered_requests"`
}

// TierCosts prices the window by tier. Read-only, one row per model.
func (d *DB) TierCosts(f Filter, p modelinfo.Pricer) (*TierCosts, error) {
	if d == nil || p == nil {
		return nil, nil
	}
	cond, args := f.where()
	// Incomplete accounting is excluded, not priced as zero: Event.Price refuses to price
	// such a request at all, and an estimate that quietly included them would report a
	// smaller bill than the one that was billed.
	rows, err := d.sql.QueryContext(d.readCtx(), `SELECT r.model, COUNT(*),
		COALESCE(SUM(r.fresh_input),0), COALESCE(SUM(r.cache_read),0), COALESCE(SUM(r.cache_write),0),
		COALESCE(SUM(r.output_tokens),0), COALESCE(SUM(MIN(r.frozen_tokens, r.cache_read)),0),
		COALESCE(SUM(r.cost_usd),0)
		FROM requests r WHERE `+cond+` AND r.token_accounting = 'complete' GROUP BY r.model`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &TierCosts{}
	any := false
	for rows.Next() {
		var model string
		var n, fresh, read, write, output, frozen int64
		var stored float64
		if err := rows.Scan(&model, &n, &fresh, &read, &write, &output, &frozen, &stored); err != nil {
			return nil, err
		}
		price, ok := p.Price(context.Background(), model)
		if !ok || price.Zero() {
			out.Uncovered += n
			continue
		}
		any = true
		out.Requests += n
		out.FreshUSD += float64(fresh) * price.Input
		out.CacheReadUSD += float64(read) * price.CacheRead
		out.CacheWriteUSD += float64(write) * price.CacheWrite
		out.OutputUSD += float64(output) * price.Output
		out.FrozenReadUSD += float64(frozen) * price.CacheRead
		if spread := price.CacheWrite - price.CacheRead; spread > 0 {
			out.FrozenWriteRiskUSD += float64(frozen) * spread
		}
		out.StoredUSD += stored
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !any {
		return nil, nil // absent, not a bill of zero
	}
	out.AddressableUSD = out.FreshUSD + out.CacheReadUSD + out.CacheWriteUSD
	out.TotalUSD = out.AddressableUSD + out.OutputUSD
	return out, nil
}

// DecomposeComponentSavedUSD splits each component's dollar value into the two halves it is
// made of — the FIRST removal of a piece of content, and every later turn that same removal
// was re-earned on — and prices each at the tier the requests behind it actually paid.
//
// WHY THIS EXISTS. This dashboard and the proxy's own /stats endpoint report opposite signs
// for the same component. On measured traffic extract_llm reads +$1.40 saved here and
// −$0.82 there, and until now nothing on either surface acknowledged the other existed. The
// gap is not a disagreement about facts; it is one arithmetic step:
//
//   - /stats prices each piece of removed content ONCE. That answers "did this turn's call
//     pay for itself?"
//   - This dashboard prices it on every turn it stayed removed for, because the agent
//     re-sends its whole transcript each turn and content we removed at turn k is still
//     absent at turns k+1…N. That answers "has this component paid for itself across the
//     sessions it ran in?"
//
// Both are defensible and they differ by the replay multiple — 51.9x for extract_llm. A
// reader cannot check either number, or understand why a component is green here and red in
// an operator's terminal, unless both halves are on screen. So both are.
//
// It needs no new column: request_components already stores saved_gross and saved_unique per
// component per request, which is exactly the decomposition, and the tiers are on the
// request. Everything here is valued at READ time from those, over every priced row rather
// than only the un-backfilled ones, which is also what makes it a cross-check on the stored
// figure — see ComponentRow.SavedUSDDecomposed.
func (d *DB) DecomposeComponentSavedUSD(f Filter, p modelinfo.Pricer, out []*ComponentRow) error {
	if d == nil || p == nil || len(out) == 0 {
		return nil
	}
	cond, args := f.where()
	groups, err := d.componentGroups(cond, args)
	if err != nil {
		return err
	}
	return decomposeFromGroups(groups, p, out)
}

// decomposeFromGroups is DecomposeComponentSavedUSD over groups already read (componentGroups), so
// the Components tab can value its rows without a second pass over the table.
//
// context-guru#1123: a row the accountant library did not price (priced_by ” or 'none') used to be
// valued here by a read-time formula over its own tokens, for priced_by ” only. The product
// decision is that such rows are old enough now that read-time support for them is dropped rather
// than replaced: they contribute nothing to the decomposition, the same as a fallback ('none') row
// always did. Their raw stored saved_usd (if any) still counts in the component's plain SavedUSD
// total elsewhere (components()); only the first-removal/replay SPLIT and the decomposition's
// cross-check are unknown for them now.
func decomposeFromGroups(cgroups map[compGroupKey]*compGroup, p modelinfo.Pricer, out []*ComponentRow) error {
	if p == nil || len(out) == 0 {
		return nil
	}
	by := make(map[string]*ComponentRow, len(out))
	for _, c := range out {
		by[c.Component] = c
	}
	// Rows scanned per component, and how many of them had unique differing from gross. This is a
	// TOKEN-level diagnostic (what decides whether `unique` is a dedup measurement at all — see the
	// flag below) and does not depend on whether the row was priced: it covers every accountant-priced
	// row, and every other row that removed something and whose own accounting was complete, exactly
	// as it did before context-guru#1123 — only the DOLLAR split below is now limited to priced rows.
	seen, differ := map[string]int64{}, map[string]int64{}
	for k, g := range cgroups {
		switch {
		case k.acc:
		case k.gross && k.complete:
		default:
			continue
		}
		seen[k.comp] += g.runs
		differ[k.comp] += g.nDiff
	}
	// Rows the accountant library priced carry their split already (saved_first_usd and
	// saved_replay_usd): it is summed as stored, never re-priced, because the library priced from
	// the thread's history, which the row does not keep. A row it did not price (priced_by 'none' or
	// '') contributes nothing here — see the file doc for why.
	for k, g := range cgroups {
		if !k.acc {
			continue
		}
		if c, ok := by[k.comp]; ok {
			c.SavedUSDFirstRemoval += g.firstUSD
			c.SavedUSDReplay += g.replayUSD
			// The stored side of the cross-check is saved_usd, which nets the costs (added tokens,
			// breaks): they are part of this side too, so the two agree on an accountant row.
			costs := g.usd - g.firstUSD - g.replayUSD
			c.SavedUSDDecomposedStored += g.usd
			c.SavedUSDCosts += costs
		}
	}
	for _, c := range out {
		c.SavedUSDDecomposed = c.SavedUSDFirstRemoval + c.SavedUSDReplay + c.SavedUSDCosts
		// The costs the accountant library netted into saved_usd (added tokens, breaks) are part of the verdict.
		// /stats reports saved_usd, and this field is documented as what /stats reports: leaving them out showed a
		// component that loses money as a gain (context-guru#768 B6: saved_usd -$0.0302, this field +$0.0113).
		c.NetUSDFirstRemoval = c.SavedUSDFirstRemoval + c.SavedUSDCosts - c.LLMCostUSD
		if c.SavedUSDFirstRemoval > 0 {
			// The amortized verdict (replay and costs included) over the first-removal credit, as the replay cap
			// computes it: a component whose costs exceed its credit must not print a gain.
			c.ReplayMultiple = math.Max(c.SavedUSDDecomposed, 0) / c.SavedUSDFirstRemoval
		}
		// Whether this component's `unique` is a DEDUP MEASUREMENT at all.
		//
		// Recorder.MarkUnique dedups on the content keys a component reports, and returns the
		// full saving unchanged when there are none (dash/capture.go). A component that reports
		// no key therefore has saved_unique identically equal to saved_gross on every turn, by
		// construction and not by measurement. Measured on the snapshot: 0 of 3,783 reformatter
		// rows differ, against 7,884 of 8,063 offload rows.
		//
		// DERIVED FROM THE ROWS, not from the component's kind. Keying it off
		// `Kind == "reformat"` was the same answer today and the wrong answer soon: the
		// reformatters are getting content-derived keys, and a kind-based flag could never
		// clear — it would go on printing "NOT a deduplicated figure" over figures that had
		// become real measurements, which is this dashboard's own worst failure mode, activated
		// by somebody else's merge. Counting rows self-corrects: a window whose rows dedup is
		// not flagged, a window of pre-fix rows still is, and neither depends on which
		// components happen to set keys.
		//
		// The row floor is because a component with two rows that happen to agree is not
		// evidence of anything. Below it the flag stays off: claiming a measurement is fake is
		// the more damaging error of the two.
		//
		// That matters because this function prices `unique` at the CACHE-WRITE rate, 12.5x a
		// read. For a reformatter that puts its entire saving in the expensive tier and reports
		// a replay multiple of exactly 1.00 — which on measured traffic is 77% of the whole
		// "credited once" figure, in the flattering direction, landing on the very verdict this
		// decomposition exists to make conservative.
		//
		// It is FLAGGED and not repriced. The agent re-sends the original bytes each turn, so
		// turns 2..N are almost certainly replays that belong at the read rate — but "almost
		// certainly" is not a measurement either, and silently moving the money on an inference
		// would be the same mistake in the other direction. The reformatters need a
		// content-derived key; until they have one the honest report is "we cannot say".
		const minRowsToJudge = 20
		c.UniqueRows, c.UniqueDiffRows = seen[c.Component], differ[c.Component]
		c.UniqueUnkeyed = c.UniqueRows >= minRowsToJudge && c.UniqueDiffRows == 0
	}
	return nil
}

// EstimateComponentSavedUSD counts, per component, the rows that removed content but whose value
// is unknown: a request the accountant library could not price (priced_by 'none'), and a row
// written before the accountant switch (priced_by ”, context-guru#1123). Both book no split and
// no estimate — the product decision is that such old rows get no read-time replacement, only the
// honest "we cannot say" signal (SavedUSDUnpricedRows), so the column reads n/a rather than a
// confident $0 (context-guru#768 B8). Nothing happens without a Pricer — an unpriced deployment
// keeps reading 0.00, which is the honest answer there.
//
// SavedUSDEstimated and SavedUSDEstimatedRows are always 0 now: the read-time estimate that used to
// fill them (the legacy per-component rule, Event.ComponentSavedUSD) is gone, not replaced. The two
// fields stay on ComponentRow for API stability.
func (d *DB) EstimateComponentSavedUSD(f Filter, p modelinfo.Pricer, out []*ComponentRow) error {
	if d == nil || p == nil || len(out) == 0 {
		return nil
	}
	cond, args := f.where()
	groups, err := d.componentGroups(cond, args)
	if err != nil {
		return err
	}
	return estimateFromGroups(groups, out)
}

// estimateFromGroups is EstimateComponentSavedUSD over groups already read (componentGroups).
func estimateFromGroups(cgroups map[compGroupKey]*compGroup, out []*ComponentRow) error {
	if len(out) == 0 {
		return nil
	}
	by := make(map[string]*ComponentRow, len(out))
	for _, c := range out {
		by[c.Component] = c
	}
	for k, g := range cgroups {
		if !k.gross || k.acc {
			continue // nothing removed, or a row the accountant priced: it carries a real figure, also when 0
		}
		if k.usd {
			continue // a legacy row (priced_by '') that already carries a real stored saved_usd: not unknown
		}
		// Not accountant-priced and no stored figure at all: a true fallback ('none'), or a legacy
		// row with no saved_usd (predates the saved_usd column), or a row whose own accounting was
		// incomplete. The component removed content, but the saving is unknown, not zero — counted
		// with the rows that could not be valued (context-guru#768 B8), never valued at read time.
		if c, ok := by[k.comp]; ok {
			c.SavedUSDUnpricedRows += g.runs
		}
	}
	for _, c := range out {
		c.NetUSDWithEstimate = c.SavedUSD + c.SavedUSDEstimated - c.LLMCostUSD
	}
	return nil
}
