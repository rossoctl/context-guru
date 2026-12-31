// Package cgevents builds the accountant/events cg.* facts group (docs/events/events.md
// §6.9.1-§6.9.3) off this engine's own request-time and response-time state (apply.Result/Trace,
// components.Report, keepalive.*), and the Names wiring (Operators/Components/Presets/Enums) a
// host passes to events.WithNames.
//
// This package is a port of Cortex's core/plugins/contextguru/events_facts.go (accountant#85,
// rossoctl/cortex#2549): Cortex builds the SAME cg.* group from the SAME engine types, because it
// embeds this engine as a plugin. The two hosts' request lifecycles differ enough that the call
// sites are not identical (see FillKeeperFacts's and DeferFactsFor's own doc comments for the
// real differences this package found, not merely renamed), but the facts themselves -- what each
// field means and where it comes from -- are the same, so this package is deliberately not a
// dependency-light leaf: it imports apply, components, keepalive, tooldefer and agent directly,
// since it is only ever imported where this engine already runs (this repo's own proxy, and
// Cortex's core/plugins/contextguru, which already pays that cost).
package cgevents

import (
	"sort"
	"strings"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/tooldefer"
)

// sweepComponentName is extract_sweep.go's own registration name, the same constant
// dash/sweepattr.go keeps (under the name SweepComponent) for the dashboard's own sweep-attributed
// queries. Kept as a local copy, rather than importing dash (a dashboard-only package this
// package must not need), with this comment as the cross-reference.
//
// This name, and the sweep event-name string literals SweepFactsFor reads below
// ("sweep_applied_cold" and the rest of components/offload/extract_sweep_apply.go's own event
// consts), are an accepted, documented allowlist risk: nothing fails a build if
// components/offload renames either one, and this package's own cg.sweep.* facts would then
// silently go to zero instead of erroring. Accepted because importing components/offload's own
// unexported consts is not possible, and because this package's own tests
// (TestSweepFactsForFiltersBySweepComponent) catch a rename that happens to also change the
// literal test fixture, not a silent one in production.
const sweepComponentName = "extract_llm_sweep"

// summaryComponentName is cache_aware_summarizer.go's own init() registration name
// (components.Register("cache_aware_summarizer", ...)), kept as a local copy for the same reason
// sweepComponentName is: importing components/offload's own unexported consts is not possible.
const summaryComponentName = "cache_aware_summarizer"

// kaSkipReasonNorm normalizes keepalive's Reason* consts (keepalive/manualhold.go) to
// cg.ka.skip_reason's enum-value shape (docs/events/events.md §6.12.4, `^[a-z][a-z0-9_]{0,31}$`):
// the library's own values are human phrases with spaces ("not opted in"), which
// events.Names.validate rejects outright. This is a reformat of a real, closed, already-exhaustive
// set (every Reason* const this package declares has an entry here; TestKASkipReasonValuesIsCompleteAndShaped
// enforces it against this package's own hand-kept list of keepalive.Reason* consts), not a
// fabricated case: every input maps to one real, distinct output.
var kaSkipReasonNorm = map[string]string{
	keepalive.ReasonNotOptedIn:  "not_opted_in",
	keepalive.ReasonTooLarge:    "too_large",
	keepalive.ReasonExpired:     "expired",
	keepalive.ReasonOverBudget:  "over_budget",
	keepalive.ReasonNotWorth:    "not_worth_it",
	keepalive.ReasonUnsupported: "unsupported",
	keepalive.ReasonPingsUsed:   "pings_used",
	keepalive.ReasonStopped:     "stopped",
	keepalive.ReasonBelowLimits: "below_limits",
	keepalive.ReasonDone:        "done",
	keepalive.ReasonNoEntry:     "no_entry",
	keepalive.ReasonUnavailable: "unavailable",
}

// KASkipReasonValues is Names.Enums["cg.ka.skip_reason"]'s value list (accountant/events
// §6.9.3): every normalized value kaSkipReasonNorm produces, so the allowlist can never go stale
// against the map that actually fills the field. A host's own buildEventNames wires this in.
var KASkipReasonValues = sortedValues(kaSkipReasonNorm)

