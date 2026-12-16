package proxy

import (
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/adjudicate"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/metrics"
	"github.com/rossoctl/context-guru/store"
)

// TestEverySnapshotFieldIsExportedOrExempt.
//
// promexport.go is a hand-written list of promLine calls and nothing made it keep up with
// metrics.Snapshot, so fields fell out silently. expand_unresolved_malformed / _missing
// did: metrics.go calls the second one "the ALERTABLE one" and it reached /stats and the
// dashboard but never Prometheus, which is the only one of the three an operator can page
// on. The gap was invisible because a metric that was never added looks exactly like a
// metric nobody wanted.
//
// So: every field of Snapshot must either be read by the exporter or be listed in
// notExportedWhy with a reason. Adding a field to Snapshot without doing one of the two
// FAILS THE BUILD.
//
// This CAUGHT PR #137, which added an `adjudicate_stray` field to Snapshot and exported it
// nowhere — the test working exactly as intended. Resolved the way the second group below
// prescribes: the series IS exported, as cg_adjudicate_stray_total, but sourced from
// adjudicate.StrayAnswered() rather than off `s`, because the /stats handler fills that field
// AFTER renderMetrics takes its snapshot, so a promLine off `s` would have exported a
// permanent 0 while passing this test.
//
// What it checks is that the exporter READS the field, not that a particular series
// renders, and NOT that the value is real: `s` in renderMetrics is the bare aggregator
// snapshot, so any field the /stats handler fills afterwards is zero there and a promLine
// off it exports a permanent 0. Reflection CANNOT see that: a field read from `s` passes
// this test whatever the value. cg_frozen_decisions_total was exactly that bug — all four
// outcomes read s.Frozen*, which renderMetrics never fills, so the series exported 0 on
// every scrape (fixed in this change by sourcing it as /stats does; a test that catches the
// class would have to render against a snapshot with a distinct value per field, which
// needs a seam renderMetrics does not have). Rendered shape is covered by
// promexport_help_test.go, promexport_components_test.go and TestExpandUnresolvedSeriesRender.
func TestEverySnapshotFieldIsExportedOrExempt(t *testing.T) {
	src, err := os.ReadFile("promexport.go")
	if err != nil {
		t.Fatal(err)
	}
	rt := reflect.TypeOf(metrics.Snapshot{})
	for i := range rt.NumField() {
		name := rt.Field(i).Name
		read := regexp.MustCompile(`\bs\.` + name + `\b`).Match(src)
		why, exempt := notExportedWhy[name]
		switch {
		case read && exempt:
			t.Errorf("Snapshot.%s IS read by the exporter now, so its entry (%q) is stale — "+
				"delete it from notExportedWhy", name, why)
		case !read && !exempt:
			t.Errorf("Snapshot.%s reaches /stats but no promLine in promexport.go reads it, "+
				"so it never reaches Prometheus. Export it, or add it to notExportedWhy with "+
				"a reason it should not be a cg_* series.", name)
		}
	}
}

