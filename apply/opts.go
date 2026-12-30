package apply

import (
	"reflect"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/modes"
	"github.com/rossoctl/context-guru/thread"
)

// Opts is BodyOpts' input: everything the positional BodyFull takes, plus the operating
// mode (#31) and the per-session boundary tracker.
//
// A struct rather than more positional arguments: the parameter list was already at the
// limit of readability, and these fields are set by one host only.
type Opts struct {
	Provider bschemas.ModelProvider
	Body     []byte
	// API identifies the wire envelope. Empty means Chat Completions / Messages;
	// "responses" (or the upstream path "/v1/responses") selects OpenAI's native Responses
	// instructions+input shape. schema.WireFor reads it.
	API string
	// Session is the host-supplied session id ("" => content hash).
	Session string
	// RequestID is the host's id for this request, "" when it has none. It reaches the components as
	// Ctx.RequestID, and from there each model call a component starts (ModelCall.ParentRequestID), so a call
	// that ends after the request can still be joined to it. Use the id the host gives the request's own record.
	RequestID string
	// ThreadOf, when set, finds the thread of the session this request belongs to (see
	// package thread). It is called once, as soon as the session id is resolved and BEFORE the
	// pipeline runs, so components see the thread on Ctx.Thread; the result rides on
	// Trace.Thread. nil leaves every request on the primary thread.
	//
	// A host builds it with thread.ResolveSession, the rule the proxy uses too (proxy/thread.go
	// threadFor). ResolveSession gives the primary thread for an empty session and recovers a
	// panic. Keep one thread.Tracker per process, because it holds per-session state:
	//
	//	orig := body // the request as the agent sent it, saved before the pipeline runs
	//	agentID, _ := thread.HeaderAgentID(agent.Identify(req.Header).SubagentID())
	//	opts.ThreadOf = func(session string) thread.Result {
	//		// agentall is github.com/rossoctl/context-guru/agent/all. With no headers, pass nil.
	//		res, _ := tracker.ResolveSession(tenant, session, agentID, orig, agentall.IsClientCompaction(req.Header, orig))
	//		return res
	//	}
	//
	// A host that holds the agent.Client calls ResolveSessionFacts instead, with
	// thread.ClientFacts{MarksSubagents: client.MarksSubagents()}. Then a Claude Code main agent that lost
	// the thread id "" gets it back (#1906). ResolveSession is the same call with no facts.
	//
	// Call ThreadOf (and so Resolve) once per request: each call records the request as its
	// thread's newest turn. If Trace.ThreadResolved is false after the call, apply returned
	// before it called ThreadOf (no message list, or no message it can use). Then call the same
	// function yourself with Trace.Session, so the finish side below still has a thread.
	// Trace.Session is "" in that case, so the result is the primary thread.
	//
	// lifecycle.Prepare runs the request-side steps in their order, lifecycle.Request.Opts builds the
	// shared options, and lifecycle.Finish runs the finish-side steps below.
	//
	// Host contract. Once ThreadOf is set, components key their state by
	// thread.Key(session, threadID). Make the finish-side calls with the same thread
	// (threadID = Trace.Thread.ID, session = Trace.Session), or state is written under one key
	// and read under another:
	//
	//   - lifecycle.Prepare calls offload.ClearStaleKeepAliveCandidate(thread.Key(session, threadID),
	//     startedAt) for the host, after the pipeline and after the keep-alive arrival.
	//   - lifecycle.Finish calls, for the host, RecordBilledInput and RecordBilledInputThread (only when
	//     usage is OK, and in observe mode for the shadow store too), offload.ResolveDeferredCacheAwareSummary
	//     and offload.ResolveWarmQuestion, all with the same session and threadID.
	//   - The host keeps every keepalive.Keeper call (ArriveAt, Depart, WaitingFor, RaiseWaitPlan and the
	//     others) with keepalive.Key{Tenant: tenant, Session: session, Thread: threadID}. It passes them
	//     to Prepare (Arrive) and Finish (Touch) as function values, so they run in the right order.
	ThreadOf func(session string) thread.Result
	// Tenant namespaces the session id in a hosted, multi-tenant deployment. Empty
	// in single-tenant use, which leaves session keys byte-identical to before this
	// field existed.
	//
	// It has to exist because the fallback session id is a content hash of the system
	// prompt plus the first user message. Two people running the same agent on the
	// same repository produce the SAME hash — so without a namespace they would share
	// one session key, and therefore one sticky offload set and one cached-prefix
	// boundary. That is a cross-tenant state collision arrived at by nobody doing
	// anything wrong.
	Tenant string
	Bypass bool
	// Client is the client that sent the request, agent.Identify(headers), found once by the host. A zero
	// Client is fine: it gets the rules every client falls back to (agent/rules.go). apply reads it to find
	// the skills the model loaded (cgskills).
	Client agent.Client
	Models components.ModelSpec
	// Window is the model's resolved context window (max input tokens; 0 = unknown).
	Window int
	// WindowExact says Window is a figure published for THIS model rather than a family
	// guess. False when unknown, and false when it came from the substring table of last
	// resort — which answers 200,000 for every Opus, five times low. A component deciding
	// "how full is the context" must not act on a guess; one setting a per-output floor may.
	// See modelinfo.ExactResolver.
	WindowExact bool
	// CompactionPoint is C in provider-billed tokens: where the conversation's own compaction
	// mechanism acts. 0 = unknown, and components fall back to Window. See
	// compactionpoint for the definition and why it is not the window.
	CompactionPoint int
	// CompactionPointSource is "measured" | "assumed" | "configured" | "client_default" | "learned" | "claude_assumed" | "operator" | "window_fallback".
	CompactionPointSource string
	// CompactionPointKind is Point.Kind() of the point the two fields above came from. "" reads as fractional.
	CompactionPointKind compactionpoint.Kind
	// CacheMode is "auto" (default) | "on" | "off" — see resolveCacheAware.
	CacheMode string
	// Now is the clock, injected so idle-time reasoning is testable. Zero means time.Now().
	Now time.Time
	// SelfRates are the per-token rates of the model a NeedsModel component would call via
	// `model.source: incoming` — i.e. the request's own model. Supplied by the host, which is
	// the only layer with a Pricer. Zero means unknown and the component falls back.
	SelfRates components.TokenRates
	// RatesFor resolves the operator's rate card for a NAMED model, so a component that
	// compacts with a model other than the request's own can price its own calls from the
	// same card the bill is computed from. nil means unavailable; the component falls back.
	RatesFor func(model string) components.TokenRates

	// Mode is the operating mode. Empty means components.ModeSync, so a caller that does
	// not know about modes gets exactly today's behavior.
	Mode components.Mode
	// HeadTTL1h asks for the provider's one-hour cache tier on the HEAD breakpoints
	// (`tools`, `system`) while the trailing message breakpoint stays at five minutes —
	// the documented mixed-TTL shape. Off by default; see headttl.go for the measured reason,
	// which is that Bedrock grants the tier for the Claude 4.5 family and silently downgrades
	// it for the Opus 5 / Sonnet 5 models this service actually runs.
	//
	// NOTE for anyone reading the cold-cache logic: setting this makes bodyAsksExtendedTTL
	// true, so cacheTTL returns 1h and cacheIsCold becomes correspondingly permissive. That is
	// the right behaviour when the tier is granted and a deliberate over-estimate when it is
	// not (the safe direction — believing a cache is warm only forgoes an optimisation). It
	// cannot affect anything today because this is off, but it is the one way this field
	// touches shared behaviour.
	HeadTTL1h bool
	// OneHourFirst asks the host whether THIS request must carry the 1-hour tier on EVERY existing cache
	// breakpoint (tools, system and messages): 1-hour-always (from the first request) or 1-hour-on-wait (from the
	// first cold rebuild of a big prefix), so the main thread writes at 1 hour (#1261). It is
	// asked at the end of apply, once the thread and the session are known, with the model of the FINAL
	// body (the one the keeper keys its route state by) and whether the body declares tools. It adds no breakpoint and changes no other request. nil never relabels.
	OneHourFirst func(session, threadID, model string, toolsDeclared bool) bool
	// HeadTTLMinBytes is the size gate on HeadTTL1h, in bytes of the request body. 0 disables the
	// upgrade entirely rather than defaulting, so a host that forgets to resolve its
	// configuration asks for nothing instead of asking on every request.
	HeadTTLMinBytes int
	// PrefixAsk, when set, lets a component put a question to the request's own model with the
	// previous turn's SENT body as the cached prefix. See components.PrefixAsker. nil => a component
	// that wants one gets none and decides for itself; today's behaviour for every caller that does
	// not set it.
	PrefixAsk components.PrefixAsker
	// CanSweepAtPing, when set, tells a component whether the sweep can ask its question at a keep-alive
	// ping of the thread of the session this request belongs to. It is NOT "the keeper pings this
	// thread": the sweep's question is Anthropic only, so it is false for every OpenAI thread, which the
	// keeper does ping. See components.Ctx.CanSweepAtPing. nil => it cannot.
	CanSweepAtPing func(session, thread string) bool
	// EffortHostHandles is the host's opt-in to the effort markers. False, the default, means apply places
	// NO marker, so a host that does not know Trace.Effort can never send a marker without its beta and get a
	// 400 (not even with `effort_offer.enabled: true`). A host sets it only when it does all of this for a
	// request with Trace.Effort != nil: adds Trace.Effort.BetaHeader on every send of the body, resends
	// Trace.Effort.Without(body) once on a 400 or 422, and calls Trace.Effort.Settle when that resend is
	// accepted. lifecycle.Prepare places the markers itself for the proxy and does not set it. A host that
	// sets it AND runs Prepare gets one marker: Prepare finds the one apply placed.
	//
	// A host that runs lifecycle.Prepare must not set this. A host that sets it reads the Run from
	// Trace.Effort, never from Prepared.Effort: with both, Prepare places no marker, so Prepared.Effort
	// stays nil and the Run is only in Prepared.Trace.Effort.
	EffortHostHandles bool
	// NoEffortGuide keeps the effort guide block out of this request. A host sets it when the body is not
	// sent to a model but handed back to the caller (the /compact endpoint), so the block would stay in the
	// caller's context. False, the default, leaves the decision to the config and the client.
	NoEffortGuide bool
	// Tracker, when set, owns the per-session cached-prefix boundary. Supplying it also
	// removes the concurrent-turn race in the legacy read-then-deferred-write of prevLen.
	// nil => the legacy store-backed path, unchanged for library callers and /compact.
	Tracker *modes.Tracker
}

