package components

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"regexp"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/cgskills"
	"github.com/rossoctl/context-guru/schema"
)

// Pipeline runs an ordered list of components over a request. Order is set by
// config (the pipeline: name-list); this type just executes it. Each component
// is isolated: a panic or error reverts only that component, and a component
// that fails to shrink the request is reverted too (never-worse guard, after
// rtk). The original request is always a valid fallback — fail open, always.
type Pipeline struct {
	comps   []Component
	emitter Emitter
	// fixedRestore is the config's `expand.fixed_restore` (#407). It lives on the pipeline
	// because the pipeline is the per-config-document value every host already holds per
	// tenant, and the decision spans all of its offloaders at once rather than any one of them.
	fixedRestore bool
	// inBandBreakpoint is the config's `expand.inband_breakpoint` (#784).
	inBandBreakpoint bool
	// effortGuide is the effort experiment's guide switch (config.Config.EffortFlags).
	effortGuide bool
	// effortOffer is the config's `effort_offer.enabled`.
	effortOffer bool
	// tailBreakpoint is the config's `cache.tail_breakpoint` (#795), resolved by the builder.
	tailBreakpoint bool
	// cgSkills is the config's `cg_skills` (auto, keep or remove): whether Context Guru's own skills
	// stay in the skills listing. See package cgskills.
	cgSkills string
}

// NewPipeline builds a pipeline from already-constructed components in order.
func NewPipeline(comps []Component, e Emitter) *Pipeline {
	if e == nil {
		e = NopEmitter{}
	}
	return &Pipeline{comps: comps, emitter: e}
}

// Emitter returns the pipeline's configured Emitter, so a caller that needs an optional
// capability on it (e.g. KeepAliveEmitter) has one path to reach it instead of threading a
// second field through every place a Pipeline is built. Nil-safe: a nil *Pipeline (a
// Tenancy built with none, or one from before a pipeline exists) reports NopEmitter, so a
// caller's type assertion simply finds nothing rather than panicking.
func (p *Pipeline) Emitter() Emitter {
	if p == nil {
		return NopEmitter{}
	}
	return p.emitter
}

// Names returns the component names in pipeline order, which is what makes an EMPTY pipeline
// reportable. Without it a caller can only see the per-component stats, and a pipeline configured
// with no components is indistinguishable there from one whose components all ran and did nothing:
// both are an empty map. That ambiguity is the same class as the one that made `cachesplit` (removed, #567) look
// dead for a release — it was Mutated-never-Acted by design, so acted/ran read 0% and a panel painted
// it red (docs/results/measured-2026-08.md). `off` is now the default preset, so the empty case is
// the COMMON case and has to be legible rather than merely correct.
func (p *Pipeline) Names() []string {
	if p == nil {
		return nil
	}
	out := make([]string, 0, len(p.comps))
	for _, c := range p.comps {
		out = append(out, c.Name())
	}
	return out
}

// Empty reports whether the pipeline runs no component. That is the `off` preset, which forwards every request
// untouched. A nil pipeline is empty.
func (p *Pipeline) Empty() bool { return p == nil || len(p.comps) == 0 }

// Run applies every enabled component to req in place and returns the aggregate
// report. req is mutated; on any per-component failure that component's changes
// are rolled back, so the returned request is never worse than the input.
func (p *Pipeline) Run(req *schemas.BifrostChatRequest, c *Ctx) *RunReport {
	rr := &RunReport{Session: c.Session, Mode: c.effMode()}
	// Hand cmdfilter its per-family ledger sink when the emitter implements one, so no
	// host has to thread a second field through every Ctx construction site.
	if c.FilterStats == nil {
		if s, ok := p.emitter.(FilterStatsSink); ok {
			c.FilterStats = s
		}
	}
	if c.Bypass {
		// A bypassed request is forwarded untouched, so there is nothing to compare and the token
		// count is left at zero: counting the whole transcript here cost ~0.35 s per MiB on the
		// request path (a 33 MiB compaction request took ~12 s before it was forwarded). The
		// dashboard writer counts it off the request path (Event.BypassTokens).
		return rr
	}
	rr.TokensBefore = schema.MessagesTokens(req)
	// The cut fraction of this pipeline, for a component that estimates the turns left before a cut. Only
	// ENABLED components count: a summarizer that is configured but off for this request cuts nothing.
	// An enabled summarizer that will not cut (no model resolved, its cache_state declines) still counts.
	// The horizon is shorter then, which is the safe direction.
	if c.CutFrac <= 0 {
		for _, comp := range p.comps {
			if cf, ok := comp.(CutFracProvider); ok && comp.Enabled(c) {
				if f := cf.CutFrac(); f > 0 && (c.CutFrac <= 0 || f < c.CutFrac) {
					c.CutFrac = f
				}
			}
		}
	}
	// ONE snapshot for the whole run, kept in step with req.Input as components land
	// (see runOne). Cloning the entire transcript per component was ~20% of the rewrite
	// path's CPU on real 600 KB Claude Code requests, and all but a handful of its
	// messages were re-cloned unchanged six times over.
	snap := schema.CloneMessages(req.Input)
	own := ownOutputs(req)
	// clientHash is the hash of each changed message's text as the client sent it, filled by the
	// first component that changes the message (see changesOf).
	clientHash := map[int]string{}
	for _, comp := range p.comps {
		if !comp.Enabled(c) {
			continue
		}
		rep := p.runOne(comp, req, c, &snap, own, clientHash)
		rr.Components = append(rr.Components, rep)
		rr.DurationMs += rep.DurationMs
		safeEmit(func() { p.emitter.Component(rep) })
	}
	rr.TokensAfter = schema.MessagesTokens(req)
	safeEmit(func() { p.emitter.Run(*rr) })
	return rr
}

