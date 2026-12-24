package lifecycle

import (
	"bytes"
	"sync"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/adjudicate"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/inband"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/thread"
)

// preWarnOnce logs Pre.Check() at most once per process (#1796): Pre is rebuilt fresh for every
// request, but a host's wiring of it — which hooks it sets — does not change request to request,
// so the first call is effectively "at host start" for this purpose.
var preWarnOnce sync.Once

// Pre is the input of Prepare: the facts of one request and the steps only the host can do.
// Every hook may be nil; a nil hook is skipped.
type Pre struct {
	Wire     string
	Provider bschemas.ModelProvider
	Mode     components.Mode
	// Bypassed is the request's final bypass flag (the header, or CompactionGate's size bypass).
	Bypassed bool
	Pipe     *components.Pipeline
	// Store is the tenant's store. Expand injection asks it whether it persists. It is read inside
	// Prepare, where a panic fails open.
	Store interface{ Persists() bool }
	// Client is the request's client (agent.Identify). The effort offer reads it to know which
	// extra user text blocks to ignore. The zero value is the generic fallback.
	Client agent.Client
	// EffortStore holds the effort offer's per-thread refusal flag (effortoffer.Refused). nil
	// means no memory: the host then retries each refused request on its own.
	EffortStore effortoffer.KV
	// InjectExpand is the expand injection mode ("" means expand.InjectAuto).
	InjectExpand string
	// InjectAdjudicate is the adjudication tool injection mode ("" means adjudicate.InjectAuto).
	// adjudicate.InjectNever turns the injection off, for a host that has no handler for the tool.
	InjectAdjudicate string
	// EffortCanResend is the host's veto on the effort offer step. It says whether the host can send a
	// refused request again without the marker. A host that cannot resend (no Resender on its
	// listener) must not get a marker that may need a resend. It runs before the effort step reads
	// any content. nil means yes: the default is today's behavior.
	EffortCanResend func() bool
	// EffortBodyApplied is the host's second veto on the effort offer step. It says whether the
	// host's write of the body took effect. The host writes the body in Done or Account (both run
	// before the effort step) and gives back the result here. A marker on a body the host did not
	// write would never reach the upstream, and the host would then settle a refusal it did not
	// see. nil means yes.
	EffortBodyApplied func() bool
	// Orig is the request as the agent sent it. Prepare forwards it when a step panics.
	Orig []byte
	// MakeThreadOf builds the thread resolver of the request (thread.Tracker.ResolveSession bound to
	// it). Prepare calls it after the repair and anchor steps and just before the pipeline, and passes
	// the result to Apply. Prepare calls the resolver again when apply returned before it resolved
	// the thread. The result is in Prepared.ThreadOf.
	MakeThreadOf func() func(session string) thread.Result

	// RepairExpand puts back the content a client's own error answer to our expand tool replaced.
	// It runs first, only when the host rewrites the request. It returns the body and the number of
	// repairs.
	RepairExpand func(body []byte) ([]byte, int)
	// Apply runs the pipeline: the host's observe-versus-enforce choice. It gets the body and the
	// thread resolver, and gives back the body, the time to charge to the request and the trace.
	Apply func(body []byte, threadOf func(session string) thread.Result) ([]byte, time.Duration, apply.Trace)
	// Applied runs right after the pipeline, before the thread is resolved. The host notes the
	// latency and the trace here.
	Applied func(tr apply.Trace, added time.Duration)
	// Observed runs once the thread is known, and before the keep-alive arrival. The host notes the
	// thread and the savings record here.
	Observed func(th thread.Result, tr apply.Trace, added time.Duration)
	// Arrive tells the keep-alive and the predictor that a real request arrived on this thread.
	Arrive func(session, threadID string)
	// Settled runs after the stale keep-alive candidate is cleared.
	Settled func(tr apply.Trace, added time.Duration)
	// ToolDefer runs last, on the final tools array, only when the host rewrites the request. It
	// gives back the body to forward.
	ToolDefer func(tr *apply.Trace, th thread.Result, body []byte) []byte
	// Done runs at the end with the body that goes upstream, before the effort offer step: the
	// effort marker is not part of the body the accountant prices, so no operation position
	// moves.
	Done func(th thread.Result, body []byte, tr apply.Trace)
	// Account runs right after Done, with the same body. The host closes the savings record here: it
	// opens the accountant record. client builds, on demand, the client body the accountant must read: Pre.Orig
	// less the cg-skills lines the request removed (apply.ClientForAccountant). Prepare does no
	// work on the body until the host calls client, so the host calls it off the request path
	// (issue #1059). A host never needs its own call to apply.ClientForAccountant.
	//
	// A host that gets its client body elsewhere (Cortex's accountant client body, not Pre.Orig) calls
	// adjust(own) instead of client(), never both, because each runs the listing drop. It returns own less the same lines, by the same rule. Like client,
	// it does no work until the host calls it, so the host calls it off the request path.
	Account func(th thread.Result, body []byte, tr apply.Trace, client func() []byte, adjust func(own []byte) []byte)
	// OnRepair and OnStray report counts of repaired and answered calls, for the host's log.
	OnRepair func(n int)
	OnStray  func(n int)
}