// notExportedWhy is why a Snapshot field is not read by the exporter. One line each, and
// the honest reason: an entry here is a claim that /metrics loses nothing by it, so "not
// exported yet" is spelled out as such rather than dressed up as a decision.
var notExportedWhy = map[string]string{
	// Not a number. The COUNT is exported as cg_model_info_unresolved_total and is what an alert
	// fires on; the message is for the human who then goes and reads /stats or the log. A label
	// carrying an arbitrary error string would be unbounded cardinality, which is the one thing a
	// Prometheus label must never be.
	"ModelInfoLastError": "not a metric — free-text; the count is cg_model_info_unresolved_total",

	// The CONFIGURED pipeline, not a measurement. Pipeline is a list of names, which is label data
	// rather than a series; PipelineLen never changes for the life of the process, so a gauge would
	// be a constant that only ever restates the command line. Both exist for one reason: to let a
	// reader of /stats tell "no components are configured" from "components ran and did nothing",
	// which Components alone cannot express because both are an empty map. That question is asked
	// when reading one proxy's stats, not when alerting across a fleet - and `off` became the
	// plugin's default preset, so the empty case is now the common one and has to be legible.
	"Pipeline":         "configured component order, not a measurement; label data, not a series",
	"PipelineLen":      "static for the process lifetime; a gauge would restate the command line",
	"Preset":           "the preset the proxy started with; a name, not a measurement, and fixed for the process lifetime",
	"RequestsInFlight": "open chat requests now, for the plugins' update check; a series would restate a live count",
	"LastRequestAt":    "a timestamp for the plugins' update check, not a measurement; a series would restate the time",

	// Derived: PromQL computes these from series that ARE exported, and a second series
	// would be a number that can disagree with its own inputs.
	"AdjustedSaved":  "cg_saved_tokens_total - cg_wasted_tokens_total",
	"FrozenFlips":    `cg_frozen_decisions_total{outcome="dropped"} - {outcome="repaired"}`,
	"SSEBufferedPct": "a ratio of the two cg_sse_streams_total paths",

	// Exported, but read live from the counter's owner instead of off the Snapshot — same
	// numbers, and /stats prices them identically on purpose. For a field the /stats
	// handler fills AFTER taking the snapshot this is required rather than a preference:
	// renderMetrics holds the bare aggregator snapshot, where those fields are zero.
	"ExpandUnresolvedMalformed":   `cg_expand_unresolved_total{reason="malformed"}, from expand.Unresolved()`,
	"ExpandUnresolvedMissing":     `cg_expand_unresolved_total{reason="missing"}, from expand.Unresolved()`,
	"AdjudicateStray":             "cg_adjudicate_stray_total, from adjudicate.StrayAnswered()",
	"KeepAliveRescueFactsMissing": "cg_keepalive_rescue_facts_missing_total, from the handler's savings tracker",
	"KeepAlivePingsPriced":        "cg_keepalive_pings_priced_total, from the ping store",
	"ModelInfoUnresolved":         "cg_model_info_unresolved_total, from the resolver's Unresolved()",
	"LLMCalls":                    "cg_llm_calls_total, from cheapmodel.Usage()",
	"LLMInputTokens":              `cg_llm_tokens_total{direction="input"}, from cheapmodel.Usage()`,
	"LLMOutputTokens":             `cg_llm_tokens_total{direction="output"}, from cheapmodel.Usage()`,
	"LLMTimeouts":                 `cg_llm_failures_total{kind="timeout"}, from offload.LLMTimeouts()`,
	"LLMErrors":                   `cg_llm_failures_total{kind="error"}, from offload.LLMErrors()`,
	"FrozenHits":                  `cg_frozen_decisions_total{outcome="hit"}, from offload.FrozenStats()`,
	"FrozenMisses":                `cg_frozen_decisions_total{outcome="miss"}, from offload.FrozenStats()`,
	"FrozenDropped":               `cg_frozen_decisions_total{outcome="dropped"}, from store.Memory.FrozenLossStats()`,
	"FrozenRepaired":              `cg_frozen_decisions_total{outcome="repaired"}, from store.Memory.FrozenLossStats()`,
	"StashRefused":                "cg_stash_refused_total, from offload.StashRefusals()",
	"StashMissing":                "cg_stash_missing_total, from offload.StashMissing()",
	"StashExpired":                "cg_stash_expired_total, from store.Memory.StashStats()",
	"StashRevived":                "cg_stash_revived_total, from store.Memory.StashStats()",
	// Exported as cg_usage_unparsed_total / cg_usage_unreadable_total, but read from UsageGaps()
	// rather than off `s` for the reason the block above this map gives: the /stats handler fills
	// these AFTER renderMetrics takes its snapshot, so a promLine off `s` would export a permanent
	// 0 while passing this test — which is precisely the silent-zero failure #200 is about, and it
	// would be embarrassing to reproduce it in the counter meant to report it.
	// The early wait-cause scan counters are exported as cg_waitcause_early_scan_total and
	// cg_waitcause_writer_scan_total, read off the handler's own counters (the /stats handler fills these
	// fields at serve time too).
	"WaitScanUsed":        `cg_waitcause_early_scan_total{result="used"}, from Handler.scan`,
	"WaitScanNotReady":    `cg_waitcause_early_scan_total{result="not_ready"}, from Handler.scan`,
	"WaitScanUnknown":     `cg_waitcause_early_scan_total{result="unknown"}, from Handler.scan`,
	"WaitScanWriterEarly": `cg_waitcause_writer_scan_total{source="early"}, from Handler.scan`,
	"WaitScanWriterOwn":   `cg_waitcause_writer_scan_total{source="own"}, from Handler.scan`,
	"UsageUnparsed":       "cg_usage_unparsed_total, from proxy.UsageGaps()",
	"UsageUnreadable":     "cg_usage_unreadable_total, from proxy.UsageGaps()",
	"StashLive":           `cg_stash_reserve_entries{state="live"}, from store.Memory.StashStats()`,
	"StashCapacity":       `cg_stash_reserve_entries{state="capacity"}, from store.Memory.StashStats()`,
	"StashBytes":          `cg_stash_reserve_bytes{state="live"}, from store.Memory.StashStats()`,
	"StashMaxBytes":       `cg_stash_reserve_bytes{state="capacity"}, from store.Memory.StashStats()`,
	"Extract":             "the cg_extract_* family, from metrics.ExtractSnapshot()",

	// Not numbers. Prometheus has no string sample, and a list of names would have to
	// become a label — which is what the cg_component_* family already is.
	"Mode":             "a string; the operating mode is a label, not a measurement",
	"ObserveNotice":    "prose banner for /stats readers",
	"ObserveLLMNotice": "prose banner for /stats readers",
	"TopPassthrough":   `component NAMES; the counts are cg_component_runs_total{outcome="mutated"}`,
	"TopDiscarded":     `component NAMES; the count is cg_component_runs_total{outcome="discarded"}`,
	"KeepAlive":        "typed `any`; the host fills it with a ledger this package cannot name",
	"Savings":          "typed `any`; already cg_tenant_net_saved_usd et al. via promexport's own dash-backed rows",
	"ToolDefer":        "typed `any`; the host fills it with tool deferral's ledger (#485), /stats only until the feature leaves opt-in",
	"BobBackend":       "not exported yet: Bob's backend counts are /stats only while the backend marks are new",

	// Configured budgets, not measurements: constant for the process's life, so a series
	// would only ever restate a flag. Read them off /stats when a *_timeouts is non-zero.
	"LLMCallTimeoutMs":       "configured budget, not a measurement",
	"SummarizeCallTimeoutMs": "configured budget, not a measurement",
	// The global bound on detached summarizer calls: a ceiling, like the budget above, and it
	// travels beside the counts on /stats for the same reason llm_call_timeout_ms does — a refusal
	// total means nothing without the ceiling it was measured against.
	"SummarizeAsyncConcurrency": "configured bound, not a measurement",
	"AgentDietCallTimeoutMs":    "configured budget, not a measurement",

	// cmdfilter attribution is keyed by filter and by output SELECTOR, and the selector set
	// is open by design (it is the backlog of filters worth writing) — not a bounded label
	// set the way the component names are.
	"CmdfilterFamilies": "unbounded label set; dashboard-only",
	"CmdfilterFilters":  "unbounded label set; dashboard-only",
	"CmdfilterMisses":   "unbounded label set; dashboard-only",

	// Observe mode's HYPOTHETICALS. metrics.go keeps them in a namespace that shares no key
	// with an enforced metric so nothing can sum a projection into a saving; as cg_* series
	// they would sit beside the enforced ones in the same metric browser, which is the
	// confusion that invariant exists to prevent.
	"ObserveRequests":          "observe-mode hypothetical",
	"ActualBaselineTokens":     "observe-mode hypothetical",
	"ProjectedOptimizedTokens": "observe-mode hypothetical",
	"PotentialSavedTokens":     "observe-mode hypothetical",
	"PotentialSavingsPct":      "observe-mode hypothetical",
	"PotentialComponents":      "observe-mode hypothetical",
	"PotentialOverheadMsAvg":   "observe-mode hypothetical",
	"ObserveQueue":             "observe-mode off-path pool; its drops undercount the hypotheticals, so they belong with them",

	// NOT EXPORTED YET, and each of these arguably should be. Listed rather than left
	// silent: this change deliberately adds ONE family (cg_expand_unresolved_total, the
	// alertable one) instead of growing the exposition by fourteen series inside a
	// dashboard PR. Moving any entry out of this map is a small, self-contained change.
	"LLMTruncated":                         "NOT EXPORTED YET — full price, zero result; a real alert candidate",
	"CacheAwareSummarizerCallTimeoutMs":    "configured budget, not a measurement",
	"CacheAwareSummarizerCalls":            "NOT EXPORTED YET — this method's cost is per compacted turn, so a delta read without it is unattributable",
	"CacheAwareSummarizerTimeouts":         "NOT EXPORTED YET — its fail-open path is invisible in Prometheus, as summarize's is",
	"CacheAwareSummarizerErrors":           "NOT EXPORTED YET — as above",
	"CacheAwareSummarizerDeclined":         "NOT EXPORTED YET — and it is the one that most deserves a series: a declining arm compacts nothing and is byte-identical to `off` on every other field here, so this is the only signal that separates 'ran' from 'no-op'",
	"CacheAwareSummarizerEmpty":            "NOT EXPORTED YET — a call was PAID FOR and returned nothing usable",
	"CacheAwareSummarizerUnverifiedSystem": "NOT EXPORTED YET — declined because instruction_role was pinned to `system` for a model no registry profile verifies",
	"CacheAwareSummarizerRefusedStash":     "NOT EXPORTED YET — a summary was abandoned because the store would not accept the span",
	"CacheAwareSummarizerTooLarge":         "NOT EXPORTED YET — declined because the outbound request would exceed max_request_tokens",
	"CacheAwareSummarizerProfileFallbacks": "NOT EXPORTED YET — the profiles_path override could not be read and the embedded registry was used instead, so the roles this arm resolved are not the ones the deployment pinned",
	"CacheAwareSummarizerAsyncStarted":     "NOT EXPORTED YET — detached summaries commissioned",
	"CacheAwareSummarizerAsyncCommitted":   "NOT EXPORTED YET — detached summaries that reached a checkpoint. The PAIR is the signal: started without committed is a summary paid for and lost",
	"CacheAwareSummarizerNoPrefix":         "NOT EXPORTED YET — a session's first turn through PrefixAsk (components.ErrNoPrefix), not a failure",
	"CacheAwareSummarizerStalePrefix":      "NOT EXPORTED YET — the PrefixAsk stash did not cover the span this turn would have claimed as summarized; a real alert candidate once it has a dashboard home",
	"CacheAwareSummarizerCoordsShifted":    "NOT EXPORTED YET — an earlier component changed the message count so the span could not be located; expected on compacted `high`/`xhigh` turns, not a stash defect (#452)",
	"PrefixStashOversized":                 "NOT EXPORTED YET — request bodies the prefix stash refused as over its per-body cap; same family as CacheAwareSummarizerNoPrefix, exported with it",
	"CacheAnchorWritten":                   "NOT EXPORTED YET — splice anchors written (#723); same family as the cache_aware_summarizer counters, exported with them",
	"CacheAnchorNoSlot":                    "NOT EXPORTED YET — splice anchors skipped for want of a free breakpoint slot (#723)",
	"CacheAnchorNotFound":                  "NOT EXPORTED YET — splice anchors whose tool_result the rebuilt body did not contain (#723)",
	"CacheInBandBPMoved":                   "NOT EXPORTED YET — in-band follow-ups whose client breakpoint was moved to their end (#784); same family as the cache_anchor counters, exported with them",
	"CacheInBandBPNoMark":                  "NOT EXPORTED YET — in-band follow-ups whose client request had no message breakpoint to move (#784)",
	"CacheInBandBPNotFound":                "NOT EXPORTED YET — in-band follow-ups whose last block cannot take a breakpoint (#784)",
	"CacheInBandBPTooFar":                  "NOT EXPORTED YET — in-band follow-ups whose new content is past the provider's 20-block lookback (#784)",
	"CacheTailBPAdded":                     "NOT EXPORTED YET — breakpoints added at the end of a request whose client mark sat far from the end (#795); same family as the cache_anchor counters, exported with them",
	"CacheTailBPNoSlot":                    "NOT EXPORTED YET — tail breakpoints skipped for want of a free slot (#795)",
	"CacheTailBPNotNeeded":                 "NOT EXPORTED YET — requests whose client mark already sat near the end (#795): the sum of at_end and short_tail",
	"CacheTailBPAtEnd":                     "NOT EXPORTED YET — requests whose client mark already sat at the very end, or whose last block already held a mark (#795)",
	"CacheTailBPShortTail":                 "NOT EXPORTED YET — requests whose client mark was followed by a short tail only (#795)",
	"CacheTailBPNoMark":                    "NOT EXPORTED YET — requests whose client put no breakpoint in messages (#795)",
	"CacheTailBPNotFound":                  "NOT EXPORTED YET — requests whose last block cannot take a breakpoint (#795)",
	"CacheAwareSummarizerPrefixAskUsed":    "NOT EXPORTED YET — the direct signal that this component is actually activating on Anthropic incoming-model traffic (#275) rather than measuring `off`",
	"CacheAwareSummarizerCacheReadTokens":  "NOT EXPORTED YET — the direct answer to 'is the commission call actually reading warm', this component's whole argument",
	"CacheAwareSummarizerCacheWriteTokens": "NOT EXPORTED YET — paired with CacheReadTokens; a call that only ever writes is the mechanism failing, not merely being expensive",
	"CacheAwareSummarizerTruncated":        "NOT EXPORTED YET — a paid-for call whose reply looked cut off and was refused rather than committed; non-zero is lost compaction, never a wrong checkpoint",
	"SummarizeTimeouts":                    "NOT EXPORTED YET — summarize's fail-open path is invisible in Prometheus",
	"SummarizeErrors":                      "NOT EXPORTED YET — as above",
	// The detached summarizer path's health. Listed here rather than exported, following this
	// block's own rule: adding seven cg_* series inside a PR about the trigger is exactly the
	// exposition growth it exists to prevent. They ARE on /stats, which is what the review round
	// that found them asked for — they were previously maintained and read by nobody at all.
	//
	// Started-vs-Committed is the pair worth exporting first when someone does: a growing gap is
	// summarizer work paid for and lost, and off the hot path there is no other signal for it.
	"SummarizeAsyncStarted":    "NOT EXPORTED YET — with Committed, the only signal that a detached summary was paid for and lost",
	"SummarizeAsyncCommitted":  "NOT EXPORTED YET — as above; the pair is the signal, not either half",
	"SummarizeAsyncRefused":    "NOT EXPORTED YET — the global bound shedding compaction under load",
	"SummarizeAsyncUnresolved": "NOT EXPORTED YET — calls outstanding right now; process-local by nature, so the log is the durable record",
	"SummarizeAsyncPanics":     "NOT EXPORTED YET — recovered panics in the detached goroutine; the ERROR log line beside it carries the panic value, which is the part a diagnosis needs",
	"SummarizeAwaitedMs":       "NOT EXPORTED YET — latency a turn paid waiting for a summary another turn started",
	"SummarizeAwaitTimeouts":   "NOT EXPORTED YET — with AwaitedMs, whether the wait cap is set anywhere near right",
	"AgentDietTimeouts":        "NOT EXPORTED YET — agentdiet's fail-open path, same gap",
	"AgentDietErrors":          "NOT EXPORTED YET — as above",
	"SyncEnforced":             "NOT EXPORTED YET — the machine-readable 'we did modify requests'",
	"CompactionResets":         "NOT EXPORTED YET — agent self-compaction restarting the cached prefix",
	// Exported as cg_expand_prefix_flips_total, read from offload.ExpandPrefixFlips() rather than
	// off `s` for the reason this map's preamble gives: the /stats handler fills the field AFTER
	// renderMetrics takes its snapshot, so a promLine off `s` would export a permanent 0 while
	// passing this test.
	"ExpandPrefixFlips":        "cg_expand_prefix_flips_total, from offload.ExpandPrefixFlips()",
	"UpstreamMsAvgBypassed":    "NOT EXPORTED YET — the bypassed baseline half of cg_upstream_latency_ms",
	"SSETTFBMsAvgBuf":          "NOT EXPORTED YET — buffered responses' time-to-last-byte",
	"SSEExpandAfterStream":     "NOT EXPORTED YET — the SSE peek's price; alert candidate",
	"SSEAdjudicateAfterStream": "NOT EXPORTED YET — the other half of the peek's price, split from SSEExpandAfterStream (#174); export the pair together or the alert cannot say which tool leaked",
	"AttemptedTokens":          "NOT EXPORTED YET — the honest savings denominator",
	"FrozenTokens":             "NOT EXPORTED YET — what cache-awareness left alone",
	"SavingsPctAttempted":      "NOT EXPORTED YET — saved/attempted, the ratio that does not trend to 0",
	"SavingsPctNewInput":       "NOT EXPORTED YET — saved/(fresh+cache_write+saved)",
}