// safeEmit runs an emitter callback under recover: metrics/observability must never
// break a request. A panicking emitter is swallowed (fail-open) rather than propagating
// out of Run, where — unlike component code — no other recover would catch it.
func safeEmit(fn func()) {
	defer func() { _ = recover() }()
	fn()
}

// runOne executes a single component with snapshot/restore isolation and the
// never-worse guard. It never returns an error — failures are recorded on the
// Report and the request is reverted.
// snap is the run's live snapshot: on entry it holds an independent deep copy of
// req.Input, and runOne leaves it holding one of req.Input on exit (re-cloning only
// what changed, or the lot after a revert or a count change).
func (p *Pipeline) runOne(comp Component, req *schemas.BifrostChatRequest, c *Ctx, snap *[]schemas.ChatMessage, own map[int]bool, clientHash map[int]string) (rep Report) {
	rep = Report{Component: comp.Name(), Mode: c.effMode()}
	before := *snap
	// revert installs the snapshot and re-establishes an independent one, because
	// req.Input now aliases the copy we were holding.
	revert := func() {
		req.Input = before
		*snap = schema.CloneMessages(before)
	}
	// baseline is the guard's OWN copy of the pre-run size. rep.TokensBefore is handed to
	// the component, so a component can write to it — mask and failed_run both did
	// (`rep.TokensBefore += saved`) — and comparing against the field let a component move
	// the goalpost and splice a request it had GROWN onto the wire. The never-worse
	// guarantee is the product's central safety claim, so it may not depend on component
	// cooperation. See TestNeverWorseGuardIgnoresAComponentInflatingItsOwnBaseline.
	baseline := tokensOf(before)
	rep.TokensBefore = baseline
	start := clock()

	defer func() {
		rep.DurationMs = float64(clock().Sub(start).Microseconds()) / 1000.0
		if r := recover(); r != nil {
			// Fail open: revert and record. A component panic never breaks the request.
			revert()
			rep.Reverted = true
			// A component's own deferred Skipped-guard (see extract_sweep.go) can already have run
			// during this same panic unwind, since Go runs defers on the way out. Clear it here so
			// Reverted and Skipped never both end up true on one Report -- a half-state that did not
			// exist before per-component defers started setting Skipped, and that a raw `skipped`
			// column reader would otherwise have to know to exclude Reverted to read correctly.
			rep.Skipped = false
			rep.TokensBefore = baseline
			rep.TokensAfter = baseline
			rep.Err = fmt.Errorf("panic: %v", r)
		}
	}()

	var err error
	switch t := comp.(type) {
	case Reformat:
		rep.Kind = "reformat"
		err = t.Reformat(req, &rep, c)
	case Offload:
		rep.Kind = "offload"
		var keys []string
		keys, err = t.Offload(req, &rep, c)
		rep.CacheKeys = keys
	default:
		// Registered but implements neither interface — skip, don't fail the run.
		rep.Skipped = true
		rep.TokensAfter = rep.TokensBefore
		return rep
	}

	after := tokensOf(req.Input)
	switch {
	case err != nil:
		revert()
		rep.Reverted = true
		rep.TokensBefore, rep.TokensAfter = baseline, baseline
		rep.Err = err
	case rep.Kind == "offload" && after < baseline && len(rep.CacheKeys) == 0 && !rep.Skipped && !rep.Irreversible:
		// An Offload that dropped content without stashing an original is a
		// contract violation — reversibility would be broken. Revert. (A
		// deliberate lossy drop under marker_mode summary/off sets rep.Irreversible
		// and is exempt: it chose no restoration, not forgot it.)
		revert()
		rep.Reverted = true
		rep.TokensBefore, rep.TokensAfter = baseline, baseline
		rep.Err = fmt.Errorf("offload dropped content without stashing a cache_key")
	case after > baseline:
		// never-worse: a component must not grow the request.
		revert()
		rep.Reverted = true
		rep.TokensBefore, rep.TokensAfter = baseline, baseline
	default:
		// Only a change that SURVIVED can be discarded by the writeback layer. Recording
		// it in the revert branches above would charge a rolled-back component for a
		// discard it never caused.
		rep.ChangedIdx = changedIdx(before, req.Input)
		if restoreOwn(&rep, before, req.Input, own) {
			after = tokensOf(req.Input)
		}
		// After restoreOwn: it can rewrite req.Input once changedIdx has run.
		rep.CountChanged = len(before) != len(req.Input)
		rep.Changes = changesOf(before, req.Input, rep.ChangedIdx, clientHash)
		if rep.CountChanged {
			if sc, ok := spliceOf(before, req.Input); ok {
				rep.Changes = []Change{sc}
				if c.OnSpliceInput != nil && sc.Splice != nil && sc.Splice.At+sc.Splice.Removed <= len(before) {
					func() {
						defer func() { _ = recover() }() // a host hook never breaks a request
						c.OnSpliceInput(sc.Splice.At, before[sc.Splice.At:sc.Splice.At+sc.Splice.Removed])
					}()
				}
			}
			// Indices before and after a count change do not line up, so the client hashes no
			// longer name the right messages. A later change on a message the splice kept is placed
			// by apply.OpsFromRun, which maps its index back; the hash is then of the text that
			// component read. Clearing keeps a stale hash from being reused.
			clear(clientHash)
		}
		rep.TokensBefore, rep.TokensAfter = baseline, after
		// A Reformat stashes nothing, and neither does an Offload that dropped content on purpose
		// (rep.Irreversible: marker_mode summary/off). Without a key, every consumer of CacheKeys
		// counts the run's saving as new content on every turn it is re-applied, so derive the
		// keys from the content instead. An Offload that stashed keeps its own: they are store keys.
		if rep.Kind == "reformat" || (rep.Irreversible && len(rep.CacheKeys) == 0) {
			rep.CacheKeys = reformatKeys(before, rep.ChangedIdx)
		}
		resync(snap, req.Input, rep.ChangedIdx)
	}
	return rep
}