// SweepWarmGateValues is Names.Enums["cg.sweep.warm_gate"] (accountant/events §6.9.1): the 6
// values components/offload/extract_sweep_warm.go's warmGate can produce (sweepFactsFor's own
// doc comment).
var SweepWarmGateValues = []string{
	"accept", "no_drop_proposed", "no_valid_drop", "no_billed_size", "does_not_pay_deep", "does_not_pay",
}

// DeferClientSearchDisabledValues is Names.Enums["cg.defer.client_search_disabled"]
// (accountant/events §6.9.1): tooldefer/gate.go's own two non-empty ClientDisabled reasons.
var DeferClientSearchDisabledValues = []string{tooldefer.ReasonUnknownDescription, tooldefer.ReasonBreak}

// DeferProbeValues is Names.Enums["cg.defer.probe"] (accountant/events §6.9.1): tooldefer's
// Verdict.String() values (tooldefer/probe.go). deferFactsFor only ever produces "fail" or
// "unknown" today (tooldefer/apply.go's own v != Pass guard never lets "pass" reach Outcome.Why),
// but "pass" is listed too: it is a real value of the same closed Verdict type, just not reachable
// through this field's current source.
var DeferProbeValues = []string{"fail", "unknown", "pass"}

// kaStrategyEnumValue reformats a config strategy name (config.StrategyNames(), already
// canonicalized by the caller) to cg.ka.strategy's enum-value shape (docs/events/events.md
// §6.12.4, `^[a-z][a-z0-9_]{0,31}$`): a strategy name is written with digits and hyphens
// ("1-ping", "30-min-ping"), which that shape rejects outright (no hyphen, no leading digit), the
// same reason kaSkipReasonNorm exists for keepalive's own Reason* consts. The "strategy_" prefix
// is unconditional, not just a leading-digit escape, so every value in KAStrategyValues reads
// alike and "strategy_auto" can never collide with a different field's own bare "auto" -- this
// package's "manual" literal is the one value kept bare, because it does not come from this
// table at all (components.KeepAliveReport.Strategy's own doc comment, a user-pressed ping, not
// a config name). name == "" (CanonicalStrategy's own pass-through for an unknown name) returns
// "", which the caller must treat as "no value", not a fourth real strategy.
func kaStrategyEnumValue(name string) string {
	if name == "" {
		return ""
	}
	return "strategy_" + strings.NewReplacer("-", "_").Replace(name)
}

// KAStrategyValues is Names.Enums["cg.ka.strategy"] (accountant/events §6.9.3): every engine
// config strategy name (config.StrategyNames(), the FillKeeperFacts fallback added for
// context-guru#1909), reformatted by kaStrategyEnumValue, plus "manual", the one literal value
// this engine itself ever produces for a user-pressed ping (components.KeepAliveReport.Strategy's
// own doc comment). It is NOT a complete allowlist of every value FillKeeperFacts can produce: a
// manager strategy or campaign id (entry.Tag, an operator-named, genuinely open-ended tag --
// keepalive.Resolve's own doc comment) still reads as "other" until a host-specific follow-up
// adds its own real names here, which is the correct outcome for a name this package cannot know
// in advance.
var KAStrategyValues = func() []string {
	names := config.StrategyNames()
	out := make([]string, 0, len(names)+1)
	for _, n := range names {
		out = append(out, kaStrategyEnumValue(n))
	}
	return append(out, "manual")
}()

// sortedValues gives m's values in a stable order, for a deterministic Names.Enums list.
func sortedValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// Applied answers cg.applied (accountant/events §6.9.1: "the forwarded body is the compacted
// one"). Unlike Cortex -- whose pipeline lets another plugin enforce its own bytes ahead of the
// engine, so bodyApplied (did the engine's own SetBody write land) and cg.applied (is the
// forwarded body the compacted one) can disagree -- this engine's own proxy has no such second
// writer: when it is not running in observe mode, the only three ways the body it forwards is NOT
// the compacted one are a bypass (apply.Trace.Bypassed, which skips every content rewrite and
// forwards the client's own history), a Declined rebuild (apply.Trace.Declined: a component
// changed the message count, the rebuild failed, and apply.go's own rebuildCountChanged returns
// the ORIGINAL body, "return body, false" -- apply/apply.go), and a Panicked recover
// (apply.Trace.Panicked: BodyOpts' own top-level recover fired and forwarded the original body
// untouched -- apply/apply.go's own fail-open backstop). So there is no separate "bodyApplied"
// bookkeeping variable to conflate with this one here; Applied IS the full answer -- for a panic
// INSIDE apply.BodyOpts itself, the one this function and trace.Panicked can see.
//
// A panic in a step AFTER apply.BodyOpts already returned -- InjectTools, ToolDefer, the Account
// callback, or effortoffer.Place, all of which run inside lifecycle.Prepare's own later stages,
// strictly after Prepare's p.Applied(tr, added) call already let this function build cg.applied
// as true -- is a fourth, separate path to cg.applied=false that trace.Panicked cannot capture,
// because Prepare's recover (lifecycle/prepare.go) resets Prepare's own Body/Panic fields, not
// apply.Trace. The proxy's own prep.Panic branch (proxy.go) catches that case instead, by calling
// capture.noteCGPanic to correct the already-built c.cg after the fact.
func Applied(observe bool, trace apply.Trace) bool {
	return !observe && !trace.Bypassed && !trace.Declined && !trace.Panicked
}