// optsClass classifies every field of Opts (#1796, split from #1616). Required means every host
// that wants the field's feature must set it; Check reports it unset with its effect. Optional
// means the documented fallback above applies; a host that leaves it zero gets exactly that, on
// purpose. opts_hostcheck_test.go fails when a field here has no entry, or an entry here names no
// field — so a new field cannot ship without the author deciding its class.
var optsClass = hostcheck.Registry{
	"Provider": {Kind: hostcheck.Required, Effect: "the wire format cannot be read; apply has no provider to parse the body against"},
	"Body":     {Kind: hostcheck.Required, Effect: "there is no request body to process"},
	"API": {Kind: hostcheck.Optional,
		Effect: "selects Chat Completions/Messages, the default wire shape"},
	"Session": {Kind: hostcheck.Optional,
		Effect: "falls back to a content hash of the system prompt and the first user message; two tenants running the same agent on the same repository collide without Tenant set"},
	"RequestID": {Kind: hostcheck.Optional,
		Effect: "each model call a component makes has no parent request id, so a call that ends after its request cannot be joined to it"},
	"ThreadOf": {Kind: hostcheck.Optional,
		Effect: "every request stays on the primary thread; no thread-aware splitting"},
	"Tenant": {Kind: hostcheck.Optional,
		Effect: "every session key is unnamespaced; fine for a single-tenant host, a cross-tenant collision risk for a multi-tenant one"},
	"Bypass": {Kind: hostcheck.Optional, Effect: "no request bypasses the pipeline by default"},
	"Client": {Kind: hostcheck.Optional,
		Effect: "every request gets the generic client fallback rules (agent/rules.go); Ctx.ClientCompaction falls back to the prompt match only, so a header-marked compaction is missed"},
	"Models": {Kind: hostcheck.Required, Effect: "the pipeline has no model spec to size or price against"},
	"Window": {Kind: hostcheck.Optional,
		Effect: "reads as unknown (0); a component deciding how full the context is gets no answer"},
	"WindowExact": {Kind: hostcheck.Optional,
		Effect: "the window reads as a guess; a component that needs an exact figure skips its optimization"},
	"CompactionPoint": {Kind: hostcheck.Optional,
		Effect: "C reads as unknown (0); components fall back to Window, which can overstate the baseline"},
	"CompactionPointSource": {Kind: hostcheck.Optional,
		Effect: "the source of CompactionPoint is not recorded for diagnostics"},
	"CompactionPointKind": {Kind: hostcheck.Optional, Effect: "the point reads as fractional, the zero Kind"},
	"CacheMode":           {Kind: hostcheck.Optional, Effect: "resolves to auto, the default"},
	"Now":                 {Kind: hostcheck.Optional, Effect: "uses time.Now()"},
	"SelfRates": {Kind: hostcheck.Optional,
		Effect: "a component pricing its own model's calls has no rate and falls back to its own estimate"},
	"RatesFor": {Kind: hostcheck.Optional,
		Effect: "a component that compacts with a different model cannot price that model's calls from the operator's rate card"},
	"Mode":      {Kind: hostcheck.Optional, Effect: "runs in ModeSync, today's default behavior"},
	"HeadTTL1h": {Kind: hostcheck.Optional, Effect: "the head breakpoints (tools, system) stay at the 5-minute tier"},
	"OneHourFirst": {Kind: hostcheck.Required,
		Effect: "main threads never relabel to the 1-hour tier (#1261); they keep writing at the 5-minute tier and go cold on every sweep"},
	"HeadTTLMinBytes": {Kind: hostcheck.Optional,
		Effect: "0 turns the 1-hour head-TTL upgrade off outright, rather than defaulting"},
	"PrefixAsk": {Kind: hostcheck.Optional,
		Effect: "no component gets a prefix question; cache_aware_summarizer and the sweep's question degrade on the affected wire format"},
	"CanSweepAtPing": {Kind: hostcheck.Required,
		Effect: "the sweep is never asked at a keep-alive ping; it answers from the regular request path only"},
	"EffortHostHandles": {Kind: hostcheck.Optional,
		Effect: "apply places no effort marker; a host that wants the beta marker must opt in explicitly"},
	"NoEffortGuide": {Kind: hostcheck.Optional, Effect: "the effort guide block stays in the body, the default"},
	"Tracker": {Kind: hostcheck.Required,
		Effect: "no cold detection; ColdCache never becomes true and the cold-only cuts (the sweep) never apply (#1611, #2277)"},
}