// changesOf sizes each changed message and hashes its text AS THE CLIENT SENT IT. clientHash
// holds that hash for every message an earlier component of the run already changed; the first
// component to change a message sees the client's own text in before, so it records the hash. The
// hash therefore does not depend on what earlier components did: if one of them starts or stops
// acting between turns, a later component keeps the same ChangeID (accountant replay).
func changesOf(before, after []schemas.ChatMessage, idx []int, clientHash map[int]string) []Change {
	if len(idx) == 0 {
		return nil
	}
	out := make([]Change, 0, len(idx))
	for _, i := range idx {
		if i < 0 || i >= len(before) || i >= len(after) {
			continue
		}
		bt, at := schema.MessageText(before[i]), schema.MessageText(after[i])
		h, ok := clientHash[i]
		if !ok {
			sum := sha256.Sum256([]byte(bt))
			h = hex.EncodeToString(sum[:6])
			if clientHash != nil {
				clientHash[i] = h
			}
		}
		out = append(out, Change{Idx: i, BytesBefore: len(bt), BytesAfter: len(at), Hash: h})
	}
	return out
}

// spliceOf finds the one contiguous range that differs between before and after, by a common
// prefix and suffix scan with the same equality changedIdx uses (reflect.DeepEqual). The scan
// always yields a single range; if the true change was several, the range is wider than needed,
// which only makes the operation coarser, never wrong. The hash covers the removed messages' text
// before the run (the inserted text when nothing was removed, so the ChangeID is not constant).
func spliceOf(before, after []schemas.ChatMessage) (Change, bool) {
	p := 0
	for p < len(before) && p < len(after) && reflect.DeepEqual(before[p], after[p]) {
		p++
	}
	s := 0
	for s < len(before)-p && s < len(after)-p &&
		reflect.DeepEqual(before[len(before)-1-s], after[len(after)-1-s]) {
		s++
	}
	removed, inserted := before[p:len(before)-s], after[p:len(after)-s]
	if len(removed) == 0 && len(inserted) == 0 {
		return Change{}, false
	}
	var bb, ba int
	h := sha256.New()
	// A 0x00 byte separates the messages, so ["ab","c"] and ["a","bc"] hash apart.
	for k, m := range removed {
		t := schema.MessageText(m)
		bb += len(t)
		if k > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(t))
	}
	for k, m := range inserted {
		t := schema.MessageText(m)
		ba += len(t)
		if len(removed) == 0 {
			if k > 0 {
				h.Write([]byte{0})
			}
			h.Write([]byte(t))
		}
	}
	return Change{Idx: p, BytesBefore: bb, BytesAfter: ba,
		Hash:   hex.EncodeToString(h.Sum(nil)[:6]),
		Splice: &Splice{At: p, Removed: len(removed), Inserted: len(inserted)}}, true
}