// Prepared is what Prepare gives back. It is filled in step by step: when a step panics, the
// fields set before it stay set, as the host's own hoisted variables did.
type Prepared struct {
	// Body is the body to forward. On a panic it is Pre.Orig.
	Body []byte
	// PreBody is the body the pipeline received, before any component ran.
	PreBody []byte
	// Anchor is where in-band expands are restored from the next turn on. nil when fixed restore is off.
	Anchor *expand.Anchor
	Trace  apply.Trace
	Added  time.Duration
	// ThreadID is the thread of the request. "" when the thread was not resolved yet.
	ThreadID string
	// ThreadOf is the resolver MakeThreadOf built. nil when a step before it panicked.
	ThreadOf func(session string) thread.Result
	// EffortOffer is what the effort offer step did. Applied > 0 means Body holds a per-message
	// effort marker, and the host must send the header effortoffer.BetaHeader gives.
	EffortOffer effortoffer.Result
	// BeforeEffort is the body from before the effort step. Set only when EffortOffer.Applied > 0.
	// A host that sees the upstream refuse the marker sends it (effortoffer.RetryRefused).
	BeforeEffort []byte
	// EffortThreadKey is the thread key (thread.Key) that holds the refusal flag of the effort
	// offer. Set with BeforeEffort.
	EffortThreadKey string
	// Effort is the three fields above as the one value every host gets (effortoffer.Run; apply.Trace.Effort
	// is the same type). nil when no marker was placed.
	Effort *effortoffer.Run
	// Panic is the recovered value, nil when no step panicked.
	Panic any
}

