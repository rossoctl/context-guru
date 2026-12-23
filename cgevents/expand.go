package cgevents

import (
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/components/offload"
)

// ExpandAccumulator accumulates one request's own expand counters into cg.expand.* (ExpandFacts),
// so a host does not keep its own copy of this bookkeeping. Both of this engine's hosts (this
// repo's own proxy, Cortex's core/plugins/contextguru) wire the SAME two callbacks the SAME way
// (inband.Sinks.NoteExpand/.NoteSweepExpand, called once per expand call as it resolves) -- this
// type is that bookkeeping, shared, so a host's own call site is two method values and one
// Facts() call at the end, not a set of hand-rolled int fields and the logic that fills them.
//
// Wire it with inband.Sinks{NoteExpand: acc.NoteExpand, NoteSweepExpand: acc.NoteSweepExpand},
// then call acc.Facts() once the request is over, for cg.Expand (events.CGEngineFacts.Expand).
// A nil *ExpandAccumulator is a valid, inert zero: every method and accessor below is a no-op/
// zero-value on it, so a host that does not yet have one for a given request (the engine never
// ran, or expand does not apply) can still call through it safely.
type ExpandAccumulator struct {
	calls, tokens        int
	sweepCalls, sweepTok int
	sweepFalseExp        int
}

// NoteExpand records one expand call and the tokens it restored, regardless of origin. Matches
// inband.Sinks.NoteExpand's signature exactly (proxy/dashcapture.go's own noteExpand, before this
// type existed, did the identical two-line increment).
func (a *ExpandAccumulator) NoteExpand(tokens int) {
	if a == nil {
		return
	}
	a.calls++
	a.tokens += tokens
}

// NoteSweepExpand records the part of NoteExpand's calls/tokens that restored a sweep marker
// specifically (note.Sweep), and whether it was a first expand of that drop with no earlier
// signal already counted (note.First && !note.Overlap -- note.Overlap means the drop had already
// been counted as referenced, so it is not a NEW false drop; offload.SweepExpandNote's own doc
// comment). Matches inband.Sinks.NoteSweepExpand's signature exactly.
//
// A caller with its own, host-specific use for note's other fields (note.Bytes, note.Warm,
// note.Rules -- this repo's own proxy/dashcapture.go keeps sweepExpandBytes/sweepFalseExpWarm/
// sweepExpandRules for exactly that, #1533's ratio conversion and #1191's per-rule dashboard
// events) still calls this too, for the cg.expand.* subset alone: this type does not replace a
// host's own broader sweep-expand bookkeeping, it only owns the part cg.expand.* needs.
func (a *ExpandAccumulator) NoteSweepExpand(tokens int, note offload.SweepExpandNote) {
	if a == nil || !note.Sweep {
		return
	}
	a.sweepCalls++
	a.sweepTok += tokens
	if note.First && !note.Overlap {
		a.sweepFalseExp++
	}
}

// Calls is the whole request's expand call count (every origin), for a host's own dashboard
// fields (this repo's own dash.Event.Expands) as well as Facts().
func (a *ExpandAccumulator) Calls() int {
	if a == nil {
		return 0
	}
	return a.calls
}

// Tokens is the whole request's restored-token total (every origin), for a host's own dashboard
// fields (dash.Event.ExpandTokens) as well as Facts().
func (a *ExpandAccumulator) Tokens() int {
	if a == nil {
		return 0
	}
	return a.tokens
}

// SweepCalls is the part of Calls that restored a sweep marker specifically, for a host's own
// dashboard fields (dash.Event.SweepExpands) as well as Facts().
func (a *ExpandAccumulator) SweepCalls() int {
	if a == nil {
		return 0
	}
	return a.sweepCalls
}

// SweepTokens is the part of Tokens that restored a sweep marker specifically, for a host's own
// dashboard fields (dash.Event.SweepExpandTokens) as well as Facts().
func (a *ExpandAccumulator) SweepTokens() int {
	if a == nil {
		return 0
	}
	return a.sweepTok
}

// SweepFalseExpands is how many sweep drops got a first expand this request with no earlier
// signal already counted (NoteSweepExpand's own doc comment on note.First/.Overlap) -- a real
// count, for a host's own dashboard fields (dash.Event.SweepFalseExpands), NOT the boolean
// Facts() derives from it (see Facts' own doc comment on why those two are different questions).
func (a *ExpandAccumulator) SweepFalseExpands() int {
	if a == nil {
		return 0
	}
	return a.sweepFalseExp
}

// Facts builds cg.expand.* (ExpandFactsFor) from this accumulator's own totals. See
// ExpandFactsFor's own doc comment for what each field means, the ByOrigin/ "first" caveats
// (the sweep's real booked operator name, not a bare "sweep"; the non-sweep remainder left
// unattributed; "first" as a per-request approximation of the spec's own per-marker wording), and
// the dashboard-off known gap -- all of that is this accumulator's behavior too, since Facts is a
// thin wrapper: sweepFirstExpand is SweepFalseExpands() > 0, collapsing the real per-request COUNT
// (what SweepFalseExpands itself answers, for a host's own dashboard) into the single bool
// ExpandFactsFor's own ByOrigin entry carries.
func (a *ExpandAccumulator) Facts() *events.ExpandFacts {
	if a == nil {
		return nil
	}
	return ExpandFactsFor(a.calls, a.tokens, a.sweepCalls, a.sweepTok, a.sweepFalseExp > 0)
}