// reformatKeys gives a Reformat the content-derived dedup keys an Offload gets for free
// from its stashes: one per message it rewrote, hashed over that message's text BEFORE
// the fold.
//
// Without them every Reformat run took metrics' keyless fallback (`SavedUnique += saved`,
// metrics/metrics.go), so SavedUnique was *defined* equal to Saved and
// overcount_ratio came out 1.0 by construction for format/textclean/toon/searchfold —
// read as "every token these remove is new money" when the truth is the opposite: an
// idempotent in-place fold re-folds the SAME message on every later turn, so its saving
// is re-counted per turn. Measured replay on the captured corpus: format 10.17x,
// textclean 95.29x. Only the first removal is new money, exactly as for an Offload.
//
// Keys are hashed over `before`, not the rewritten text, so the same tool output re-sent
// next turn maps to the same key however the fold re-renders it — and they are
// namespaced away from the store's stash keys because nothing is stashed here: a
// Reformat is lossless, these exist only to be counted.
func reformatKeys(before []schemas.ChatMessage, changed []int) []string {
	if len(changed) == 0 {
		return nil
	}
	keys := make([]string, 0, len(changed))
	for _, i := range changed {
		if i < 0 || i >= len(before) {
			continue
		}
		sum := sha256.Sum256([]byte(schema.MessageText(before[i])))
		keys = append(keys, "cg:fold:"+hex.EncodeToString(sum[:]))
	}
	return keys
}

// resync brings the run's snapshot back in step with a component's surviving output,
// re-cloning only the messages that changed. A changed COUNT (summarize) is the one case
// the index list cannot express — changedIdx returns nil for it, exactly as it does for
// "nothing changed" — so the length decides, and only that case re-clones the lot.
//
// Every snapshot entry stays exactly ONE clone of some live message — a message touched
// by several components is re-cloned from that component's own output each time — so
// this is as faithful as the per-component full clone it replaces, not a clone of a clone.
func resync(snap *[]schemas.ChatMessage, live []schemas.ChatMessage, changed []int) {
	if len(*snap) != len(live) {
		*snap = schema.CloneMessages(live)
		return
	}
	for _, i := range changed {
		(*snap)[i] = schema.CloneMessages(live[i : i+1])[0]
	}
}

// ownOutput matches a tool call that runs one of context-guru's own READ commands: the plugin's
// `scripts/cg.py <read subcommand>` or `scripts/tv.py`, matched by the script and the
// subcommand rather than the directory, because the directory is not ours to name (an installed
// Claude Code plugin lives under …/<version>/, a --plugin-dir one under any name, and the Codex
// skills run `python3 ../../scripts/cg.py …` relative to the skill). Nothing else is exempt: not
// another plugin's script, not a path that happens to contain "context-guru", and not cg.py's
// apply/revert, which change a setting rather than report one. Matched against the call's JSON
// arguments, so a quote may arrive escaped.
var ownOutput = regexp.MustCompile(`(^|[\s"'/])scripts/(cg\.py(\\?["'])?\s+(adapt|home|savings|cache|waste|session|doctor)(\s|\\?["']|$)|tv\.py\b)`)

// toolCallsOf is schema.ToolCalls, a variable so a test can make it panic.
var toolCallsOf = schema.ToolCalls