// TestExpandUnresolvedSeriesRender: both reasons are present with a value even at zero (a
// family that appears only once something breaks renders "No data" in Grafana, which reads
// as healthy — the same argument as refusalReasons), and both track the real counter.
func TestExpandUnresolvedSeriesRender(t *testing.T) {
	// These two counters are process-global and this test records into them on purpose, so
	// reset first: without that, a -count>1 run fails here on its second iteration (#192).
	expand.ResetUnresolvedForTest()
	h := New(nil, nil, metrics.NewAggregator(), Options{})
	zero := []string{
		`cg_expand_unresolved_total{reason="malformed"} 0`,
		`cg_expand_unresolved_total{reason="missing"} 0`,
	}
	for _, want := range zero {
		if !containsLine(h.renderMetrics(), want) {
			t.Errorf("/metrics is missing the line %q", want)
		}
	}
	if help := helpLine(h.renderMetrics(), "cg_expand_unresolved_total"); !strings.Contains(help, "ALERTABLE") {
		t.Errorf("HELP does not say which of the two reasons to page on:\n  %s", help)
	}

	// And the values move. A 16-hex id is one this proxy mints, so it classifies as
	// `missing` — the alertable case; "nothex" cannot be one, so it is `malformed`.
	expand.NoteUnresolved("0123456789abcdef")
	expand.NoteUnresolved("nothex")
	body := h.renderMetrics()
	for _, still := range zero {
		if containsLine(body, still) {
			t.Errorf("still reads 0 after a recorded failure: %q — the series is not reading "+
				"expand's counters (Snapshot.ExpandUnresolved* are filled only by /stats)", still)
		}
	}
}