// SetContextWindow fills route.ContextWindow and route.ContextWindowExact (model.context_window
// and model.context_window_exact, accountant/events §6.3) from the window a host resolved for
// this request. window 0 means unknown (compactionpoint.Limits' own "Window... 0 = unknown" and
// apply.Opts.Window share this convention): both fields stay nil, the absent case (E4), rather
// than a fabricated 0/false.
//
// This mirrors Cortex's own routeHostFields (core/plugins/inferenceparser/events_emit.go), which
// takes the same "window > 0" gate on its own accounting.RequestWindowOf result before filling the
// two fields. It is plain ints/bools, not a context-guru or compactionpoint type, so a host that
// does not embed this engine (Cortex, once it switches to calling this function) can pass its own
// resolved window straight through.
func SetContextWindow(route *events.RouteFacts, window int, exact bool) {
	if window <= 0 {
		return
	}
	w, e := window, exact
	route.ContextWindow, route.ContextWindowExact = &w, &e
}

// FallbackReason answers cg.fallback_reason (accountant/events §6.9.1) for a request where
// Applied is false. The library itself gates when this is even read (it does not apply when
// Applied is true or Mode is "observe", events/cgengine.go's own encodeCGEngine), so this
// function may be called unconditionally and an unrecognized/empty answer is simply left absent
// by the caller.
//
// Three of the six spec values (bypassed, count_changed, panic) have a real signal in this
// engine; below_threshold and wire_order have no field anywhere that distinguishes them from the
// rest of this proxy's own fail-open paths. This differs from Cortex's own version of this
// function, which mapped a Declined rebuild to "other": Cortex's research found its OWN
// Declined-reading call site conflated wire_order and count_changed, because (in Cortex's
// pipeline) rebuildCountChanged's "return body, false" could not be told apart from a different
// decline cause by the one caller Cortex had in scope. In THIS engine's own apply.go there is
// exactly one call that ever sets Trace.Declined (the covered != len(orig) guard in
// rebuildCountChanged, "a component changed the message count, the rebuild of the shortened
// messages failed" -- apply.Trace's own doc comment on Declined), so a Declined request here is
// never ambiguous between the two causes: it is always a message-count change whose rebuild
// failed, i.e. count_changed, not a guess.
//
// Panicked is checked first: BodyOpts' own top-level recover resets the whole Trace to its zero
// value before setting Panicked (apply.go's "res = Result{Body: body, Trace: Trace{...}}"), so a
// panic can never also carry a real Declined, and the only way it could also carry Bypassed is
// the original request itself asking for a bypass -- a case the panic recover already fails open
// on identically, so reporting "panic" over "bypassed" here is the more informative answer, not a
// guess.
func FallbackReason(trace apply.Trace) string {
	switch {
	case trace.Panicked:
		return "panic"
	case trace.Bypassed:
		return "bypassed"
	case trace.Declined:
		return "count_changed"
	default:
		return ""
	}
}