// ownOutputs are the tool results our own plugin commands produced. They are the product's
// answer to the user — a report, a cost table, the question it is about to ask — and the agent
// is told to print them verbatim, so no component may change a byte of one: a compacted
// report is a wrong report.
func ownOutputs(req *schemas.BifrostChatRequest) (out map[int]bool) {
	// Runs before any component, outside runOne's recover: a panic here exempts nothing rather
	// than failing the request.
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	for i, tc := range toolCallsOf(req) {
		if ownOutput.MatchString(tc.Args) {
			if out == nil {
				out = map[int]bool{}
			}
			out[i] = true
		}
	}
	return out
}

// restoreOwn puts back any of our own outputs a component changed, so the rest of its work
// stands. It reports whether it restored anything. A count change (a summarizer) has no
// per-message diff to restore and is left alone.
func restoreOwn(rep *Report, before, live []schemas.ChatMessage, own map[int]bool) bool {
	if len(own) == 0 || len(before) != len(live) {
		return false
	}
	kept, restored := rep.ChangedIdx[:0], false
	for _, i := range rep.ChangedIdx {
		if own[i] {
			live[i] = schema.CloneMessages(before[i : i+1])[0]
			restored = true
			continue
		}
		kept = append(kept, i)
	}
	if restored {
		rep.ChangedIdx = kept
		rep.Gate("own_output")
	}
	return restored
}

func tokensOf(msgs []schemas.ChatMessage) int {
	return schema.MessagesTokens(&schemas.BifrostChatRequest{Input: msgs})
}

// changedIdx returns the indices at which a component's output differs from its
// input, so the writeback layer can attribute a discarded change to the component
// that made it. Count changes (summarize) yield nil — those go down the rebuild path,
// which never discards per-message.
//
// reflect.DeepEqual, not a marshal-and-compare: this runs per component per request
// purely for a diagnostic, so it must stay cheap. Measured on a realistic 80-message
// request, marshalling both sides cost 20.52 ms/op vs 16.56 ms (−19.3%) and 3,206 extra
// allocs. Struct equality is the same decision here — the writeback loop's own marshal
// is what actually decides whether to splice.
func changedIdx(before, after []schemas.ChatMessage) []int {
	if len(before) != len(after) {
		return nil
	}
	var out []int
	for i := range after {
		if !reflect.DeepEqual(before[i], after[i]) {
			out = append(out, i)
		}
	}
	return out
}

// RecordDiscards emits one follow-up Report per component whose changes the
// writeback layer threw away, so a silently-suppressed component is visible in
// telemetry instead of looking like a working one. discarded maps req.Input index ->
// number of discarded changes at that index; hosts call this after the splice.
//
// One discarded message is charged to exactly ONE component: the LAST one that
// changed that index. Several components can touch the same message, but the
// writeback layer discards the final cumulative state, so that component's change is
// the one actually thrown away — charging every earlier toucher too would make this
// counter a false-positive generator, and its whole point is to be trustworthy enough
// to catch a #32-class bug.
func (p *Pipeline) RecordDiscards(rr *RunReport, discarded map[int]int) {
	if p == nil || rr == nil || len(discarded) == 0 {
		return
	}
	// owner[i] = index into rr.Components of the last component that changed message i.
	owner := map[int]int{}
	for c := range rr.Components {
		for _, i := range rr.Components[c].ChangedIdx {
			owner[i] = c
		}
	}
	counts := map[int]int{} // component index -> discards charged
	for i, n := range discarded {
		if c, ok := owner[i]; ok {
			counts[c] += n
		}
	}
	for c, n := range counts {
		d := Report{Component: rr.Components[c].Component, Kind: rr.Components[c].Kind, Discarded: n}
		safeEmit(func() { p.emitter.Component(d) })
	}
}

// Find returns the configured component with this name, or nil. It is Has for the case
// where the host needs the component's CONFIGURATION and not just its presence — toolfilter
// carries the account's removal list, and a body-level transform in apply cannot read it off
// a boolean. Callers type-assert to the narrow interface they need.
func (p *Pipeline) Find(name string) Component {
	if p == nil {
		return nil
	}
	for _, c := range p.comps {
		if c != nil && c.Name() == name {
			return c
		}
	}
	return nil
}