// Prepare runs every step before the request goes upstream, in the one order that is right:
//
//  1. expand repair, then the answer to a stray call to our adjudication tool;
//  2. the fixed-restore anchor;
//  3. the pipeline (Pre.Apply), with the keep-alive start time taken just before it;
//  4. the thread (from apply, else resolved here);
//  5. Pre.Observed, then Pre.Arrive, then the clear of the stale keep-alive candidate;
//  6. the expand injection, then the adjudication injection, then tool deferral;
//  7. Pre.Done, then Pre.Account, then the effort offer (Pipeline.EffortOffer): an answered offer becomes a
//     per-message effort marker. It comes last so every earlier step sees the body without it.
//
// Steps 1, 2 and 6 run only when the host rewrites the request (not in observe mode, not bypassed).
// In step 7 only the effort offer is gated that way. Pre.Done and Pre.Account always run.
// Prepare fails open: a panic in any step, hooks included, gives back Pre.Orig.
func Prepare(p Pre) *Prepared {
	preWarnOnce.Do(func() { hostcheck.Warn("lifecycle.Pre", p.Check()) })
	out := &Prepared{Body: p.Orig}
	body := p.Orig
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				out.Panic = rec
				out.Body = p.Orig
			}
		}()
		enforce := Enforcing(p.Mode, p.Bypassed)
		// The rewrites of the client's own messages before the pipeline. The accountant reads the
		// client body, so each needs its own operation, ahead of the pipeline's (#1823).
		var preOps []accountant.Operation
		if enforce {
			if p.RepairExpand != nil {
				var n int
				before := body
				body, n = p.RepairExpand(body)
				preOps = append(preOps, inband.RepairOps(before, body)...)
				if n > 0 && p.OnRepair != nil {
					p.OnRepair(n)
				}
			}
			var strays int
			before := body
			if body, strays = adjudicate.AnswerStrayCalls(p.Wire, body); strays > 0 && p.OnStray != nil {
				p.OnStray(strays)
			}
			if !bytes.Equal(before, body) {
				preOps = append(preOps, accwire.For(before).MessageOps(accwire.OpAdjudicate, before, body)...)
			}
		}
		if enforce && p.Pipe.FixedRestore() {
			if at, fp, ok := expand.AnchorPoint(p.Wire, body); ok {
				out.Anchor = &expand.Anchor{At: at, Fp: fp}
			}
		}
		// Taken BEFORE the pipeline: the clear below must spare a candidate this request's own run
		// wrote. See offload.ClearStaleKeepAliveCandidate.
		startedAt := time.Now()
		var threadOf func(session string) thread.Result
		if p.MakeThreadOf != nil {
			threadOf = p.MakeThreadOf()
		}
		out.ThreadOf = threadOf
		out.PreBody = body
		out.Body = body
		var tr apply.Trace
		var added time.Duration
		body, added, tr = p.Apply(body, threadOf)
		if len(preOps) > 0 {
			tr.Ops = append(preOps, tr.Ops...)
		}
		out.Body, out.Added, out.Trace = body, added, tr
		if p.Applied != nil {
			p.Applied(tr, added)
		}
		th := tr.Thread
		if !tr.ThreadResolved {
			// apply returned before it resolved the thread (no message list, observe mode, bypass).
			if threadOf != nil {
				th = threadOf(tr.Session)
			} else {
				th = thread.Result{ID: thread.Primary, Source: thread.SourceSession}
			}
		}
		out.ThreadID = th.ID
		if p.Observed != nil {
			p.Observed(th, tr, added)
		}
		if p.Arrive != nil {
			p.Arrive(tr.Session, th.ID)
		}
		offload.ClearStaleKeepAliveCandidate(thread.Key(tr.Session, th.ID), startedAt)
		if p.Settled != nil {
			p.Settled(tr, added)
		}
		if enforce {
			body = InjectTools(p.Wire, p.Provider, p.Pipe, p.InjectExpand, p.InjectAdjudicate, p.Store.Persists(), body)
			if p.ToolDefer != nil {
				body = p.ToolDefer(&tr, th, body)
				// ToolDefer may append to tr.Ops. Nothing else changes tr after Apply, so this is the only refresh.
				out.Trace = tr
			}
		}
		out.Body = body
		if p.Done != nil {
			p.Done(th, body, tr)
		}
		if p.Account != nil {
			orig := p.Orig
			// The client body less the cg-skills lines the request had removed, plus the effort guide block
			// when apply added it: both are text Context Guru adds or takes out, never a saving.
			adjust := func(own []byte) []byte { return apply.AccountantClient(own, tr) }
			p.Account(th, body, tr, func() []byte { return adjust(orig) }, adjust)
		}
		// No marker on a thread where the upstream refused one before (effortoffer.NoteRefused): Place asks.
		if key := thread.Key(tr.Session, th.ID); enforce && p.Pipe.EffortOffer() && p.effortAllowed() {
			// effortoffer.Place fails open: a body it cannot read comes back unchanged. It is the one call
			// of the step: apply.BodyOpts makes the same call for a host that places the step itself
			// (apply places none unless the host set Opts.EffortHostHandles).
			// A host that runs Prepare must not set Opts.EffortHostHandles: if it does, apply places the
			// marker, this call places none, Prepared.Effort stays nil, and the Run is in Trace.Effort only.
			var run *effortoffer.Run
			if body, run = effortoffer.Place(p.Wire, p.Client, p.EffortStore, key, body); run != nil {
				out.Effort, out.EffortOffer = run, run.Result
				out.BeforeEffort, out.EffortThreadKey = run.Before, key
			}
			out.Body = body
		}
	}()
	return out
}