// BuildEngineFacts builds the request-time groups of CGEngineFacts: cg.mode/applied/
// fallback_reason/cache_aware/preset/compaction_point(_source)/frozen_tokens/tokens_before/
// tokens_after/saved_gross/saved_unique/attempted_tokens/restored_tokens, plus cg.components and
// cg.sweep.*. Call it once the engine has run (apply.BodyOpts returned), with the SAME
// observe/compactionPoint/compactionPointSource/preset the host already has in scope at that
// point. cg.defer.* and cg.ka.* are left nil: DeferFactsFor and FillKeeperFacts fill them in,
// separately, once their own inputs are known (see their own doc comments for why, on this
// engine, that can be either earlier or later than this call, unlike Cortex's single OnRequest
// pass).
//
// cg.prefix_rewritten is left nil (absent, "unknown" per the spec's own wording): no field
// anywhere in this engine tracks whether a change landed inside the previous turn's cached prefix
// specifically, as opposed to merely being allowed to (Ctx.MaxCachedIdx/TailOnly gate what a
// component may touch, not what it did touch).
func BuildEngineFacts(observe bool, trace apply.Trace, preset string, compactionPoint int, compactionPointSource string) *events.CGEngineFacts {
	cg := &events.CGEngineFacts{
		Mode:               map[bool]string{true: "observe", false: "enforce"}[observe],
		Applied:            Applied(observe, trace),
		CacheAware:         trace.CacheAware,
		Preset:             preset,
		CompactionPoint:    &compactionPoint,
		CompactionPointSrc: compactionPointSource,
		FrozenTokens:       trace.FrozenTokens,
	}
	if !cg.Applied {
		cg.FallbackReason = FallbackReason(trace)
	}
	if run := trace.Run; run != nil {
		cg.TokensBefore = run.TokensBefore
		cg.TokensAfter = run.TokensAfter
		attempted := trace.AttemptedTokens
		cg.AttemptedTokens = &attempted
		restored := trace.RestoredTokens
		cg.RestoredTokens = &restored
		gross, unique, comps := ComponentFactsFor(run.Components)
		cg.SavedGross, cg.SavedUnique = gross, unique
		cg.Components = comps
		cg.Sweep = SweepFactsFor(run.Components)
		cg.Summary = SummaryFactsFor(run.Components)
	}
	return cg
}

// ComponentFactsFor builds one events.ComponentFact per component report, in run order, and the
// whole run's SavedGross/SavedUnique. It skips a Discarded report (Report.Discarded's own doc
// comment: a writeback follow-up attributing an already-reported change back to its component,
// not a fresh run -- dash/event.go's own addComp-equivalent makes the same check first).
//
// SavedUnique (both here and the per-run total) dedups by Report.CacheKeys the SAME way the
// dashboard's own unique-savings accounting does (dashcapture.go's noteTrace/MarkUnique), but the
// seenKeys set is scoped to THIS run only, not the proxy's whole-process history. That is a
// narrower question than the spec's "re-sent verbatim on a later turn is not re-counted" (which
// needs cross-request state this call site does not have), but it is a real computation over real
// keys: it still dedups two components of the SAME request that stashed the same content.
func ComponentFactsFor(comps []components.Report) (gross, unique int, facts []events.ComponentFact) {
	if len(comps) == 0 {
		return 0, 0, nil
	}
	seen := map[string]struct{}{}
	facts = make([]events.ComponentFact, 0, len(comps))
	for _, c := range comps {
		if c.Discarded > 0 {
			continue
		}
		saved := c.Saved()
		savedUnique := dedupSaved(saved, c.CacheKeys, seen)
		gross += saved
		unique += savedUnique
		action := "acted"
		switch {
		case c.Err != nil:
			action = "error"
		case c.Reverted:
			action = "reverted"
		case c.Skipped:
			action = "skipped"
		}
		durationMs := int(c.DurationMs)
		fact := events.ComponentFact{
			Name:        c.Component,
			Action:      action,
			Mutated:     len(c.ChangedIdx) > 0 || c.CountChanged,
			SavedGross:  &saved,
			SavedUnique: &savedUnique,
			DurationMs:  &durationMs,
		}
		// first only applies to a fresh act (events/components.go's own doc comment); "gated" and
		// a skip/revert/error's own reason have no 1:1 Report field (Report.Gates counts
		// declines BY NAME, not "the one reason this run didn't act"), so Reason and the "gated"
		// action value are never produced here.
		if action == "acted" {
			first := c.Replays == 0
			fact.First = &first
		}
		if len(c.Gates) > 0 {
			fact.Gates = c.Gates
		}
		facts = append(facts, fact)
	}
	return gross, unique, facts
}