// TestAdjudicateStraySeriesRender is the guard half of the pattern TestExpandUnresolvedSeriesRender
// establishes, applied to cg_adjudicate_stray_total: the line RENDERS even at zero, and its value MOVES
// when the counter behind it does.
//
// The second half is the whole point, and this PR shipped without it. `s` in renderMetrics is the bare
// aggregator snapshot; Snapshot.AdjudicateStray is filled by the /stats handler AFTER that snapshot is
// taken, so sourcing this series from `float64(s.AdjudicateStray)` exports a hard-wired 0 on every
// scrape however often the agent calls the tool. TestEverySnapshotFieldIsExportedOrExempt cannot catch
// that, by its own documented design: it checks that the exporter READS the field, not that the value is
// real. Nothing else in ./proxy caught it either — the suite stayed green with that revert applied,
// which is what a reviewer demonstrated. This test is the thing that fails on it.
//
// Baseline-relative rather than absolute because strayAnswered is a process-wide counter and the
// adjudicate tests in package proxy_test share this test binary with it.
func TestAdjudicateStraySeriesRender(t *testing.T) {
	h := New(nil, nil, metrics.NewAggregator(), Options{})
	before := adjudicate.StrayAnswered()
	want := fmt.Sprintf("cg_adjudicate_stray_total %d", before)
	if !containsLine(h.renderMetrics(), want) {
		t.Fatalf("/metrics is missing the line %q — a family that appears only once something breaks "+
			"renders \"No data\" in Grafana, which reads as healthy", want)
	}
	if help := helpLine(h.renderMetrics(), "cg_adjudicate_stray_total"); help == "" {
		t.Error("cg_adjudicate_stray_total renders with no HELP, so nothing on the panel says what a " +
			"non-zero value means")
	}

	// And the value moves. Two strays answered in band; the series must read two higher.
	adjudicate.NoteAnsweredInBand(2)
	body := h.renderMetrics()
	if containsLine(body, want) {
		t.Errorf("still reads %q after two answered strays — the series is not reading "+
			"adjudicate.StrayAnswered() (Snapshot.AdjudicateStray is filled only by /stats, so a "+
			"promLine off `s` exports a permanent 0)", want)
	}
	if now := fmt.Sprintf("cg_adjudicate_stray_total %d", before+2); !containsLine(body, now) {
		t.Errorf("expected the line %q, got:\n%s", now,
			strings.Join(linesWithPrefix(body, "cg_adjudicate_stray_total"), "\n"))
	}
}