// HasOffload reports whether any component in this pipeline is an Offload — i.e. whether a
// request through it can produce a `<<cg:HASH>>` marker at all.
//
// Asked by the host to decide whether advertising `context_guru_expand` is meaningful. A
// pipeline with no Offload mints no markers, so every expand call a model makes against it MUST
// fail: there is nothing in the Store to resolve. Advertising it there costs a wasted round trip
// and a step of the user's turn to learn that.
//
// A type assertion, deliberately, rather than a list of component names: a name list is a second
// copy of "which components are lossy" that drifts the moment somebody adds one, and the
// interface is the definition. `components.Offload` cannot be implemented by accident — it
// requires returning cache keys that prove the original was stashed.
func (p *Pipeline) HasOffload() bool {
	if p == nil {
		return false
	}
	for _, c := range p.comps {
		if _, ok := c.(Offload); ok {
			return true
		}
	}
	return false
}

// SetFixedRestore records the config's `expand.fixed_restore` switch. Set once by the
// builder, before the pipeline serves a request.
func (p *Pipeline) SetFixedRestore(on bool) { p.fixedRestore = on }

// FixedRestore reports whether expanded content is restored as a separate message at a fixed
// anchor rather than by un-compacting the original in place (#407). Nil-safe: false.
func (p *Pipeline) FixedRestore() bool { return p != nil && p.fixedRestore }

// SetInBandBreakpoint records the config's `expand.inband_breakpoint` switch. Set once by the
// builder, before the pipeline serves a request.
func (p *Pipeline) SetInBandBreakpoint(on bool) { p.inBandBreakpoint = on }

// InBandBreakpoint reports whether the host moves the last cache_control in messages to the end
// of an in-band follow-up request (#784). Nil-safe: false, the default.
func (p *Pipeline) InBandBreakpoint() bool { return p != nil && p.inBandBreakpoint }

// SetEffortOffer records the config's effort offer switch (`effort_offer.enabled`, or the effort
// experiment: config.Config.EffortFlags). Set once by the builder, before the pipeline serves a
// request.
func (p *Pipeline) SetEffortOffer(on bool) { p.effortOffer = on }

// SetEffortGuide records whether the effort guide block goes into main-session requests (the
// effort experiment: config.Config.EffortFlags). Set once by the builder, before the pipeline
// serves a request.
func (p *Pipeline) SetEffortGuide(on bool) { p.effortGuide = on }

// EffortGuide reports whether apply adds the effort guide block to a main-session request
// (package effortoffer). Nil-safe: false, the default.
func (p *Pipeline) EffortGuide() bool { return p != nil && p.effortGuide }

// EffortOffer reports whether an answered effort offer becomes a per-message effort marker
// (package effortoffer). Nil-safe: false, the default.
func (p *Pipeline) EffortOffer() bool { return p != nil && p.effortOffer }

// SetTailBreakpoint records the config's `cache.tail_breakpoint` switch, as resolved by the
// builder. Set once, before the pipeline serves a request.
func (p *Pipeline) SetTailBreakpoint(on bool) { p.tailBreakpoint = on }

// TailBreakpoint reports whether apply adds a breakpoint at the end of a request whose client put
// its last one far from the end (#795). Nil-safe: false, which is also what a pipeline built
// without the config's builder reads.
func (p *Pipeline) TailBreakpoint() bool { return p != nil && p.tailBreakpoint }

// SetCGSkills records the config's `cg_skills` value. Set once by the builder, before the pipeline
// serves a request. The empty string means auto.
func (p *Pipeline) SetCGSkills(mode string) { p.cgSkills = mode }

// KeepCGSkills reports whether Context Guru's own skills (package cgskills) stay in the skills
// listing of a request. With `cg_skills: auto`, the default, they stay only while tool deferral is
// on, which is the `ultrahigh` preset. A pipeline with no component (`off`) never edits a request, so apply
// does not ask it: see Empty. A value the builder never checked keeps them: fail open, nothing is edited.
// Nil-safe.
func (p *Pipeline) KeepCGSkills() bool {
	if p == nil {
		return false
	}
	deferOn := false
	if d, ok := p.Find("toolfilter").(interface{ Defers() bool }); ok {
		deferOn = d.Defers()
	}
	keep, err := cgskills.Keep(p.cgSkills, deferOn)
	return err != nil || keep
}

// Has reports whether a component with this name is configured in the pipeline.
// Hosts use it to gate body-level work that belongs to a component's concern but
// cannot be done inside it — e.g. cacheinject's cache-prefix repair, which must
// touch the top-level `system` array that components never see.
func (p *Pipeline) Has(name string) bool {
	if p == nil {
		return false
	}
	for _, c := range p.comps {
		if c != nil && c.Name() == name {
			return true
		}
	}
	return false
}