// dedupSaved applies the dashboard's own proportional-dedup formula (saved * newKeys / len(keys))
// to one report's saved tokens, against seen -- the set of CacheKeys already credited earlier in
// this same run. A report with no keys, or that saved nothing, is counted in full (the dashboard's
// own fallback for a keyless component).
func dedupSaved(saved int, keys []string, seen map[string]struct{}) int {
	if saved <= 0 || len(keys) == 0 {
		return saved
	}
	newKeys := 0
	for _, k := range keys {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			newKeys++
		}
	}
	if newKeys == 0 {
		return 0
	}
	return saved * newKeys / len(keys)
}

// SweepFactsFor reads cg.sweep.* off the sweep component's own Report.Events counters (filed by
// components/offload/extract_sweep_apply.go/extract_sweep_warm.go under the event names named
// below), filtered to sweepComponentName: extract_llm emits the SAME "reapplied_*" event names on
// its own, unrelated Report, and would double-count if this read were not scoped to one
// component. Returns nil when the sweep did not run this request (events/cgengine.go: nil means
// "not in cg.components").
func SweepFactsFor(comps []components.Report) *events.SweepFacts {
	for _, c := range comps {
		if c.Component != sweepComponentName {
			continue
		}
		ev := c.Events
		// ReferencedLater reads cg.sweep.referenced_later (accountant/events
		// docs/events/events.md §6.9.1: "Swept items that the agent referenced later"), the
		// POST-apply signal: a drop already went out, and a later turn used one of the
		// identifiers it introduced without expanding it back (extract_sweep_apply.go's own
		// sweepDropRec.Idents doc comment: "A later turn that uses one, without expanding, is the
		// referenced_later signal"). That is exactly what sweep_false_ref counts
		// (extract_sweep_apply.go's eventFalseRef, fired when cur.Referenced flips true) -- the
		// same counter this repo's own dash/sweepattr.go already reads into its own
		// "referenced_later" field (SweepLedger.Referenced).
		//
		// FalseRef/FalseRefWarm are left at their zero value on purpose. cg.sweep.false_ref means
		// "Swept items whose later reference was false" (events.md §6.9.1; SweepFacts's own field
		// comment says the same) -- a count of items that WERE swept. This engine has no counter
		// that means that today. sweep_apply_dropped_referenced_later, which an earlier revision
		// of this mapping used for FalseRef, counts recheck REFUSALS instead
		// (extract_sweep_recheck.go:37, extract_sweep_apply.go:1036): candidates the recheck
		// stopped BEFORE any sweep happened, so they were never applied at all. Feeding that into
		// FalseRef would report a swept-item count for items that were never swept. Similarly,
		// sweep_false_ref_warm is the warm SHARE of sweep_false_ref (extract_sweep_apply.go:786-789
		// fires it only inside the sweep_false_ref block), so once sweep_false_ref itself feeds
		// ReferencedLater instead of FalseRef, false_ref_warm has no matching total to be a share
		// of either. SweepFacts.FalseRef/FalseRefWarm are plain int, not pointers, so there is no
		// "not measured" encoding available: the accountant encoder sends 0 on the wire, the same
		// bytes a real zero count would send, not an omitted attribute. A researcher reading the
		// record cannot tell the two apart. Reporting 0 here is still more honest than inventing a
		// value from an unrelated counter, but it is an approximation of "absent", not the real
		// thing. A future accountant spec change could add a distinct post-apply false_ref counter
		// and, if the distinction matters, a pointer type that can encode real absence; until then,
		// leave these unset and read 0 on the wire as "no engine signal for this", not "measured
		// zero".
		sf := &events.SweepFacts{
			AppliedCold:     ev["sweep_applied_cold"],
			AppliedWarm:     ev["sweep_applied_warm"],
			ReferencedLater: ev["sweep_false_ref"],
			Reapplied:       ev["reapplied_same_session"] + ev["reapplied_cross_session"],
		}
		// warmGate's own 6-value closed set (extract_sweep_warm.go's warmGate, every "return
		// false, ..." plus its one "return true, \"\""'s accept event). At most one of these
		// normally fires per request; accept takes precedence when more than one did, since it is
		// the outcome worth surfacing over a refusal that preceded it on an earlier message.
		switch {
		case ev["sweep_warm_gate_accept"] > 0:
			sf.WarmGate = "accept"
		case ev["sweep_warm_gate_refuse_no_drop_proposed"] > 0:
			sf.WarmGate = "no_drop_proposed"
		case ev["sweep_warm_gate_refuse_no_valid_drop"] > 0:
			sf.WarmGate = "no_valid_drop"
		case ev["sweep_warm_gate_refuse_no_billed_size"] > 0:
			sf.WarmGate = "no_billed_size"
		case ev["sweep_warm_gate_refuse_does_not_pay_deep"] > 0:
			sf.WarmGate = "does_not_pay_deep"
		case ev["sweep_warm_gate_refuse_does_not_pay"] > 0:
			sf.WarmGate = "does_not_pay"
		}
		if v, ok := ev["sweep_warm_rewrite_tokens"]; ok {
			sf.WarmRewriteTokens = &v
		}
		return sf
	}
	return nil
}