// OptsFieldClass returns the class of one apply.Opts field, by its Go name. A host input that
// feeds an Opts field (lifecycle.ModeInput) reads the class here instead of writing the same text
// again, so the two cannot drift. ok is false when Opts has no such field.
func OptsFieldClass(name string) (class hostcheck.Class, ok bool) {
	class, ok = optsClass[name]
	return class, ok
}

// Check returns every Required field of o that is currently unset, each with its effect
// (hostcheck.Check). A host calls it once, with its real wiring, and logs the result as a WARN
// (hostcheck.Warn) so a missing field is a log line instead of a feature that silently never
// fires (#1796).
func (o Opts) Check() []string {
	return hostcheck.Check(reflect.ValueOf(o), optsClass)
}

// Result is BodyOpts' output.
//
// The embedded Trace carries everything observational: the resolved Session, the
// pipeline's Run report (which observe mode reads as its ONLY output, since the body
// is thrown away), the cache-awareness facts, and each rewritten message's
// before/after text for the dashboard. It is embedded rather than duplicated so
// there is exactly one Session and one Run in the codebase — two copies of the same
// value is how one of them goes stale.
type Result struct {
	// Body is the body to forward. Always valid: on any trouble it is the input.
	Body []byte
	// Changed is false when Body is the untouched input.
	Changed bool
	Trace
}