// effortAllowed runs the host's vetoes of the effort offer step. A nil gate says yes.
func (p Pre) effortAllowed() bool {
	return (p.EffortCanResend == nil || p.EffortCanResend()) && (p.EffortBodyApplied == nil || p.EffortBodyApplied())
}

// Inject advertises the proxy's own tools on a request the host rewrites: the expand tool, then
// the adjudication tool. Both are sticky and appended last, so the provider's cached prefix
// stays warm. Under expand.InjectAuto the expand tool goes in only when the pipeline can mint a
// marker (Pipeline.HasOffload). The adjudication tool goes in only for a pipeline with
// extract_llm_sweep, on a wire whose prefixed ask has an adapter.
//
// Hosts call it only for a request they rewrite. Observe mode and a bypassed request are
// forwarded byte for byte, so nothing is injected there. The agent's own compaction request is
// not bypassed, so it gets the tool like every earlier turn of its thread. That keeps the tools
// array, which the provider hashes ahead of messages, the same as on the previous turn.
//
// Known gaps this leaves on a compaction turn (the prompt tells the model to call no tool, so
// both need a model that ignores it):
//   - OpenAI dialect with stream:true: if the model calls context_guru_expand (or
//     context_guru_adjudicate, declared on Chat since #1030), the client gets the raw tool call.
//     The proxy does not inspect non-Anthropic SSE (see the isSSE case in serve). Claude Code
//     uses the Anthropic dialect and is not hit.
//   - Any dialect: if the model calls expand on every round, the client gets the raw tool call
//     after maxExpandRounds, with no summary. That takes 4 calls in a row.
//
// compactionexpand_test.go pins both, so a change shows.
//
// Why `auto` asks Pipeline.HasOffload rather than a list of presets: a pipeline with no offload
// declared a tool whose every use is guaranteed to fail, and `off` is the A/B control arm, which
// must not carry an extra tool. The adjudication tool is gated on pipeline membership and the
// provider, both byte-stable under one config, so the tools array never flaps from turn to turn.
func Inject(wire string, provider bschemas.ModelProvider, pipe *components.Pipeline, injectExpand string, storePersists bool, body []byte) []byte {
	return InjectTools(wire, provider, pipe, injectExpand, adjudicate.InjectAuto, storePersists, body)
}

// InjectTools is Inject with a mode for the adjudication tool. adjudicate.InjectNever injects no
// adjudication tool. Nothing else reads the tool: the accountant op, the stray-call repair and
// the stream filter all key on a tool that is present in the body. The sweep's prefixed ask
// (cheapmodel.CompletePrefixed) also keeps the tools array, so it sees the tool only when it is there.
//
// The mode is a host constant, fixed per config like pipeline membership. Flipping it in the middle
// of a session changes the tools array, so it invalidates the cached prefix from position zero.
func InjectTools(wire string, provider bschemas.ModelProvider, pipe *components.Pipeline, injectExpand, injectAdjudicate string, storePersists bool, body []byte) []byte {
	im := injectExpand
	if im == "" {
		im = expand.InjectAuto
	}
	if im != expand.InjectAuto || pipe.HasOffload() {
		body, _ = expand.Inject(wire, im, body, storePersists)
	}
	if injectAdjudicate != adjudicate.InjectNever && (provider == bschemas.Anthropic || schema.IsResponses(wire) || wire == schema.WireOpenAI) && pipe.Has("extract_llm_sweep") {
		body, _ = adjudicate.Inject(wire, body)
	}
	return body
}