// SummaryFactsFor reads cg.summary.* off cache_aware_summarizer's own Report (components.Report's
// SummaryGateBasis/SummaryGateTokens/SummaryReserveWritten/SummaryReserveUsed/SummaryReserveAgeS
// field comments, context-guru#1910). Returns nil when the summarizer did not run this request
// (not in cg.components) OR when the turn never reached the point where the component books
// GateBasis/GateTokens at all — only one of the three early declines (wire_groups_stale,
// summary_span_empty, summary_span_empty_after_expand_trim) returns before that point. A reuse,
// a graduated reserve, a side_request turn and a client_compaction turn all reach that point and
// set the group, even on a turn that never runs Trigger.Fires itself; GateBasis/GateTokens are
// required whenever the group is present at all (docs/events/events.md §6.9.1), and this
// component has nothing honest to report for them on the turns that return earlier.
//
// Refresh is deliberately left "": it comes from the keep-alive substitute decision
// (keepalive/keeper.go's fireSummarySubstitute), not this request-time Report, and where it
// belongs is still open (context-guru#1910's own Open Questions).
func SummaryFactsFor(comps []components.Report) *events.SummaryFacts {
	for _, c := range comps {
		if c.Component != summaryComponentName {
			continue
		}
		if c.SummaryGateBasis == "" {
			return nil
		}
		return &events.SummaryFacts{
			GateBasis:      c.SummaryGateBasis,
			GateTokens:     c.SummaryGateTokens,
			ReserveWritten: c.SummaryReserveWritten,
			ReserveUsed:    c.SummaryReserveUsed,
			ReserveAgeS:    c.SummaryReserveAgeS,
		}
	}
	return nil
}

// ExpandFactsFor builds cg.expand.* (events/cgengine.go's ExpandFacts) from a host's own
// response-time expand counters -- ExpandAccumulator (expand.go) is the shared way a host
// gathers them, and its own Facts() is the usual caller of this function. calls/tokens are the
// whole request's expand totals (every origin); sweepCalls/sweepTokens are the part of each that
// restored a sweep marker specifically (a subset, ExpandAccumulator.NoteSweepExpand's own doc
// comment); sweepFirstExpand is whether at least one of those sweep restores was a first expand
// of its own drop. Returns nil when calls is 0: no expand was possible (events/cgengine.go's own
// doc comment on a nil *ExpandFacts).
//
// ByOrigin holds at most one entry, the sweep's own booked operator name
// (accwire.Operator(sweepComponentName), "context-guru.extract_llm_sweep" -- the allowlisted form
// in Names.Operators, the same one acct.ops[].operator and cg.components[].name use for the
// sweep, so by_origin joins against them; a bare "sweep" is not in that list and the encoder
// (events/cgengine.go's expandAttrs, ops.go's opsEnumOr) would silently coerce it to "other"),
// built from sweepCalls/sweepTokens/sweepFirstExpand when sweepCalls > 0. The non-sweep
// remainder of calls/tokens (calls-sweepCalls,
// tokens-sweepTokens) is deliberately left OUT of ByOrigin: nothing in this engine attributes a
// non-sweep expand to the operator whose marker it restored (defer, split, summarize, ...), and
// cg.expand.by_origin does not need to sum to cg.expand.calls/.tokens -- those two already carry
// the true request-wide total, and a list is allowed to be a partial breakdown of it.
//
// The "first" value on that one entry is also an approximation of what docs/events/events.md
// §6.9.1 ("a first expand of THAT marker") asks for: the spec reads per-marker, but
// sweepFalseExp is a per-request tally (how many distinct sweep drops got their first expand this
// request, across possibly many different markers), not a per-marker flag. First here means "at
// least one sweep-drop first expand happened this request", which is the closest honest signal
// this engine has without per-marker tracking.
//
// Mismatches is always left nil: docs/events/events.md's own doc comment on cg.expand.mismatches
// says it stays absent until the host's expand checks the returned bytes' hash against the
// stored original, and this engine's own expand path (inband.RepairExpandErrors, the Drive loop)
// does not do that check.
//
// Dashboard-off gap closed: proxy.go's expandSinks now wires NoteExpand/NoteSweepExpand onto ac
// (cp when the dashboard is on, the lean accountant-only capture of accCapture when it is off),
// so a dashboard-off request's own expandAcc fills the same way, and noteCGExpand
// (dashcapture.go) runs from emitEvent (eventsemit.go) on both capture modes.
func ExpandFactsFor(calls, tokens, sweepCalls, sweepTokens int, sweepFirstExpand bool) *events.ExpandFacts {
	if calls == 0 {
		return nil
	}
	x := &events.ExpandFacts{Calls: calls, Tokens: tokens}
	if sweepCalls > 0 {
		x.ByOrigin = []events.ExpandOrigin{{
			Origin: accwire.Operator(sweepComponentName), Calls: sweepCalls, Tokens: sweepTokens, First: sweepFirstExpand,
		}}
	}
	return x
}