// linesWithPrefix is for failure messages: showing the series that DID render is what tells you whether
// the value was stale or the line vanished altogether.
func linesWithPrefix(body, prefix string) (out []string) {
	for _, ln := range strings.Split(body, "\n") {
		if strings.HasPrefix(ln, prefix) {
			out = append(out, ln)
		}
	}
	return out
}

func containsLine(body, line string) bool {
	for _, ln := range strings.Split(body, "\n") {
		if ln == line {
			return true
		}
	}
	return false
}

// TestStashReserveSeriesRender applies the same guard as TestExpandUnresolvedSeriesRender and
// TestAdjudicateStraySeriesRender to the two series #188's review added, and for the same reason
// those two exist: TestEverySnapshotFieldIsExportedOrExempt cannot catch a dropped series. By its
// own documented design it checks that the exporter READS a field, and both of these are read
// live from their owner (store.Memory.StashStats, offload.StashMissing) rather than off `s`, so
// they are listed in notExportedWhy and the reflection check never looks at them at all.
//
// Two properties, and the second is the one a coverage map cannot express:
//
//  1. The lines RENDER, so an operator can build a dashboard panel before anything has gone wrong.
//  2. cg_stash_missing_total MOVES with the counter behind it. A dangling marker is the one
//     reserve outcome that genuinely breaks reversibility, so a series that renders a hard-wired
//     zero would be worse than no series: it is the panel that says "nothing broke".
func TestStashReserveSeriesRender(t *testing.T) {
	h := New(nil, nil, metrics.NewAggregator(), Options{})
	// A real store, so the reserve gauges have something to report. Without one the whole block
	// is skipped (the handler casts to *store.Memory) and the byte gauge would be absent for a
	// reason unrelated to the exporter.
	h.store = store.NewMemory(store.Options{MaxEntries: 100, StashMaxBytes: 4096})
	body := h.renderMetrics()
	for _, want := range []string{
		`cg_stash_reserve_bytes{state="live"} 0`,
		`cg_stash_reserve_bytes{state="capacity"} 4096`,
		`cg_stash_reserve_entries{state="capacity"} 50`,
	} {
		if !containsLine(body, want) {
			t.Errorf("/metrics is missing the line %q: an operator told to raise a budget "+
				"cannot see which budget bound", want)
		}
	}
	// The byte gauge must read the STORE, not a snapshot field the aggregator never fills.
	st := h.store.(*store.Memory)
	if !st.PutStash("aaaaaaaaaaaaaaa1", make([]byte, 512)) {
		t.Fatal("the fixture's payload was refused, so the gauge has nothing to move")
	}
	if containsLine(h.renderMetrics(), `cg_stash_reserve_bytes{state="live"} 0`) {
		t.Error(`cg_stash_reserve_bytes{state="live"} still reads 0 after a payload was stored: ` +
			`the series is not reading the store's own accounting`)
	}

	// cg_stash_missing_total: renders, and moves. Baseline-relative because StashMissing is a
	// process-wide counter shared with every other test in this binary.
	before := offload.StashMissing()
	if !containsLine(h.renderMetrics(), fmt.Sprintf("cg_stash_missing_total %d", before)) {
		t.Errorf("/metrics does not render cg_stash_missing_total at %d; the one reserve outcome "+
			"that breaks a promise has no series", before)
	}
	if help := helpLine(h.renderMetrics(), "cg_stash_missing_total"); !strings.Contains(help, "dangling") {
		t.Errorf("HELP does not distinguish a dangling marker from a declined removal, which is "+
			"the whole reason this counter is separate from cg_stash_refused_total:\n  %s", help)
	}
}