// limitsOf is the request's window and C as Trace.Limits.
func limitsOf(o Opts) compactionpoint.Limits {
	return compactionpoint.LimitsOf(o.Window, o.WindowExact, o.CompactionPoint,
		compactionpoint.Source(o.CompactionPointSource), o.CompactionPointKind)
}

// nowMs is the request's wall clock in unix milliseconds.
func (o Opts) nowMs() int64 {
	if o.Now.IsZero() {
		return time.Now().UnixMilli()
	}
	return o.Now.UnixMilli()
}

// canSweepAtPingFor binds the host's check to one request's session and thread. nil in, nil
// out: a component then reads "cannot". A panic in the hook reads "cannot" as well (fail open: the
// thread keeps nothing extra and is pinged as before).
func canSweepAtPingFor(f func(session, thread string) bool, session, thread string) func() bool {
	if f == nil {
		return nil
	}
	return func() (ok bool) {
		defer func() {
			if recover() != nil {
				ok = false
			}
		}()
		return f(session, thread)
	}
}

// resolveThread runs ThreadOf once for the resolved session id. Fails open: a panic in the hook
// leaves the request on the primary thread, never fails it.
func (o Opts) resolveThread(tr *Trace, session string) {
	if o.ThreadOf == nil || tr.ThreadResolved {
		return
	}
	tr.ThreadResolved = true
	defer func() {
		if recover() != nil {
			tr.Thread = thread.Result{ID: thread.Primary, Source: thread.SourceSession}
		}
	}()
	tr.Thread = o.ThreadOf(session)
}