// DeferFactsFor reads the request-time half of cg.defer.* off di.Outcome, this engine's own
// tool-deferral decision (tooldefer.Apply, carried as *tooldefer.Info by this proxy's own
// deferInfo alias). Returns nil when deferral made no decision at all (di nil) -- events/
// cgengine.go's own "deferral is not in cg.components" case, the closest this engine has since
// tool deferral is not a registered components.Component with its own Report.
//
// Unlike Cortex -- whose research found WrongGuesses/Searches/DroppedSearches unreachable because
// nothing in Cortex calls tooldefer.Flow.Book -- THIS proxy's own response-time ledger
// (dashcapture.go's noteDefer, fed by tooldefer.Request) DOES book them, per finished request. Call
// AddResponseFacts (below) once that ledger entry is known, on the SAME *events.DeferFacts this
// function returns, to fill them in: a genuine gap Cortex had that this proxy's own lifecycle does
// not.
//
// Retries400 is left at 0 regardless: tooldefer.Gate.Retries is a process-wide atomic counter
// (tooldefer/gate.go), never a per-request figure, in both hosts. Reporting it as 0 is a known
// limitation, not a measured fact.
func DeferFactsFor(di *tooldefer.Info) *events.DeferFacts {
	if di == nil {
		return nil
	}
	o := di.Outcome
	df := &events.DeferFacts{
		ListTokens:  o.ListTokens,
		Loads:       len(o.Loads),
		DirectCalls: len(o.Direct),
	}
	switch o.ClientDisabled {
	case tooldefer.ReasonUnknownDescription, tooldefer.ReasonBreak:
		df.ClientSearchDisabled = o.ClientDisabled
	}
	// Outcome.Why is a shared free-text field; the deferral probe's own verdict is folded into it
	// as "probe_"+Verdict.String() only for Fail/Unknown (a Pass falls through with no
	// "probe_pass", tooldefer/apply.go's own v != Pass guard), so those are the only two values
	// this prefix parse can ever produce.
	if reason, ok := strings.CutPrefix(o.Why, "probe_"); ok {
		switch reason {
		case "fail", "unknown":
			df.Probe = reason
		}
	}
	return df
}

// AddResponseFacts fills df's response-time counts (WrongGuesses, Searches, DroppedSearches) from
// r, this proxy's own tool-deferral ledger entry for the finished response (tooldefer.Request,
// dashcapture.go's noteDefer) -- the gap DeferFactsFor's own doc comment names. Nil-safe: a request
// whose deferral never ran (df nil, since DeferFactsFor returned nil) fills nothing.
func AddResponseFacts(df *events.DeferFacts, r tooldefer.Request) {
	if df == nil {
		return
	}
	df.WrongGuesses = r.WrongGuesses
	df.Searches = r.Searches
	df.DroppedSearches = r.DroppedSearches
}
