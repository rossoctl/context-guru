// Package apply is the one place the pipeline meets a raw wire request, shared
// by every host adapter (the bifrost proxy and an in-process sidecar plugin). It
// extracts the messages array, runs the pipeline on it, and splices the result
// back into the original body — byte-lossless for every other field (headroom
// invariant I1). This is what makes "one implementation behind both
// integrations" concrete: hosts differ only in how they obtain the body,
// provider, and session id.
//
// Provider normalization. Components operate on OpenAI-shaped tool outputs
// (role=="tool" messages with string content). The Anthropic Messages API
// instead carries tool outputs as `tool_result` content blocks INSIDE user
// messages — a shape bifrost's ChatContentBlock cannot even represent (it drops
// the payload on unmarshal). So for Anthropic requests we expand each
// tool_result block into a synthetic role=tool message the existing components
// already know how to shrink, run the pipeline, then splice each rewritten
// tool output back into its exact source block via sjson. Everything the
// pipeline did not touch stays byte-identical.
package apply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/rossoctl/context-guru/compactionpoint"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/cgskills"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/internal/logging"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/modes"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/session"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// dumpToolOutputs logs each inbound tool output's token count + first line so we can
// analyze why components did or didn't fire on real agent traffic.
//
// This used to log at INFO behind its own CONTEXT_GURU_DEBUG env var. It is a
// per-tool-output diagnostic, which is the definition of DEBUG, and every caller is
// now gated on the level instead — CONTEXT_GURU_DEBUG=1 still works, it just means
// CG_LOG_LEVEL=debug (see internal/logging).
func dumpToolOutputs(lg *slog.Logger, norm []bschemas.ChatMessage) {
	tools := 0
	for _, m := range norm {
		if m.Role != bschemas.ChatMessageRoleTool {
			continue
		}
		tools++
		t := schema.MessageText(m)
		head := strings.TrimSpace(t)
		if i := strings.IndexByte(head, '\n'); i >= 0 {
			head = head[:i]
		}
		if len(head) > 160 {
			head = head[:160]
		}
		lg.Debug("cg.toolout", "tokens", schema.TextTokens(t), "lines", strings.Count(t, "\n")+1, "head", head)
	}
	lg.Debug("cg.toolouts", "tool_outputs", tools, "total_tool_tokens", schema.MessagesTokens(&bschemas.BifrostChatRequest{Input: norm}))
}

// logDecisions writes one DEBUG line per component saying what it DECIDED and on
// what numbers — which is the whole reason this exists. "acted: 0" is the one number
// a diagnosis cannot use: it cannot tell a component with nothing to do from one
// whose guard is misfiring. So each line carries the verdict, the token delta, and
// the gates that turned candidates away.
//
// The gate names and counts here are read straight off the SAME Report.Gates map the
// /stats gate histogram (components.<name>.gates) is summed from, so a log line and
// the metric can never disagree — they are one source.
//
// Gates are rendered as one `name=n name=n` STRING rather than one attr per gate on
// purpose: an attribute key is checked against the credential-name denylist, so a
// future gate called `no_auth` or `bad_token` would have its count silently replaced
// by «redacted». As a value it is scrubbed as content, where a short integer after
// `=` matches nothing.
func logDecisions(lg *slog.Logger, rr *components.RunReport) {
	for _, rep := range rr.Components {
		verdict := "acted"
		switch {
		case rep.Reverted:
			verdict = "reverted" // error, panic, or the never-worse guard
		case rep.Skipped:
			verdict = "declined" // ran, chose not to act
		case rep.Saved() == 0:
			verdict = "no_change"
		}
		attrs := []any{
			"component", rep.Component, "kind", rep.Kind, "verdict", verdict,
			"tokens_before", rep.TokensBefore, "tokens_after", rep.TokensAfter,
			"saved", rep.Saved(), "duration_ms", rep.DurationMs,
			"changed_msgs", len(rep.ChangedIdx),
		}
		// "stashed" only for an Offload that stashed: a Reformat's CacheKeys, and an
		// Irreversible Offload's, are dedup keys over content it did NOT stash (see
		// components.reformatKeys), and labelling those "stashed" would read as a
		// reversibility claim the run never makes.
		if rep.Kind == "offload" && !rep.Irreversible {
			attrs = append(attrs, "stashed", len(rep.CacheKeys))
		} else {
			attrs = append(attrs, "dedup_keys", len(rep.CacheKeys))
		}
		if len(rep.Gates) > 0 {
			attrs = append(attrs, "gates", formatGates(rep.Gates))
		}
		// EVENTS TOO, or splitting the histogram silently blinded this line.
		//
		// Everything a component recorded used to land in Gates, so one field carried it all. After
		// the split (#121) a component whose counters are all EVENTS logged no counter information
		// whatsoever — and the component most affected is the one that only records successes when it
		// works. Observed live: the turn that adjudicated twelve outputs, removed twelve and saved
		// 33,340 tokens logged `verdict=acted saved=33340` and not one counter, because all eleven
		// names it raised are events. That is the exact diagnosis this line exists to provide,
		// missing precisely when the component succeeded.
		//
		// Rendered as one `name=n name=n` STRING for the same reason gates are: an attribute key is
		// checked against the credential-name denylist, so a future event called `no_auth` would have
		// its count replaced by «redacted». As a value it is scrubbed as content, where a short
		// integer after `=` matches nothing.
		if len(rep.Events) > 0 {
			attrs = append(attrs, "events", formatGates(rep.Events))
		}
		if rep.Irreversible {
			attrs = append(attrs, "irreversible", true)
		}
		if rep.Err != nil {
			attrs = append(attrs, "err", rep.Err)
		}
		lg.Debug("cg.component", attrs...)
	}
	lg.Debug("cg.run", "components", len(rr.Components), "tokens_before", rr.TokensBefore,
		"tokens_after", rr.TokensAfter, "saved", rr.Saved(), "duration_ms", rr.DurationMs)
}

// formatGates renders a gate histogram as `name=n name=n`, sorted so two runs of the
// same traffic produce comparable lines.
func formatGates(g map[string]int) string {
	var b strings.Builder
	for i, name := range slices.Sorted(maps.Keys(g)) {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(g[name]))
	}
	return b.String()
}

// slotKind is how a normalized message maps back to the raw body.
type slotKind int

const (
	// wholeMessage: norm message i corresponds 1:1 to messages.<msgIdx>; a change
	// re-marshals the whole message (guarded by lossless round-trip).
	wholeMessage slotKind = iota
	// anthropicToolText: norm message is a synthetic role=tool extracted from an
	// Anthropic tool_result block; a change rewrites only that block's `content`
	// string field, which is byte-lossless for the rest of the message.
	anthropicToolText
	// anthropicSiblingText: norm message is a synthetic role=user message holding a
	// top-level TEXT block that shares an Anthropic user message with a tool_result —
	// mid-turn text the user typed while a tool ran, a system reminder, a task or
	// teammate notification (#457). It exists so components that read the normalized
	// view (summarizers, the stale-prefix guard, wake-cause) see this text instead of
	// losing it to the "body carries the rest verbatim" shortcut below.
	//
	// Read-only: unlike anthropicToolText, there is no single field a change could
	// splice into — several of these can share one message alongside tool_result
	// blocks, and the combination has no byte-lossless partial-write shape. A
	// component that changes one has that change silently discarded rather than
	// risking a corrupt body; see the write-back switch below and rebuildCountChanged.
	anthropicSiblingText
)

// slot records how one normalized message writes back to the raw body.
type slot struct {
	kind    slotKind
	path    string // sjson path: "messages.<i>" (whole) or "messages.<i>.content.<b>.content" (tool text)
	pre     []byte // canonical marshal of the original (normalized) message
	preText string // anthropicToolText: original tool-output text (change detection)
	// tail is the run of trailing <system-reminder> blocks split off an anthropicToolText
	// output before the components saw it (#556). preText still holds the WHOLE original, and
	// writeTail rebuilds it, so preText == writeTail(text) means unchanged. The separator
	// between the output and the run stays in the body (#752); writeTail puts it back before
	// the tail when a component rewrote the body.
	tail string
	// raw is the BODY message's original bytes — for a tool-text slot, the whole user
	// message the tool_result block lives in, so several slots can share one raw.
	//
	// Two readers. The lossless check (jsonEqual: two unmarshals into `any` plus a
	// DeepEqual) only matters for a message a component actually CHANGED — a handful per
	// request — so it is computed on demand rather than for all ~70 messages up front,
	// where it cost ~12% of the rewrite path. And the writeback edits these bytes rather
	// than the whole body, so it needs no second parse to find them.
	raw string
}

// lossless reports whether bifrost round-trips this message without dropping fields,
// i.e. whether our re-marshal is safe to splice over the original bytes.
func (s slot) lossless() bool { return jsonEqual([]byte(s.raw), s.pre) }

// Trace is the per-request record of what BodyFull actually did: the resolved
// session, the pipeline's own run report (per-component accounting), the
// before/after text of every rewritten message, and the cache-awareness facts
// that decided which messages were even eligible. It is the dashboard's capture
// input — the same material CONTEXT_GURU_DUMP writes to a file, handed to a
// caller instead. Purely observational: nothing on it affects the rewrite.
type Trace struct {
	Session string
	// Limits is the window and C (the compaction point) this request ran with, as the library
	// resolved them. A host passes Limits.ForAccountant() to the accountant as RequestMeta.Window
	// and RequestMeta.CompactionPoint, and adds no rule of its own.
	Limits compactionpoint.Limits
	// TouchAlias is the key of the cold decision's liveness clock (cg:seen:<alias>), derived from the
	// transcript as it arrived, before the host changes it. A host that records a keep-alive passes
	// it on, and the ping touches this key through RecordCacheTouchAlias. Re-deriving it from the
	// body that goes upstream gives another key when the host edits the head (tool deferral).
	// "" when apply derived none.
	TouchAlias string
	// TouchAtMs is the time this request wrote under TouchAlias (the cold clock, before the forward). The host
	// hands it back to ConfirmRealTouch, so a confirm ends only the carry its OWN request wrote. 0 when this
	// request wrote no clock (a bypassed one).
	TouchAtMs int64
	// TouchSeq numbers that write (the carry it makes holds it). The host hands it back with TouchAtMs.
	TouchSeq int64
	// Thread is the request's thread, from Opts.ThreadOf; ThreadResolved says ThreadOf ran.
	Thread         thread.Result
	ThreadResolved bool
	Bypassed       bool
	// BypassCount, set only on a bypassed request, returns the token figures the pipeline would
	// have reported for it: the message tokens before (and, nothing having run, after) and
	// AttemptedTokens. It tokenizes the whole transcript, so it must never be called on the
	// request path; the dashboard's count worker calls it.
	BypassCount  func() (before, attempted int)
	CacheAware   bool
	MaxCachedIdx int
	// ColdCache is apply's own verdict that this session's prompt-cache entry is certainly gone
	// (components.Ctx.ColdCache, computed by IsCold over the idle clock and the entry's
	// lifetime). It is meaningful only when ColdCacheKnown is true; see that field, and
	// HostCachePhase for a host's single-string projection of the pair (#1912).
	ColdCache bool
	// ColdCacheKnown says ColdCache above is a real verdict, not just its zero value. It is false
	// — "cannot tell" — when: the request is not cache-aware, or was bypassed, so the cold check
	// never ran; the provider's lifetime is only a guaranteed minimum (OpenAI), which can prove
	// warmth but never coldness; or there is no previous touch on record (a new session, one the
	// tracker evicted, or the first turn after a proxy restart).
	ColdCacheKnown bool
	// Messages is the normalized message count this request carried.
	Messages int
	// AttemptedTokens is the token count of the messages age/supersession
	// offloaders were ALLOWED to touch (the uncached tail when cache-aware, the
	// whole request otherwise). It is the honest denominator for
	// "saved / attempted-to-compress"; TokensBefore−AttemptedTokens is the
	// compaction our own cache-safety mechanism deliberately gave up.
	AttemptedTokens int
	// FrozenTokens is TokensBefore−AttemptedTokens: the cost of cache safety.
	FrozenTokens int
	// Breakpoints is where this request's prompt-cache breakpoints sat ON ARRIVAL,
	// split by location. Observational, and free: the pipeline already counts them to
	// respect the provider's cap of four.
	Breakpoints Breakpoints
	// CacheTTL is the prompt-cache lifetime tier this request asked for: "ephemeral_5m",
	// "ephemeral_1h", or "" when the body carried no cache_control at all. See ttlTier.
	CacheTTL string
	// FilteredDeclTokens is what the declaration filter stopped carrying on this request:
	// the token weight of the `tools` elements it removed under the account's opt-in list.
	// 0 when nothing was configured, nothing matched, or the prose gate refused.
	//
	// It is the ONLY honest numerator for this feature's saving, and it is written from the
	// filter itself rather than derived from the inventory: the inventory records what the
	// CLIENT declared (it reads the pristine body), so a figure computed from it would keep
	// reporting a saving for a request the filter had declined to touch.
	FilteredDeclTokens int
	// FilteredDeclBytes is the bytes the filter took out of the body: the same removal in the unit the accountant's
	// request ratio converts (#1533). A count. 0 when nothing went.
	FilteredDeclBytes int
	// FilteredDecls is how many declarations went, for the component's own report.
	FilteredDecls int
	// CGSkills is what Context Guru's own skills (package cgskills) add to this request: sizes of their
	// listing lines and of the bodies the model loaded, plus the model id. Counts and sizes only. The
	// removal of their lines in a preset below ultrahigh is counted in CGSkills.Removed and is NOT in
	// FilteredDecls or FilteredDeclTokens, because it is no saving. The zero value says the request
	// carries none, or the wire is not the chat wire.
	CGSkills cgskills.Row
	// EffortGuide is what the effort guide block (effortoffer.Guide) adds to this request: its
	// bytes, for the host that prices the request, and the model id. Sizes only. The zero value says
	// the request got no block. The block is no saving and no operation reports it; the client body
	// the accountant reads gets the same block (AccountantClient), so the two bodies tie.
	EffortGuide effortoffer.GuideRow
	// Effort is what the host does for a request that carries effort markers (effortoffer.Run), or nil
	// when it carries none. apply sets it only when it placed the markers itself, which it does only for a
	// host that opted in (Opts.EffortHostHandles). The host adds Effort.BetaHeader to the upstream request, resends Effort.Without(body)
	// on a 400 or 422, and prices Effort.Without(body); see effortoffer.Run.
	Effort *effortoffer.Run
	// HeadTTL1h says this request asked for the provider's ONE-HOUR cache tier on its head
	// breakpoints (`tools`, `system`) while leaving the trailing message breakpoint at five
	// minutes. False on every request unless the account opted in.
	HeadTTL1h bool
	// HeadTTLTokens is the size of the prefix that 1h entry covers — the numerator of the
	// head share f, on which the whole mixed-TTL economics is linear. Measured rather than
	// assumed, because f was the one input R4's simulation could not read off the database
	// and had to parameterise.
	HeadTTLTokens int
	// Restored is how many expanded originals this request restored as their own message at a
	// fixed anchor (`expand.fixed_restore`, #407), and RestoredTokens what those copies added on
	// the wire. The pipeline's own token counts do not include them: the copies are inserted after
	// it runs, so that no component can ever compact one.
	Restored, RestoredTokens int
	// Run is the pipeline's aggregate report (nil when the pipeline never ran).
	Run *components.RunReport
	// Ops are the rewrite operations of this request for the savings computation, in pipeline
	// order, with wire positions. OpsDropped counts changes that could not be placed.
	Ops        []accountant.Operation
	OpsDropped int
	// Declined says a component changed the message count, the rebuild of the shortened messages
	// failed, and the proxy forwards the ORIGINAL body. The run report still shows what the
	// components did, but none of it reached the provider, so no saving may be booked (#1179).
	Declined bool
	// Panicked says BodyOpts' own top-level recover fired: something panicked anywhere on the
	// rewrite path outside a component (normalize, the sjson splice, rebuildCountChanged, a
	// marshal), and the ORIGINAL body was forwarded unchanged (the fail-open backstop above
	// Opts, "forward the original body unchanged"). Unlike Declined, the run report is empty
	// too: the panic can land before the pipeline ever produced one. A caller building cg.applied
	// (accountant/events §6.9.1) must treat Panicked the same as Bypassed/Declined — the
	// forwarded body is never the compacted one on this path — and cg.fallback_reason "panic" is
	// this flag's one and only source.
	Panicked bool
	// Changes lists each rewritten message's before/after text (clipped).
	Changes []Change
}

// Body runs the pipeline with no LLM clients available (deterministic components
// only). See BodyWithModel to supply model clients for LLM-based components.
func Body(ctx context.Context, pipe *components.Pipeline, st store.Store, provider bschemas.ModelProvider, body []byte, explicitSession string, bypass bool) ([]byte, bool) {
	return BodyWithModel(ctx, pipe, st, provider, body, explicitSession, bypass, components.ModelSpec{})
}

// BodyWithModel runs the pipeline over the request body's messages and returns
// the rewritten body. changed=false means "forward the original unchanged" (no
// messages array, unparseable, or a re-serialization problem) — always fail
// open. explicitSession is the host-supplied session id ("" -> content hash).
// models carries the LLM clients that NeedsModel components may call.
func BodyWithModel(ctx context.Context, pipe *components.Pipeline, st store.Store, provider bschemas.ModelProvider, body []byte, explicitSession string, bypass bool, models components.ModelSpec) ([]byte, bool) {
	return BodyWithModelWindow(ctx, pipe, st, provider, body, explicitSession, bypass, models, 0)
}

// BodyWithModelWindow is BodyWithModel plus the model's resolved context window
// (max input tokens, 0 = unknown) so fraction-based Trigger thresholds can scale
// with the model. Hosts that resolve the window (the proxy, via internal/modelinfo)
// call this; window=0 reproduces the pre-D3 behavior exactly.
func BodyWithModelWindow(ctx context.Context, pipe *components.Pipeline, st store.Store, provider bschemas.ModelProvider, body []byte, explicitSession string, bypass bool, models components.ModelSpec, window int) ([]byte, bool) {
	return BodyFull(ctx, pipe, st, provider, body, explicitSession, bypass, models, window, "auto")
}

// BodyFull is BodyWithModelWindow plus the cache mode ("auto"|"on"|"off",
// default "auto") controlling cache-aware compaction. "auto" turns on
// cache-awareness when the backend is a prompt-caching provider or the request
// already carries cache_control breakpoints; "on" forces it; "off" restores the
// legacy compact-everything behavior (correct for confirmed non-caching backends).
func BodyFull(ctx context.Context, pipe *components.Pipeline, st store.Store, provider bschemas.ModelProvider, body []byte, explicitSession string, bypass bool, models components.ModelSpec, window int, cacheMode string) ([]byte, bool) {
	r := BodyOpts(ctx, pipe, st, Opts{
		Provider: provider, Body: body, Session: explicitSession, Bypass: bypass,
		Models: models, Window: window, CacheMode: cacheMode,
	})
	return r.Body, r.Changed
}

// ExplicitSession resolves the explicit session id for one request: the header wins,
// then the metadata fields, then the host ids, then "" (Scoped's derived-hash fallback).
// The rule lives in session.Explicit; this only reads the fields off the raw body.
// The proxy's Bob route calls it with the X-Task-Id header as a host id. It passes the
// result back as Opts.Session.
//
// gjson scans, so this costs no second unmarshal of the body on the request path. A
// `metadata` that is absent, null, a scalar or an array yields a non-existent result, and a
// value that is not gjson.String is skipped, so both fall back to the derived hash.
//
// `metadata` is fetched ONCE and the fields read off it, rather than a full-body query per
// field: on a real 600 KB request `metadata` sits behind `messages`, so each query walked
// the whole transcript to reach it.
func ExplicitSession(header string, body []byte, host ...string) string {
	md := gjson.GetBytes(body, "metadata")
	return session.Explicit(header, func(k string) (string, bool) {
		r := md.Get(k)
		return r.Str, r.Type == gjson.String
	}, host...)
}

// SessionHeader is the header a client or its plugin names the session with. It wins over every other id.
const SessionHeader = "x-context-guru-session"

// BypassHeader is the header a client sends to skip the pipeline for one request.
const BypassHeader = "x-context-guru-bypass"

// Bypassed says whether the request headers ask for a bypass. The value "true" (any case) and the
// value "1" both mean yes. Every other value, and a missing header, mean no. Every host calls this
// one function, so every host reads the header the same way.
func Bypassed(h http.Header) bool {
	v := strings.TrimSpace(h.Get(BypassHeader))
	return v == "1" || strings.EqualFold(v, "true")
}

// ExplicitSessionFor is the explicit session id for one request, for a host that has the request headers.
// The order is fixed here, so every host gets the same answer:
//
//  1. the SessionHeader header;
//  2. the body's own ids (session.Explicit), when the header is empty;
//  3. the id of the agent that owns the route (route.SessionID(h), for example Bob's X-Task-Id);
//  4. the client's own id from its headers (cl.SessionID: Codex session-id, OpenCode x-opencode-session-id).
//
// 3 and 4 come after every other id. A route with no agent id and a client with no id give the header
// unchanged. cl is agent.Identify(h), computed once per request by the host.
//
// route may be nil (a host that has no route agent). A panic in route.SessionID gives no id for it:
// the request keeps the session it has without one (fail open). In Cortex there is no route agent:
// pass nil, and pass the host's own session id (pctx.SessionID) as the header value when it is set.
func ExplicitSessionFor(h http.Header, route agent.Agent, cl agent.Client, body []byte) string {
	sess := h.Get(SessionHeader)
	id := routeSessionID(h, route)
	if id == "" {
		id = cl.SessionID
	}
	if id == "" {
		return sess
	}
	return ExplicitSession(sess, body, id)
}

// routeSessionID is route.SessionID(h), fail open.
func routeSessionID(h http.Header, route agent.Agent) (id string) {
	if route == nil {
		return ""
	}
	defer func() {
		if rec := recover(); rec != nil {
			// The panic's type only: its message could hold a header value.
			slog.Error("context-guru: recovered from panic in the agent's session id; using none",
				"agent", fmt.Sprintf("%T", route), "panic", fmt.Sprintf("%T", rec))
			id = ""
		}
	}()
	return route.SessionID(h)
}

// BodyOpts is the full entry point: everything BodyFull takes plus the operating mode
// (#31), the per-session boundary tracker, and the observational Trace the dashboard's
// capture path reads. Hosts that support modes call this; BodyFull is the positional
// shim every other caller keeps using.
//
// The rewrite is byte-identical whether or not anyone reads the trace: every trace
// field is filled from a value the rewrite already computed, and nothing branches on it.
func BodyOpts(ctx context.Context, pipe *components.Pipeline, st store.Store, o Opts) (res Result) {
	body, provider, bypass := o.Body, o.Provider, o.Bypass
	// The transcript exactly as the host passed it, before the envelope rewrites: fixed-restore
	// anchors are fingerprinted against these bytes on the turn that records them.
	client := o.Body
	tr := &res.Trace
	tr.Limits = limitsOf(o)
	tr.Bypassed = bypass
	// Top-level fail-open backstop: the per-component recover in pipeline.runOne only
	// covers component code. A panic anywhere else on the rewrite path (normalize, the
	// sjson splice, rebuildCountChanged, a marshal) must NOT 500 the client — forward
	// the original body unchanged. This makes CLAUDE.md's fail-open invariant hold for
	// the whole entry point, not just inside components.
	defer func() {
		if r := recover(); r != nil {
			// From(ctx), not the default logger: a panic is the line you most want attributed
			// to a tenant, and this runs before the session-bearing logger below exists.
			logging.From(ctx).Error("context-guru: recovered from panic in BodyOpts; "+
				"forwarding original request", "panic", r)
			res = Result{Body: body, Trace: Trace{Limits: limitsOf(o), Bypassed: bypass, Panicked: true}}
		}
	}()
	if schema.IsResponses(schema.WireFor(string(o.Provider), o.API)) {
		return bodyResponsesOpts(ctx, pipe, st, o)
	}
	mode := o.Mode
	if mode == "" {
		mode = components.ModeSync
	}
	// Every line from here on carries the mode — the per-component decisions, the run
	// summary, whatever a component logs, and the panic recovery above (its closure reads
	// this same ctx variable, so the reassignment reaches it). One stamp on the logger
	// rather than an attr per call site: an observe-mode run is a PROJECTION of what
	// enforcing WOULD have saved, and a panel summing `saved` across the two without a way
	// to tell them apart is exactly the confusion the potential_* namespace exists to
	// prevent, reproduced in the logs. cg.cache_boundary used to pass mode as an attr of
	// its own; it does not any more, because that would now render the key twice.
	ctx = logging.With(ctx, logging.From(ctx).With("mode", string(mode)))
	// The effort markers (package effortoffer), on the FINAL body of every return below. This defer is
	// registered before the 1-hour relabel and the tail mark, so it runs after both: the marker goes in
	// last, as it did when lifecycle.Prepare placed it, and every operation above reports positions in the
	// body without it. Only when the host opted in (Opts.EffortHostHandles: it adds the beta and resends
	// without the marker on a refusal), in an enforcing mode and not on a bypassed request. A host that did
	// not opt in gets no marker: it would send one without the beta.
	if mode != components.ModeObserve && !bypass && o.EffortHostHandles && pipe.EffortOffer() {
		defer func() {
			if res.Body == nil || res.Trace.Session == "" {
				return
			}
			th := res.Trace.Thread.ID
			if !res.Trace.ThreadResolved || th == "" {
				th = thread.Primary
			}
			if out, run := effortoffer.Place(schema.WireFor(string(provider), o.API), o.Client, st, thread.Key(res.Trace.Session, th), res.Body); run != nil {
				res.Body, res.Changed, res.Trace.Effort = out, true, run
			}
		}()
	}
	// The 1-hour-first relabel (#1261), on the FINAL body of every return below, after the tail mark has run
	// (this defer is registered BEFORE the tail-mark one, so it runs AFTER it): it relabels every breakpoint, the
	// tail mark included, whatever value markTail gave it. Here and not
	// beside the head relabel because it needs the thread and the session, known only once the session id is,
	// and because it edits messages, whose byte offsets the pipeline's writeback has used by then. Not in
	// observe mode, not on a bypassed request. The message changes are reported as headttl operations, so the
	// accountant books the premium and the rescue; tools and system are found by the proxy's envelope diff.
	var oneHourSession string
	if mode != components.ModeObserve && !bypass && o.OneHourFirst != nil && explicitBreakpointProvider(provider) {
		defer func() {
			// A host that resolves threads but never reached the resolution (an early return) does not
			// know the thread: ask for nothing.
			if o.ThreadOf != nil && !res.Trace.ThreadResolved {
				return
			}
			cur := res.Body
			if cur == nil {
				cur = o.Body
			}
			if !o.OneHourFirst(oneHourSession, res.Trace.Thread.ID, gjson.GetBytes(cur, "model").String(), gjson.GetBytes(cur, "tools.0").Exists()) {
				return
			}
			out, ok := RelabelAllTTL1h(cur, provider)
			if !ok {
				return
			}
			res.Trace.HeadTTL1h = true // the request asks 1 hour
			// The request asks the 1-hour tier for the WHOLE thread, so the next request's cold test must count the
			// 1-hour lifetime from it. The mark is pending until the host confirms the request (#1654).
			markOneHourPending(st, res.Trace.TouchAlias, res.Trace.TouchAtMs, res.Trace.TouchSeq)
			if bytes.Equal(out, cur) {
				return
			}
			res.Trace.Ops = append(res.Trace.Ops, relabelOps(cur, out)...)
			res.Body, res.Changed = out, true
		}()
	}
	// The tail breakpoint (#795), on the FINAL body of every return below: it must count every
	// breakpoint the other edits placed (cacheinject, the splice anchor) against the cap of 4.
	// Deferred after the recover above, so it runs first and the recover still catches a panic in it.
	// Not in observe mode, whose body is never sent, and not on a bypassed request, which promises
	// a byte-identical forward.
	if mode != components.ModeObserve && !bypass && pipe.TailBreakpoint() && explicitBreakpointProvider(provider) {
		defer func() {
			if res.Body == nil {
				return
			}
			if out, ok := markTail(res.Body); ok {
				// The mark makes the last message longer (a string content becomes one block, and
				// the block carries the mark). No pipeline component reports that, so the sum check
				// would fail on the messages section. Report it here, as the last operation. Also when
				// the pipeline's own operations were dropped: the mark is on the wire either way, and
				// without its operation the sum check fails by the mark's bytes (accountant#70, case C).
				// Where a dropped change did reach the wire (a wireSizes give-up, or restore copies
				// whose operations cannot be placed), the report is incomplete with or without the mark;
				// OpsDropped says so, and the sum check still fails by the dropped changes' bytes.
				if op, ok := tailOp(res.Body, out); ok {
					res.Trace.Ops = append(res.Trace.Ops, op)
				}
				res.Body, res.Changed = out, true
			}
		}()
	}
	models := o.Models
	// Tool-schema annotation strip: a top-level field the pipeline never sees (it
	// operates on `messages`). Done FIRST, before any byte offset into the body is
	// taken, because `tools` may be serialized either side of `messages` and a rewrite
	// after the fact would move every offset the writeback relies on.
	// See components/reformat/toolschema.go for the mechanism and the break-even.
	// Declaration filter: drop the tool/MCP declarations this account explicitly opted to
	// stop carrying. Here for the same two reasons as the strip above — `tools` is a
	// top-level field the pipeline never sees, and any rewrite of it must happen before a
	// byte offset into the body is taken — and it is the biggest measured lever in the
	// envelope (82.7% of a session's declared tokens are never invoked). Deterministic,
	// unconditional while configured, and never touching a name the account did not list:
	// see toolfilter.go for the prose gate and the determinism argument.
	// The skills half is the same component's other mechanism: a skill is a line of prose in a
	// transcript message rather than an element of `tools`, so it needs its own rewrite. Both run
	// here, from the one configured list, and both report into the same two counters — the
	// component's ledger says "declarations no longer sent", and a reader does not care which of
	// the two shapes each one had.
	body, toolSchema, filteredTokens, filteredDecls, filteredBytes, cgRemoved, skillOps := transformEnvelope(body, pipe, bypass, chatEnvelopeAdapter{})
	if len(skillOps) > 0 {
		// The user's skill removal ran before the pipeline, so its operation comes first (#1732). Deferred
		// after the tail mark's, so it runs before it. The 1-hour relabel defer (above) is registered before both,
		// so it runs after both and its operations come last. Order: skill, pipeline, tail, relabel.
		defer func() {
			res.Trace.Ops = append(append([]accountant.Operation(nil), skillOps...), res.Trace.Ops...)
		}()
	}
	// What Context Guru's own skills add to this request, for the host that prices it. Read-only: counts and
	// sizes. See cgskills.Row.
	tr.CGSkills = measureCGSkills(body, pipe, o.Client, chatEnvelopeAdapter{}, cgRemoved)
	// The effort guide (effortoffer.Guide): one block at the end of `system`, for a main-session request,
	// when the effort experiment is on. Top-level `system`, so it lands here, before any byte offset into
	// the body is taken. The same bytes on every request of the session. The step reads the request's shape
	// and the client only (effortoffer.AddGuide). Not in observe mode (the body is never sent) and not on a
	// bypassed request (it promises a byte-identical forward).
	if !bypass && mode != components.ModeObserve && !o.NoEffortGuide && pipe.EffortGuide() {
		body, tr.EffortGuide = effortoffer.AddGuide(schema.WireFor(string(provider), o.API), o.Client, body)
	}
	envChanged := toolSchema || filteredDecls > 0 || cgRemoved > 0 || tr.EffortGuide.Present()

	// Mixed TTL: ask for the one-hour tier on the head's existing breakpoints. Here for the
	// third time for the same reason as the two rewrites above — it edits `tools` and
	// `system`, top-level fields the pipeline never sees, and it must land before any byte
	// offset into the body is taken. It adds no breakpoint, so it cannot breach the
	// provider's cap of four. See headttl.go; off unless the host asks.
	headTTL1h, headTTLTokens := false, 0
	if !bypass && o.HeadTTL1h && o.HeadTTLMinBytes > 0 {
		body, headTTL1h, headTTLTokens = upgradeHeadTTL(body, provider, o.HeadTTLMinBytes)
	}
	tr.HeadTTL1h, tr.HeadTTLTokens = headTTL1h, headTTLTokens

	msgsRaw := messagesArray(body)
	if !msgsRaw.Exists() {
		// Assign rather than return a fresh Result: res already carries the trace fields
		// set above, and a bypassed request that also lacks a messages array must still
		// report itself as bypassed rather than as "no messages".
		res.Body, res.Changed = body, envChanged || headTTL1h
		tr.FilteredDeclTokens, tr.FilteredDecls, tr.FilteredDeclBytes = filteredTokens, filteredDecls, filteredBytes
		return res
	}

	// Parsed ONCE and shared: normalize, the count-changed rebuild and the writeback
	// splice all want the same array, and each Array() call re-walks the whole request.
	msgs := msgsRaw.Array()
	norm, slots := normalize(provider, msgs)
	if len(norm) == 0 {
		res.Body, res.Changed = body, envChanged || headTTL1h // keep the envelope rewrites even with nothing to compact
		tr.FilteredDeclTokens, tr.FilteredDecls, tr.FilteredDeclBytes = filteredTokens, filteredDecls, filteredBytes
		return res
	}

	chat := &bschemas.BifrostChatRequest{Provider: provider, Input: norm}
	// Via the same function the response path reaches through SessionIDFor, so observe mode's
	// billed-input record and this pipeline's checkpoints cannot key on different ids.
	sessionID := sessionIDFrom(o.Tenant, o.Session, body, norm)
	oneHourSession = sessionID
	// The cold decision's clock key, derived ONCE from the transcript as it ARRIVED. It is also
	// handed to the host on the Trace, so a keep-alive ping touches the key this request reads
	// even when the host changes the head before sending (tool deferral, #902). With no explicit
	// session id it IS the session id, so the head is not hashed twice.
	alias := sessionID
	if ExplicitSession(o.Session, body) != "" {
		sys, firstUser := schema.SessionHead(norm)
		alias = session.Scoped(o.Tenant, "", sys, firstUser)
	}
	tr.TouchAlias = alias
	loadSessionState(st, sessionID)
	o.resolveThread(tr, sessionID)
	var restore restorePlan
	if !bypass {
		restore = planRestore(pipe, st, sessionID, string(provider), client,
			messagesArray(client).Array())
	}
	cacheAware := resolveCacheAware(o.CacheMode, provider, body)
	nowMs := o.nowMs()
	coldCache := false
	// coldKnown says coldCache above is a real verdict, not just its false zero value. It
	// becomes true only where the cold check below actually runs AND had a previous touch to
	// measure from (prevAt > 0): never on a bypassed or non-cache-aware request, never on a
	// provider whose lifetime is only a guaranteed minimum (OpenAI; lifetimeKind stays
	// CacheLifetimeMinimum there, so the block below never runs), and never on a new session,
	// an evicted one, or the first turn after a restart (prevAt == 0). See Trace.ColdCacheKnown.
	coldKnown := false
	// -1, not 0: unknown and "zero idle" are different facts, and the compaction gate PERMITS the
	// first while it must refuse the second. See components.Ctx.IdleMs.
	idleMs := int64(-1)
	// ttlMs is either a known expiry or a documented minimum guarantee. The
	// provenance flag prevents a minimum from becoming a false cold verdict.
	// Zero means the lifetime is unknown.
	ttlMs := int64(0)
	ttlMinimum := false
	maxCachedIdx := -1
	// The record that sets the boundary and the idle clock is the THREAD's, not the session's:
	// each thread has its own provider cache (#423, #426). Keyed by session alone, a subagent's
	// requests kept an idle main thread reading warm, and a subagent's message count became the
	// main thread's boundary, so a component could rewrite messages the main thread had cached
	// (#484). The primary thread keys by the bare session, so single-thread traffic is unchanged.
	turnKey := thread.Key(sessionID, tr.Thread.ID)
	// parentKey is set on the FIRST request of a thread that continues another thread's prefix
	// (a side request or a fork). The provider already holds that prefix, so the new thread reads
	// the parent's boundary and clock instead of starting at -1. See modes.Tracker.TurnFrom.
	threadParent, threadInherits := tr.Thread.InheritsFrom()
	parentKey := inheritKey(sessionID, threadParent, threadInherits)
	if cacheAware && !bypass {
		// Messages present on the previous turn of this session are already committed
		// to the provider cache; only the new tail is being cache-written this turn.
		// Restrict supersession/age offloaders to that tail so they never mutate the
		// cached prefix. Growth-based (dialect-agnostic; needs no cache_control mapping).
		//
		// With a Tracker the boundary is read and this turn's recorded in ONE locked call.
		// The legacy path below read it from the store and wrote it back in a `defer`, so
		// two concurrent turns of one session raced on it — see the modes package comment.
		// Callers without a tracker (library users, /compact) keep the legacy path: same
		// numbers, same race, no behavior change for them.
		//
		// Both paths route the boundary through modes.Boundary, so a compaction (the
		// transcript SHRANK under a now-stable session id) restarts the prefix instead of
		// declaring the whole new, shorter transcript already-cached and freezing the rest
		// of the session. The store path needed it too: putLen writes len(norm)
		// unconditionally, so it self-healed on the FOLLOWING turn but still froze the
		// post-compaction one.
		if o.Tracker != nil {
			var prevAt int64
			// Read ONCE, used twice: the restart grace the boundary consults and the cold
			// decision below are one fact — this request's cache lifetime — and must not be
			// derived twice (see ttlTier for the last time two readers disagreed).
			model := gjson.GetBytes(body, "model").String()
			ttl, lifetimeKind := CacheLifetime(provider, model, body)
			ttlMinimum = lifetimeKind == CacheLifetimeMinimum
			// The alias session id: the same conversation reaches us under it when the explicit
			// session header comes and goes (see the clock note below). The restart grace asks
			// the lookup for the thread's keys under BOTH ids, because a refresh under either
			// one kept the provider's single entry warm (#766).
			//
			// Two alias values, two jobs. graceAlias is the id a HEADERLESS turn of this body
			// runs under — the metadata session id when the body carries one, else the content
			// hash — and it is the ONE rule the record side also derives (graceAliasID), so
			// the keys the grace asks for and the keys the recorder warms cannot drift apart.
			// The Bob IDE's X-Task-Id header is an explicit id, like the session header. So the
			// grace alias of a Bob IDE session is the content hash.
			// alias (above) is always the bare content hash. It keys the cold decision's own
			// clocks (aliasSeenState, sessionTTL, RecordCacheTouch).
			graceAlias := graceAliasID(o.Tenant, body, norm)
			graceAliasKey := thread.Key(graceAlias, tr.Thread.ID)
			graceAliasParentKey := inheritKey(graceAlias, threadParent, threadInherits)
			maxCachedIdx, prevAt = o.Tracker.TurnFrom(turnKey, parentKey, graceAliasKey, graceAliasParentKey,
				len(norm), nowMs, restartGrace(provider, ttl, lifetimeKind))
			maxCachedIdx--
			// The idle clock is per SESSION ID; the provider's prompt cache is keyed on
			// CONTENT. When those disagree the clock can go stale while the provider's entry
			// stays warm, and a stale-but-plausible prevAt is the one shape that reads COLD
			// wrongly — which is the expensive direction (a rewritten live prefix costs a
			// cache-write of the whole suffix at 1.25x fresh).
			//
			// It disagrees whenever one conversation reaches us under two ids: an explicit
			// header present on some turns and absent on others resolves to the header on
			// one turn and to sha256(system+firstUser) on the next (session.Scoped), so
			// turns under id B keep the provider entry warm while id A's clock ages. Three
			// of thirteen production tenants send both id shapes.
			//
			// So the alias's clock counts too, and we take the LATER of the two. Conservative
			// by construction: a later touch can only make us read WARM.
			//
			// Consulted on EVERY turn, header-bearing or not. Skipping the turns where the
			// alias IS the session id closed only half the path, and the half it left open is
			// the same −$708 mechanism mirrored: the header-bearing turns keep the provider's
			// content-keyed entry warm and write the alias clock, and the header-LESS turn —
			// whose own tracker id no other turn touches — then read COLD with a fresh
			// timestamp sitting unread in the store. Four turns, header present on 2 and 3:
			// ColdCache came out [false false false TRUE] with the entry 60 s old.
			//
			// Reading a key we also write is safe: aliasSeenState reads BEFORE it writes and runs
			// once per request, so the value is the previous turn's, never this one's.
			// #770: the alias session's own clocks (cg:seen:, cg:ttl:) may be on disk only,
			// so load them before aliasSeenState reads. alias and sessionID are declared above,
			// beside the grace keys — the merge keeps #770's call on the bare-hash alias.
			if alias != sessionID {
				loadSessionState(st, alias)
			}
			seen, seq := aliasSeenWrite(st, alias, nowMs)
			if seq > 0 { // seq is 0 when the request took no clock step (bypassed)
				tr.TouchAtMs, tr.TouchSeq = nowMs, seq // this request's own clock, as a confirm names it
			}
			aliasAt := seen.at
			touchOneHour := lastTouchOneHour(seen.at, seen.oneHour, prevAt)
			// The carried ping counts under the same guard: the alias clock must be the latest clock, or a
			// request that wrote no alias clock (a bypassed one) has moved the entry since.
			carriedAt := int64(0)
			if seen.carriedAt > 0 && seen.at >= prevAt {
				carriedAt = seen.carriedAt
			}
			if aliasAt > prevAt {
				prevAt = aliasAt
			}
			// The TTL record is read under BOTH ids too, and the two guards have to compose or
			// each one just opens a door for the other: a prefix that recorded the 1h tier under
			// one id and then arrives under the other looked up a key never written, fell back
			// to 5m, and could declare cold on a prefix held for an hour — path (a) reached
			// through the door path (b) opens. Both widenings are monotone toward WARM, so
			// composing them cannot make the cold test more willing to fire.
			//
			// Under both rather than under the alias alone, because neither id is reliable by
			// itself: the alias splits when the header comes and goes, and it ALSO changes when
			// the agent compacts its own context (session.Explicit survives that, the derived
			// sha256(system+firstUser) does not — see ExplicitSession). Passing the already
			// widened ttl into the second call converges the two records as a side effect.
			if lifetimeKind == CacheLifetimeExact {
				// Per thread too: another thread's 1h tier says nothing about this thread's cache.
				ttl = sessionTTL(st, turnKey, ttl)
				if p := peekTTL(st, parentKey); p > ttl { // read only: the parent's record is its own
					ttl = p
				}
				if a := sessionTTL(st, alias, ttl); a > ttl {
					ttl = a
				}
				// A free 1-hour ping was the last touch: the provider holds the entry for the 1-hour
				// lifetime from it, whatever tier this thread's own request asks (#1350). The guards above
				// are the floor; the lifetime and the verdict come from the one function.
				facts := CacheFacts{Provider: provider, Model: model,
					LastOneHour: touchOneHour, Floor: ttl}
				// A free 1-hour ping stands under a real request the host has not confirmed (it failed, or
				// nobody told us): the failed request touched nothing, so the ping's hour still runs.
				// The same margin as the verdict (coldMargin): the carry ends where a plain tier would.
				if carriedAt > 0 && time.Duration(nowMs-carriedAt)*time.Millisecond < EntryLifetime(CacheFacts{Provider: provider, Model: model, LastOneHour: true})+coldMargin {
					facts.LastOneHour = true
				}
				ttl = EntryLifetime(facts)
				coldCache = IsCold(facts, prevAt, nowMs)
				coldKnown = prevAt > 0
			}
			// A minimum only proves warmth before its boundary; past it the
			// entry may still exist. Never lift TailOnlyCold on that guess.
			// The SAME ttl the cold decision used, carried onto the Ctx. A component that wants to
			// act BEFORE expiry rather than after needs the lifetime, not just the verdict, and
			// re-deriving it there would be a second read of one fact — which is how the cold
			// decision and the dashboard came to disagree once already (see ttlTier).
			ttlMs = ttl.Milliseconds()
			// nowMs == prevAt is a REAL zero, not a missing measurement: two turns of one session
			// arriving in the same millisecond, which concurrent sub-requests produce routinely.
			// It used to fall through to the unknown value and classify the warmest possible
			// request as "cannot tell" — see components.Ctx.IdleMs.
			//
			// nowMs < prevAt stays unknown. A backwards clock cannot be turned into an idle time,
			// and inventing 0 there would claim warmth we have not measured.
			if prevAt > 0 && nowMs >= prevAt {
				idleMs = nowMs - prevAt
			}
		} else {
			maxCachedIdx = storeBoundary(st, turnKey, parentKey, len(norm)) - 1
			defer putLen(st, turnKey, len(norm))
		}
	} else if cacheAware && bypass {
		// A bypassed turn still has to RECORD its length, even though it reads no
		// boundary and rewrites nothing.
		//
		// The provider caches whatever we forward, and a bypassed request is forwarded in
		// full — so those messages are committed to the cache exactly as a compacted
		// turn's would be. Skipping the record leaves the boundary at the last
		// non-bypassed turn's length, and the NEXT turn then treats the messages the
		// bypass passed through as mutable tail and rewrites them, diverging from the
		// prefix the provider just cached and forcing a full cache-write of the suffix.
		//
		// So the cost of a bypass is not confined to the bypassed request. It lands on the
		// following turn, and it is a cache-write rather than lost savings. A request is
		// bypassed only by the x-context-guru-bypass header, or when it is an agent
		// compaction body over the size ceiling (see proxy.chat).
		//
		// Recording is safe in both directions. On a genuine agent compaction the next
		// turn is shorter, so modes.Boundary resets anyway and this record is discarded.
		if o.Tracker != nil {
			// nowMs, not Turn(): a bypassed request is forwarded IN FULL, so the provider
			// cached it exactly as a compacted turn's would be — it is activity on this
			// session's prefix. Leaving the timestamp at the last non-bypassed turn made a
			// session that had been bypassing for ten minutes look ten minutes IDLE, and a
			// cold sweep would then rewrite a prefix the provider had just cached: the 1.25x
			// suffix re-write this whole design exists to avoid.
			//
			// The grace is 0 because the boundary this call returns is discarded: a bypassed
			// request changes nothing, so there is nothing to protect.
			o.Tracker.TurnAt(turnKey, len(norm), nowMs, 0)
		} else {
			defer putLen(st, turnKey, len(norm))
		}
	}
	// Counted ONCE and used twice: the pipeline needs the total to respect the
	// provider's cap, and the dashboard records the per-location split. Two calls would
	// be two scans of the body on the request path for one fact.
	bps := CountBreakpoints(body)
	// Snapshotted HERE, immediately before the pipeline runs, so it is "as apply handed it to the
	// pipeline" and not "as the client originally sent it" (repairExpandErrors, AnswerStrayCalls and
	// the force-model rewrite already ran above norm's own construction). A plain slice copy is
	// enough: every component that rewrites a message's text does so via schema.SetMessageText,
	// which replaces the Content POINTER rather than mutating the ChatMessageContent this snapshot
	// still points at (see components.Ctx.RawInput).
	rawInput := make([]bschemas.ChatMessage, len(norm))
	copy(rawInput, norm)
	c := &components.Ctx{
		Ctx:               ctx,
		Session:           sessionID,
		RequestID:         o.RequestID,
		Thread:            tr.Thread.ID,
		ThreadParent:      threadParent,
		ThreadInherits:    threadInherits,
		DeclaresTools:     gjson.GetBytes(body, "tools.#").Int() > 0,
		ClientCompaction:  agent.IsClientCompaction(o.Client, o.Body),
		Store:             st,
		RawInput:          rawInput,
		WireGroup:         wireGroups(slots),
		NoCacheBreakpoint: !explicitBreakpointProvider(provider),
		Model:             models,
		Bypass:            bypass,
		CtxWindow:         o.Window,
		CtxWindowExact:    o.WindowExact,
		// C, the denominator the fill fraction actually belongs over — see
		// components.Ctx.CompactionPoint.
		CompactionPoint:       o.CompactionPoint,
		CompactionPointSource: o.CompactionPointSource,
		// Read under the SAME sessionID the host will write back under (Trace.Session), which
		// is what keeps the fraction gate from reading a permanent zero. See
		// RecordBilledInput.
		PrevBilledInput:       prevBilledInput(st, sessionID),
		PrevBilledInputThread: prevBilledInputThread(st, sessionID, tr.Thread.ID),
		ModelName:             gjson.GetBytes(body, "model").String(),
		SelfRates:             o.SelfRates,
		RatesFor:              o.RatesFor,
		CacheAware:            cacheAware,
		ColdCache:             coldCache,
		IdleMs:                idleMs,
		MaxCachedIdx:          maxCachedIdx,
		// Every breakpoint already on the wire — including the ones no component can
		// see (`system`, `tools`, and the marks our own normalize drops). The
		// provider's cap of four counts them all (issue #32, defect 2).
		ExistingBreakpoints: bps.Total(),
		Mode:                mode,
		PrefixAsk:           o.PrefixAsk,
		CanSweepAtPing:      canSweepAtPingFor(o.CanSweepAtPing, sessionID, tr.Thread.ID),
		CacheTTLMs:          ttlMs,
		CacheTTLMinimum:     ttlMinimum,
		ToolSchema:          toolSchema,
		FilteredDecls:       filteredDecls,
		Restored:            restore.restored(),
	}
	c.PrevRatioTokens, c.PrevRatioBytes = prevRatioThread(st, sessionID, tr.Thread.ID)
	tr.Session, tr.CacheAware, tr.MaxCachedIdx, tr.Messages = sessionID, cacheAware, maxCachedIdx, len(norm)
	tr.ColdCache, tr.ColdCacheKnown = coldCache, coldKnown
	tr.Breakpoints = bps
	// The cache TTL TIER this request asked for. cacheTTL() has always computed it — it is an
	// input to cold-cache attribution — and then discarded it, so the dashboard could not say
	// which tier any prompt used and the 1h write price could not be applied.
	//
	// NOT free, and the first version of this claimed it was: ttlTier re-walks the body, and
	// benchmarked at 3.9 ms on a 413 KB body against cg_added_ms_avg of 154 ms — about 2.5% of
	// context-guru's own added latency, on every request. `bps` two lines up has already
	// answered the "is there any breakpoint at all" half from its own scan, and a body with
	// none cannot have asked for a TTL, so gating on it skips the walk entirely for exactly the
	// requests where the answer is "" anyway.
	if bps.Total() > 0 {
		tr.CacheTTL = ttlTier(provider, body)
	}
	tr.FilteredDeclTokens, tr.FilteredDecls, tr.FilteredDeclBytes = filteredTokens, filteredDecls, filteredBytes
	// The eligible (attempted) denominator: what age/supersession offloaders were
	// allowed to touch. Everything before MaxCachedIdx is frozen for cache safety —
	// the cost of that mechanism, reported next to its benefit.
	// A bypassed request is not compacted and counting its text is the slow part (see
	// Pipeline.Run), so it is counted later, off the request path, through Trace.BypassCount.
	if !bypass {
		tr.AttemptedTokens = attemptedTokens(norm, c)
	}

	// From here on, everything this request logs carries the RESOLVED session. The
	// caller (the proxy) already put tenant and route on the context logger; the session
	// is only knowable here, after ExplicitSession + session.Scoped have run, which is
	// exactly why the logger travels in the context instead of being passed in whole.
	lg := logging.From(ctx).With("session", sessionID)
	debug := logging.Debugging(ctx)
	if debug {
		// The cached-prefix boundary decision, which is the single most common reason a
		// component "did nothing" on a request that obviously had something to compact:
		// everything at or below max_cached_idx is frozen, and frozen_tokens is what that
		// cost. Without this line the only visible symptom is a small saving.
		lg.Debug("cg.cache_boundary", "cache_aware", cacheAware, "max_cached_idx", maxCachedIdx,
			"messages", len(norm), "attempted_tokens", tr.AttemptedTokens,
			"existing_breakpoints", c.ExistingBreakpoints,
			"bypassed", bypass, "ctx_window", o.Window,
			"cache_mode", o.CacheMode, "tracked", o.Tracker != nil)
		dumpToolOutputs(lg, norm)
	}

	// The canonical form of each normalized message BEFORE the pipeline — which a
	// count-changing component (summarize) needs to map survivors back to the body — is
	// already in slot.pre, filled by normalize. Marshalling every message a second time
	// here was pure duplicate work on every request, for a path only summarize takes.

	if bypass {
		tr.BypassCount = func() (before, attempted int) {
			return schema.MessagesTokens(chat), attemptedTokens(norm, c)
		}
	}
	// What the fingerprint needs beyond the two bodies (ops_fingerprint.go): the bytes a splice read, and the final
	// edit of each slot. Set only while the fingerprint is on.
	fpx := &fpExtra{}
	if accwire.FingerprintsOn() {
		c.OnSpliceInput = spliceReadHook(msgs, slots, fpx)
	}
	rr := pipe.Run(chat, c)
	tr.Run = rr
	// Operations are published only once the writeback has settled and we know which rewrites
	// reached the forwarded body (Trace.Ops never describes a rewrite that is not on the wire).
	// applied: the rewritten body is the one forwarded, which is every mode but observe.
	wire, applied := wireGroups(slots), mode != components.ModeObserve
	// giveUp drops every operation. Most callers forward the original body, so no operation is real.
	// After a wireSizes failure the rewritten body is forwarded but its sizes cannot be trusted, so no
	// operation is published for it either; OpsDropped counts what the report leaves out.
	giveUp := func() {
		tr.Ops = nil
		if rr != nil {
			ops, d := opsFromRun(*rr, wire, applied, nil)
			tr.OpsDropped = len(ops) + d
		}
	}
	if debug && rr != nil {
		logDecisions(lg, rr)
	}
	if rr != nil {
		tr.FrozenTokens = rr.TokensBefore - tr.AttemptedTokens
		if tr.FrozenTokens < 0 {
			tr.FrozenTokens = 0
		}
	}

	// A component changed the message count (summarize restructures the transcript
	// to [msg0, <summary>, last-K]). Rebuild the messages array preserving each
	// retained message's ORIGINAL raw bytes (byte-lossless, incl. Anthropic
	// tool_result) and marshaling only genuinely new messages (the summary).
	if len(chat.Input) != len(norm) || summaryStructureChanged(norm, chat.Input) {
		nb, ok := rebuildCountChanged(body, msgs, slots, chat.Input)
		tr.Declined = !ok
		// The pipeline's operations are sized on the body before the anchor: the anchor is its own
		// operation (anchorOp). Sized after it, the mark's bytes were in no operation, wireSizes
		// refused the list, and every operation of the splice was dropped (#1823).
		rebuilt := nb
		if ok && explicitBreakpointProvider(provider) {
			// The splicing component's kept tool_result, marked so the next turn can read the cache
			// up to it (#723). Only on this path: nothing else sets the anchor. Only where the body
			// carries tool_result blocks and explicit breakpoints (explicitBreakpointProvider): an
			// OpenAI-shaped body has neither, and searching it would count every splice as not found.
			nb = anchorCacheBreakpoint(nb, c.CacheAnchorToolID)
		}
		if ok && rr != nil {
			tr.Ops, tr.OpsDropped = OpsFromRun(*rr, wire, applied)
			outMsgs := messagesArray(rebuilt).Array()
			if !wireSizes(tr.Ops, rawLen(msgs), rawLen(outMsgs), rawTotal(msgs), rawTotal(outMsgs)) {
				giveUp()
			} else {
				fingerprintOps(tr.Ops, rawAt(msgs), rawAt(outMsgs), fpx)
			}
		} else {
			giveUp()
		}
		// As the tail mark: the anchor is on the wire also when the pipeline's operations were dropped.
		if ok && applied && !bytes.Equal(rebuilt, nb) {
			if op, aok := anchorOp(rebuilt, nb); aok {
				tr.Ops = append(tr.Ops, op)
			}
		}
		res.Body, res.Changed = nb, ok || envChanged || headTTL1h
		if ok {
			res = finishRestore(res, restore, string(provider), body, msgs, mode == components.ModeObserve)
		}
		return res
	}

	// The envelope rewrites (tool-schema strip) already rewrote `body`, so
	// the result must be forwarded even if no component changes a message.
	changed := envChanged || headTTL1h
	// Each changed message's new bytes, keyed by its index in the body's messages array,
	// spliced into the body in ONE pass after the loop (spliceMessages). The loop used to
	// sjson.SetBytes into the whole body per changed message, which copies the entire
	// request every time: 30 rewritten tool outputs on a 600 KB body meant ~18 MB of
	// copying to produce one 600 KB result. Editing each message's own bytes and splicing
	// once is O(body) instead of O(k*body), and byte-identical — sjson's splice is local.
	edits := map[int][]byte{}
	var changes []Change
	// Exact attribution for the diff view: which components rewrote each message, in
	// order. Built once from the run report the pipeline already produced.
	touched := touchedBy(rr)
	// A message no surviving component changed re-marshals to exactly its normalized form, so the
	// comparison below can skip it: changedIdx (reflect.DeepEqual before/after, per component) is
	// what says "changed". It is only trusted when nothing was reverted, because a revert installs
	// a clone of the snapshot, which is equal in content but not proven equal in bytes.
	trustTouched := rr != nil
	if rr != nil {
		for _, rep := range rr.Components {
			if rep.Reverted {
				trustTouched = false
			}
		}
	}
	// Per-message count of changes this writeback threw away, attributed back to the
	// components that made them once the loop is done.
	discarded := map[int]int{}
	// The message's bytes as edited so far, and the rest of the slot path relative to it.
	// Resolved only for a message that actually CHANGED: several slots can share one body
	// message (an Anthropic user message with several tool_result blocks), and applying
	// their writes in order to the accumulating bytes is what the sequential whole-body
	// writes did. Doing this per changed message rather than per message matters — the
	// loop runs over all ~70, of which one or two change.
	editOf := func(path, raw string) (bi int, rel string, cur []byte, ok bool) {
		if bi, rel, ok = splitSlotPath(path); !ok {
			return 0, "", nil, false
		}
		if cur = edits[bi]; cur == nil {
			cur = []byte(raw)
		}
		return bi, rel, cur, true
	}
	// written: the req.Input indices whose content change really went into an edit.
	written := map[int]bool{}
	slotEdits := map[int]slotEdit{} // the final edit of each slot, for the fingerprint of a chain
	for i := range chat.Input {
		s := slots[i]
		switch s.kind {
		case anthropicSiblingText:
			// Read-only (#457): whatever a component did to this synthetic sibling
			// message, the body's tool_result/text blocks it was extracted from are left
			// exactly as they arrived. Never written back, so never counted as a change.
			continue
		case anthropicToolText:
			newText := s.writeTail(schema.MessageText(chat.Input[i]))
			if newText == s.preText {
				continue
			}
			bi, rel, cur, ok := editOf(s.path, s.raw)
			if !ok {
				res.Body = body
				giveUp()
				return res
			}
			nb, err := sjson.SetBytes(cur, rel, newText)
			if err != nil {
				res.Body = body
				giveUp()
				return res
			}
			edits[bi] = nb
			slotEdits[i] = slotEdit{rel: rel, text: newText}
			changed = true
			written[i] = true
			changes = append(changes, mkChange(s.path, s.preText, newText, touched[i]))
		default: // wholeMessage
			if _, was := touched[i]; trustTouched && !was {
				continue // no component changed it: keep the original bytes verbatim (I1)
			}
			post, err := json.Marshal(chat.Input[i])
			if err != nil {
				res.Body = body
				giveUp()
				return res
			}
			if bytes.Equal(post, s.pre) {
				continue // unmodified — keep the original bytes verbatim (I1)
			}
			bi, _, cur, ok := editOf(s.path, s.raw)
			if !ok {
				res.Body = body
				giveUp()
				return res
			}
			if !s.lossless() {
				// bifrost can't round-trip this message; splicing our re-marshal would
				// drop provider fields it doesn't model. But if the ONLY change is added
				// `cache_control` — metadata, not content — write those keys at their exact
				// paths on the original raw bytes: nothing else is read or rewritten, so no
				// provider field can be dropped. See metawrite.go (issue #32).
				if w, ok := metadataOnlyWrites(s.pre, post); ok {
					if nb, ok := applyMetaWrites(cur, len(chat.Input[i].Content.ContentBlocks), w); ok {
						edits[bi] = nb
						changed = true
						// The mark is on the wire, so the change that carries it is real. Without this the
						// operation is dropped and the accountant's sum check fails on the added bytes (#938).
						written[i] = true
						continue
					}
				}
				// Anything else: discard the change, keep the original bytes.
				// ponytail: correctness over the marginal saving here.
				discarded[i]++
				continue
			}
			// The whole message value is replaced, so the edit IS the new bytes — the
			// sjson.SetRawBytes(body, "messages.<i>", post) this replaces did exactly
			// that splice, at the cost of copying the whole body.
			edits[bi] = post
			slotEdits[i] = slotEdit{whole: post}
			changed = true
			written[i] = true
			var pm bschemas.ChatMessage
			_ = json.Unmarshal(s.pre, &pm)
			changes = append(changes,
				mkChange(s.path, schema.MessageText(pm), schema.MessageText(chat.Input[i]), touched[i]))
		}
	}
	pipe.RecordDiscards(rr, discarded)
	if debug && len(discarded) > 0 {
		// The component worked and the request went out unchanged anyway, because bifrost
		// cannot round-trip that message and splicing our re-marshal would drop provider
		// fields. This is the issue-#32 class of silent misfire.
		//
		// DEBUG rather than WARN even though it IS a degradation: it is a property of the
		// provider's message shape, so on some upstreams it fires on every request, and a
		// warning on every request is a warning nobody reads. The alerting path is the
		// per-component `discarded_changes` counter, which /stats already exports.
		lg.Debug("cg.writeback_discarded", "messages", len(discarded))
	}
	// One splice for every edited message, over the post-split body. Fail-open: if the
	// body's own bytes do not confirm a message's span, forward the request unchanged
	// rather than splice at a guessed offset.
	out := body
	if len(edits) > 0 {
		nb, ok := spliceMessages(body, msgs, edits)
		if !ok {
			res.Body = body
			giveUp()
			return res
		}
		out = nb
	}
	if rr != nil {
		tr.Ops, tr.OpsDropped = opsFromRun(*rr, wire, applied, func(idx int) bool { return written[idx] })
		// The forwarded messages are the inbound ones with each edit swapped in (spliceMessages).
		outLen := func(i int) (int, bool) {
			if e, ok := edits[i]; ok {
				return len(e), true
			}
			return rawLen(msgs)(i)
		}
		inTotal, outTotal := rawTotal(msgs), rawTotal(msgs)
		for i, e := range edits {
			if i >= 0 && i < len(msgs) {
				outTotal += len(e) - len(msgs[i].Raw)
			}
		}
		// outLen is keyed by the INPUT index, and wireSizes asks it for the OUTPUT index. They differ
		// when a splice inserts a different count than it removed, which this equal-count writeback
		// can carry when two count-changing components cancel out. Sizes taken from the wrong
		// message would be published with no check able to catch them, so give up here.
		if shiftingSplice(tr.Ops) || !wireSizes(tr.Ops, rawLen(msgs), outLen, inTotal, outTotal) {
			giveUp()
		} else {
			fpx.edits = slotEdits
			fingerprintOps(tr.Ops, rawAt(msgs), func(i int) ([]byte, bool) {
				if e, ok := edits[i]; ok {
					return e, true
				}
				return rawAt(msgs)(i)
			}, fpx)
		}
	}
	tr.Changes = changes
	if changed && dumpPath != "" {
		dumpChanges(c.Session, changes)
	}
	// A cap breach WE caused is a bug and must be loud. A request that arrived already
	// over the cap is the client's to fix — we forward it as-is (fail open), and an ERROR
	// blaming context-guru for it would be a false alarm. So compare against the inbound
	// count and only shout when we added to an over-cap total.
	// Recounted only when something was actually rewritten: an untouched body still
	// carries exactly the inbound count, and `n > inbound` is then false by construction —
	// so the check is unchanged and the second full count is skipped.
	if changed {
		if n := wireBreakpoints(out); n > maxWireBreakpoints && n > c.ExistingBreakpoints {
			// lg already carries the session, so this line does not repeat it.
			lg.Error("context-guru: cache breakpoint count exceeds the provider cap",
				"breakpoints", n, "inbound", c.ExistingBreakpoints, "cap", maxWireBreakpoints)
		}
	}
	res.Body, res.Changed = out, changed
	return finishRestore(res, restore, string(provider), body, msgs, mode == components.ModeObserve)
}

// resolveCacheAware decides whether cache-aware compaction is active for this
// request. "off" disables it; "on" forces it; "auto" (default) enables it when the
// backend is a prompt-caching provider OR the request already carries cache_control
// breakpoints (so we assume caching even when the provider isn't in the static set —
// covers "backend caches but we can't see it from the provider name").
func resolveCacheAware(mode string, provider bschemas.ModelProvider, body []byte) bool {
	switch mode {
	case "off":
		return false
	case "on":
		return true
	default: // "auto" / ""
		if explicitBreakpointProvider(provider) {
			return true
		}
		if modelinfo.OpenAI30MinuteCache(string(provider), gjson.GetBytes(body, "model").String()) {
			return true
		}
		return hasCacheBreakpoint(body)
	}
}

// TTL tier names, as the provider names them. These are the strings the dashboard stores and
// groups by, so they are the provider's own vocabulary rather than ours.
const (
	TTLEphemeral5m = "ephemeral_5m"
	TTLEphemeral1h = "ephemeral_1h"
)

// ttlTier names an explicit cache_control tier, or "" when none was present.
// OpenAI's implicit GPT-5.6+ cache has no Anthropic-style tier label.
//
// The empty answer matters and is not folded into 5m: a request with no cache_control anywhere
// is not a 5-minute-TTL request, it is an uncached one, and a breakpoint histogram that
// counted it as 5m would report caching on traffic that does none.
// Callers gate on a nonzero breakpoint count, so the hasCacheBreakpoint walk is not repeated
// here — but it stays as a guard for any future caller that has no count in hand, since
// returning a tier for an uncached body would be worse than the scan it costs.
func ttlTier(provider bschemas.ModelProvider, body []byte) string {
	if !hasCacheBreakpoint(body) {
		return ""
	}
	if bodyAsksExtendedTTL(body) {
		return TTLEphemeral1h
	}
	switch {
	case modelinfo.HonoursCacheControl(provider):
		return TTLEphemeral5m
	default:
		// Every other backend's cache, where it has one, is not on Anthropic's 5-minute
		// clock — cacheTTL already treats it as the long tier, and so does this.
		return TTLEphemeral1h
	}
}

// cacheControlRoots are the top-level arrays wireCacheControls walks for block-level cache_control
// marks: messages, system and tools.
var cacheControlRoots = [...]string{"messages", "system", "tools"}

// wireCacheControls lists every cache_control object on the wire: the block marks in messages, system
// and tools -- INCLUDING one nested inside a block's own "content" array (a tool_result block's own
// content), at any depth, the same walk accwire's FindCacheMark and scanContent already use for the
// hash and the breakpoint list (issue #1608; the TTL readers here used to stop one level short,
// issue #1631) -- and the TOP-LEVEL mark of Anthropic's automatic caching (the provider then puts
// one breakpoint on the last cacheable block). It is the one list the TTL readers share
// (bodyAsksExtendedTTL, AllBreakpointsAskExtendedTTL), so they cannot disagree on a body whose only
// mark is the top-level one (issue #1279). schema.CountBreakpoints counts the cache_control spellings of the same set.
// Structural, for the same reason hasCacheBreakpoint is: a tool output containing the text "1h" must
// not extend our idea of the cache lifetime.
func wireCacheControls(body []byte) []gjson.Result {
	var marks []gjson.Result
	if root := gjson.GetBytes(body, "cache_control"); root.IsObject() {
		marks = append(marks, root)
	}
	var scan func(el gjson.Result)
	scan = func(el gjson.Result) {
		if cc := el.Get("cache_control"); cc.IsObject() {
			marks = append(marks, cc)
		}
		content := el.Get("content")
		if !content.IsArray() || !schema.MayHoldBreakpoint(content.Raw) {
			return
		}
		content.ForEach(func(_, blk gjson.Result) bool {
			if blk.IsObject() {
				scan(blk)
			}
			return true
		})
	}
	for _, key := range cacheControlRoots {
		if arr := gjson.GetBytes(body, key); arr.IsArray() {
			arr.ForEach(func(_, el gjson.Result) bool {
				if el.IsObject() {
					scan(el)
				}
				return true
			})
		}
	}
	return marks
}

// bodyAsksExtendedTTL reports whether any cache_control on the wire (the top-level one included) asks
// for the 1h tier.
func bodyAsksExtendedTTL(body []byte) bool {
	for _, m := range wireCacheControls(body) {
		if m.Get("ttl").String() == "1h" {
			return true
		}
	}
	return false
}

// AllBreakpointsAskExtendedTTL reports whether the body has cache breakpoints and every one of them
// asks for the 1h tier. A single 5m breakpoint (the default when `ttl` is absent) makes it false:
// that segment expires in five minutes whatever the others ask. The top-level cache_control of
// automatic caching is one of the breakpoints. The keeper uses this, with the billed tier, to pick a
// session's keep-alive schedule.
func AllBreakpointsAskExtendedTTL(body []byte) bool {
	marks := wireCacheControls(body)
	for _, m := range marks {
		if m.Get("ttl").String() != "1h" {
			return false
		}
	}
	return len(marks) > 0
}

// cacheIsCold reports whether this session has been idle long enough that its prompt cache
// is certainly gone.
//
// Returns FALSE when there is no previous turn on record (prevAtMs == 0). That is a new
// session, or one the tracker evicted, or the first turn after a proxy restart — all
// "unknown", and treating unknown as cold would invalidate a warm prefix on every restart.
func cacheIsCold(prevAtMs, nowMs int64, ttl time.Duration) bool {
	if prevAtMs <= 0 || nowMs <= prevAtMs {
		return false
	}
	return time.Duration(nowMs-prevAtMs)*time.Millisecond >= ttl+coldMargin
}

// seenState is what a cg:seen: value says about the last touch.
type seenState struct {
	at      int64 // the time of the last touch
	oneHour bool  // that touch left the entry at the 1-hour tier
	// carriedAt is the time of a free 1-hour ping that still stands under a real request nobody has confirmed
	// (ConfirmRealTouch). 0 = none.
	carriedAt int64
	// seq names the request that wrote a carry or a pending 1-hour mark (touchSeq, one per request of this process). A confirm ends only a
	// carry or mark with its own time AND its own seq, so two requests that wrote in the same millisecond cannot end
	// each other's carry. 0 = none.
	seq int64
	// pendingOneHour says the request that wrote this clock was sent at the 1-hour tier and nobody has confirmed it
	// yet (#1654). It is no tier until ConfirmRealTouch: a request that fails touches nothing at the provider.
	pendingOneHour bool
}

// aliasSeenState records activity against a content-derived session id and returns the last touch of that id (zero
// if never seen). It is the second clock the cold decision consults. It is deliberately NOT the Tracker: TurnAt runs
// the transcript length through modes.Boundary, which counts a compaction reset, so recording a second key per
// request double-counted that metric. The state is pinned against LRU (store.SeenPrefix) because losing it makes a
// warm prefix read cold. On a store that cannot persist it degrades to zero.
//
// The tier lives exactly until the next real request, as the clock does: a REAL request writes the plain clock,
// with no tier (one exception: a request sent at 1 hour by OneHourFirst gets a pending mark from markOneHourPending), so one record carries the time and the tier of the last touch.
//
// It reads the last touch and writes this request's own touch. The write keeps the 1-hour ping
// that stood before it as a CARRIED tier: a real request that fails (429, 5xx, a cancel) touches nothing at the
// provider, so the ping's hour must outlive it. The host ends the carry when it learns the request was
// accepted (ConfirmRealTouch, the keeper's Record). The store value is the ONE record of the fact: the keeper
// keeps no tier and no time of its own, so no failure path can leave two records apart (#1350, #1365).
func aliasSeenState(st store.Store, alias string, nowMs int64) (prev seenState) {
	prev, _ = aliasSeenWrite(st, alias, nowMs)
	return prev
}

// touchSeq numbers the real requests that take the clock step in this process (with no store the step writes
// nothing, but the request still has its number). A carry holds the number of the request that wrote it. Two processes on one store could draw the same number: that needs the same millisecond too, and
// errs toward the old behavior (a shared confirm), not toward a new failure.
var touchSeq atomic.Int64

// aliasSeenWrite is aliasSeenState that also returns the number of this request's clock step (0 when the request
// took none: a bypassed one). With no store the step writes nothing, but the request still has its number.
func aliasSeenWrite(st store.Store, alias string, nowMs int64) (prev seenState, seq int64) {
	if nowMs <= 0 {
		return seenState{}, 0
	}
	seq = touchSeq.Add(1) // the request went through the clock step, also when there is no store to write to
	if st == nil {
		return seenState{}, seq
	}
	k := store.SeenPrefix + alias
	if b, ok := st.Get(k); ok {
		prev = parseSeenState(b)
	}
	v := strconv.FormatInt(nowMs, 10)
	switch {
	case prev.oneHour:
		v += seenCarrySep + strconv.FormatInt(prev.at, 10) + seqSuffix(seq)
	case prev.carriedAt > 0:
		v += seenCarrySep + strconv.FormatInt(prev.carriedAt, 10) + seqSuffix(seq)
	}
	st.Put(k, []byte(v))
	return prev, seq
}

// seenPendingSuffix marks a clock value whose request was sent at the 1-hour tier and is not confirmed yet:
// "<ms>#<seq>~1h", or "<ms>^<pingMs>#<seq>~1h" over a standing ping.
const seenPendingSuffix = "~1h"

// markOneHourPending records that the real request that wrote the clock at atMs (request number seq) was sent
// with 1-hour markers on every breakpoint. The tier is only pending: ConfirmRealTouch turns it into the plain
// 1-hour tier (the same "<ms>:1h" a 1-hour ping writes) when the host learns the provider accepted the request.
// A failed request never confirms, so the pending mark reads as nothing and any ping carried under it stands.
// It does nothing when another request has written the clock since.
func markOneHourPending(st store.Store, alias string, atMs, seq int64) {
	if st == nil || alias == "" || atMs <= 0 || seq <= 0 {
		return
	}
	k := store.SeenPrefix + alias
	b, ok := st.Get(k)
	if !ok {
		return
	}
	v := parseSeenState(b)
	if v.at != atMs || (v.seq != 0 && v.seq != seq) || v.pendingOneHour {
		return
	}
	nv := strconv.FormatInt(v.at, 10)
	if v.carriedAt > 0 {
		nv += seenCarrySep + strconv.FormatInt(v.carriedAt, 10)
	}
	st.Put(k, []byte(nv+seqSuffix(seq)+seenPendingSuffix))
}

// seenCarrySep marks a clock value of a real request that carries an unconfirmed 1-hour ping: "<ms>^<pingMs>".
const seenCarrySep = "^"

// ConfirmRealTouch ends the carried 1-hour ping under the alias's clock: the host learned that the real request
// that wrote the clock at atMs was accepted, so the entry's tier is now that request's own. The time stays.
//
// It ends only the carry that request wrote (the value's own time is atMs). Another request on the same alias may
// have written its clock since, over a ping that came after this request's clock: that carry is not this
// request's to end, and if that request then fails, the ping's hour must stand (#1365). The value's request number
// (seq) makes the match exact: two requests that wrote in one millisecond cannot end each other's carry. atMs 0
// (this request wrote no clock) ends nothing. The keeper calls it where it ends its own index entry.
func ConfirmRealTouch(st store.Store, alias string, atMs, seq int64) {
	if st == nil || alias == "" || atMs <= 0 || seq <= 0 {
		return
	}
	k := store.SeenPrefix + alias
	if b, ok := st.Get(k); ok {
		// Only a carry ends. A plain 1-hour tier may belong to a LATER ping (another thread's, on the same
		// alias), and stripping it would read a warm entry as cold. The bypass gap (a bypassed request writes no
		// clock, so its `:1h` stays) errs warm only: no cut.
		v := parseSeenState(b)
		switch {
		case v.pendingOneHour && v.at == atMs && v.seq == seq:
			// The request was sent at 1 hour and the provider took it: the entry is at the 1-hour tier, as after a
			// 1-hour ping (#1654). A carried ping under it is the same tier, so nothing is lost.
			// The mark is the tier the request ASKED and the provider accepted (any 2xx). A gateway that accepts 1
			// hour but bills 5 minutes still earns it, because Keeper.Record confirms before
			// checkOneHourFirstDowngrade runs. That errs warm for one gap (no cut, never a break), and
			// checkOneHourFirstDowngrade then switches the route off.
			st.Put(k, []byte(strconv.FormatInt(v.at, 10)+seenOneHourSuffix))
		case v.carriedAt > 0 && v.at == atMs && v.seq == seq:
			st.Put(k, []byte(strconv.FormatInt(v.at, 10)))
		}
	}
}

// seenOneHourSuffix marks a clock value whose last touch left the entry at the 1-hour tier. Written by
// RecordCacheTouchAliasTier only.
const seenOneHourSuffix = ":1h"

// parseSeen reads a cg:seen: value: milliseconds, and the tier suffix. A value it cannot read is 0.
func parseSeen(b []byte) (ms int64, oneHour bool) {
	v := parseSeenState(b)
	return v.at, v.oneHour
}

// parseSeenState reads all the shapes of a value: "<ms>", "<ms>:1h", "<ms>^<pingMs>", "<ms>^<pingMs>#<seq>", the pending
// 1-hour marks "<ms>#<seq>~1h" and "<ms>^<pingMs>#<seq>~1h", and
// the same with a route tag that an older version wrote (":<tag>"), which it ignores. One it cannot read is the zero state, which is never cold. An older reader fails to
// parse any suffixed shape and reads 0, which is never cold either.
func parseSeenState(b []byte) (v seenState) {
	str := string(b)
	if strings.HasSuffix(str, seenPendingSuffix) {
		v.pendingOneHour, str = true, strings.TrimSuffix(str, seenPendingSuffix)
	}
	if i := strings.Index(str, seenCarrySep); i < 0 && v.pendingOneHour {
		// "<ms>#<seq>": the pending mark with no ping under it.
		if j := strings.Index(str, seenSeqSep); j >= 0 {
			q, err := strconv.ParseInt(str[j+1:], 10, 64)
			if err != nil {
				return seenState{}
			}
			v.seq, str = q, str[:j]
		}
	} else if i >= 0 {
		rest := str[i+1:]
		// An older version stamped the ping with a route tag ":<tag>". Nothing reads it now: drop it.
		if j := strings.Index(rest, ":"); j >= 0 {
			rest = rest[:j]
		}
		if j := strings.Index(rest, seenSeqSep); j >= 0 {
			q, err := strconv.ParseInt(rest[j+1:], 10, 64)
			if err != nil {
				return seenState{}
			}
			v.seq, rest = q, rest[:j]
		}
		c, err := strconv.ParseInt(rest, 10, 64)
		if err != nil {
			return seenState{}
		}
		v.carriedAt, str = c, str[:i]
	} else if i := strings.Index(str, seenOneHourSuffix); i >= 0 {
		v.oneHour = true // a tag after ":1h" (an older version wrote one) is ignored
		str = str[:i]
	}
	ms, err := strconv.ParseInt(str, 10, 64)
	if err != nil {
		return seenState{}
	}
	v.at = ms
	return v
}

// seenSeqSep marks the number of the request that wrote a carry: "<ms>^<pingMs>#<seq>".
const seenSeqSep = "#"

func seqSuffix(seq int64) string {
	if seq <= 0 {
		return ""
	}
	return seenSeqSep + strconv.FormatInt(seq, 10)
}

// RecordCacheTouch records that something refreshed this prefix's provider cache entry at nowMs,
// against the SAME content-derived alias the request path reads. It is the seam a keep-alive ping
// uses.
//
// # Why a ping has to count
//
// A ping's whole job is to READ the cached prefix, and a read refreshes the entry's TTL. So after a
// successful ping the entry is warm again — and until this existed, nothing told the cache-liveness
// clock. `prevAt` came only from real requests, so on a kept-alive session the idle time grew without
// bound while the provider held the entry alive, and every reader of Ctx.IdleMs concluded the cache
// was long dead.
//
// For summarize's gate that conclusion was expensive in the one direction that matters: a strict
// clock test returned "certainly cold", the then-shipped `cache_state: pre_expiry_or_cold` permitted
// a rewrite, and the component compacted a LIVE prefix — on exactly the sessions someone is paying
// pings to protect. The gate's own docstring existed to avoid that outcome via Ctx.ColdCache, and
// then reproduced it through the timestamp underneath. Issue #243.
//
// THAT PARTICULAR CONSUMER IS GONE: the cold-gated cache states were withdrawn, and summarize's
// default no longer consults the cache at all. This clock is not therefore decorative — a component
// asking "is this prefix LIVE?" reads it, which is `cache_state: pre_expiry` today and
// cache_aware_summarizer's whole premise tomorrow, and it would be wrong in the same direction
// without the touch below.
//
// # And why this is NOT the dashboard's session-recency map
//
// keepalive.go deliberately does not touch that map, and its reason is right: re-dating the session
// would make the next real request's gap read as four minutes instead of the twenty it actually was,
// hiding the very thing the mechanism exists to demonstrate.
//
// Those are two different questions and they want two different clocks:
//
//	"is the provider still holding this prefix?"   -> counts pings   -> THIS clock
//	"how long was the USER away?"                  -> ignores pings  -> the recency map, untouched
//
// Sharing one clock forces a wrong answer to one of them. This writes only the first, so the
// dashboard's idle-gap statistics and any firing-rate measurement over them are unaffected.
//
// # Why the alias and not the session id
//
// Because the provider's entry is keyed on CONTENT, and this must land on the key apply's own
// aliasSeenState will read. Computing it here, from the same schema.SessionHead + session.Scoped pair,
// is what makes the two impossible to drift apart — a second derivation of a cache key is how the
// cold decision and the dashboard came to disagree once already.
//
// nowMs must be the time the ping's request STARTED, not its completion: the provider's lifetime runs
// from request start, which is the same reasoning kaEntry.startedAt is anchored on.
//
// This form derives the alias from body. That is right only when body is the transcript the request
// path hashed. A body the host changed after apply ran (tool deferral appends the names list to the
// head) gives another alias, so such a host passes the one apply derived to RecordCacheTouchAlias.
func RecordCacheTouch(st store.Store, tenant string, body []byte, provider bschemas.ModelProvider, nowMs int64) {
	RecordCacheTouchTier(st, tenant, body, provider, nowMs, false)
}

// RecordCacheTouchAlias is RecordCacheTouch for a caller that holds the alias already: Trace.TouchAlias,
// derived from the request as it arrived. It writes the same clock under the given key, monotone. The touch
// carries no tier: it ends any 1-hour tier an earlier touch left.
func RecordCacheTouchAlias(st store.Store, alias string, nowMs int64) {
	RecordCacheTouchAliasTier(st, alias, nowMs, false)
}

// TouchAliasFor is the alias (the cold clock's key) a request body derives, "" when it derives none. It is
// the same derivation RecordCacheTouch uses, so a caller that must find the clock again later (the keeper
// ending a 1-hour tier) cannot drift from it.
func TouchAliasFor(tenant string, body []byte, provider bschemas.ModelProvider) string {
	if len(body) == 0 {
		return ""
	}
	norm := normalizeSessionMessages(provider, body)
	if len(norm) == 0 {
		return ""
	}
	sys, firstUser := schema.SessionHead(norm)
	return session.Scoped(tenant, "", sys, firstUser)
}

// RecordCacheTouchTier is RecordCacheTouch that also says the tier the touch left the entry at.
func RecordCacheTouchTier(st store.Store, tenant string, body []byte, provider bschemas.ModelProvider, nowMs int64, oneHour bool) {
	if st == nil || nowMs <= 0 {
		return
	}
	RecordCacheTouchAliasTier(st, TouchAliasFor(tenant, body, provider), nowMs, oneHour)
}

// RecordCacheTouchAliasTier is RecordCacheTouchAlias with the tier of the touch.
//
// oneHour says the touch left the provider's entry at the 1-hour tier: a free 1-hour keep-alive ping
// (1-hour-on-wait) read the prefix and moved the entry from 5 minutes to 1 hour. A request that carries
// 1-hour markers does not need it: it states its own tier, and sessionTTL keeps it. Until the next touch
// the cold decision then counts the entry's lifetime from this touch at the 1-hour lifetime
// (lastTouchOneHour), not at the 5 minutes the thread's own requests ask for.
//
// A touch with oneHour false is the new LAST touch and ends the tier: a manual 5-minute ping moves a
// 1-hour entry back to 5 minutes (#1258). The clock stays monotone: an older touch changes nothing.
func RecordCacheTouchAliasTier(st store.Store, alias string, nowMs int64, oneHour bool) {
	if st == nil || nowMs <= 0 || alias == "" {
		return
	}
	// Monotone: never move the clock BACKWARDS. A ping racing a real request must not make the
	// entry look older than the request already proved it to be, and the whole point of this
	// record is that later is warmer.
	k := store.SeenPrefix + alias
	if b, got := st.Get(k); got {
		if prev, _ := parseSeen(b); prev >= nowMs {
			return
		}
	}
	v := strconv.FormatInt(nowMs, 10)
	if oneHour {
		v += seenOneHourSuffix
	}
	st.Put(k, []byte(v))
}

// lastTouchOneHour reports whether the LAST touch of this prefix's entry (a real request counts) left it at
// the 1-hour tier: the clock's own record says so, and no other clock (the thread's tracker) is later.
// prevAt is the latest clock the caller read, before the alias's clock joined it.
func lastTouchOneHour(aliasAt int64, aliasOneHour bool, prevAt int64) bool {
	return aliasOneHour && aliasAt > 0 && aliasAt >= prevAt
}

// sessionTTL is cacheTTL widened to the LONGEST lifetime this PREFIX has ever asked for.
//
// cacheTTL reads the TTL out of THIS request, so a client that marks `ttl: "1h"` on one turn
// and a bare `ephemeral` on the next would have its hour-long prefix judged cold after six
// minutes — a false cold reading on a prefix the provider is still holding. Once a prefix has
// asked for the extended tier, every later cold judgment for it uses that tier.
//
// The caller reads it under BOTH the session id and the content-derived alias and takes the
// longer, mirroring what it does with the idle clock, because neither id alone survives
// everything: the alias splits when a session header comes and goes, and it changes when the
// agent compacts its own context, which an explicit id survives.
//
// Monotonic, so it only ever makes us read WARM, which is the safe direction. Unobserved on
// today's traffic (0 of 1,868 captured requests carry a ttl field, and none of the ~5,000
// behind cacheTTL's own comment do) — but the proxy is growing a mechanism that adds 1h
// marks itself, and this is the guard that keeps that from turning into a false cold read.
func sessionTTL(st store.Store, session string, ttl time.Duration) time.Duration {
	if st == nil {
		return ttl
	}
	k := store.TTLPrefix + session
	if b, ok := st.Get(k); ok {
		if prev, err := time.ParseDuration(string(b)); err == nil && prev > ttl {
			return prev
		}
	}
	st.Put(k, []byte(ttl.String()))
	return ttl
}

// hasCacheBreakpoint reports whether the request carries a REAL prompt-cache breakpoint: a
// structural cache_control / cachePoint field on a message, content block, system block or tool, or the top-level cache_control of automatic caching.
// It reads the one count (schema.CountBreakpointsEscaped). Only this caller accepts a key spelled
// with a \u escape; the cap check (schema.CountBreakpoints) stays on the cheaper prefilter.
// Structural, not a substring scan: a tool output whose text merely contains "cache_control" must
// NOT flip the request into cache-aware mode (that would wrongly restrict offloaders to the tail
// on a non-caching backend). The count's prefilter keeps an escaped key ("c\u0061che_control").
func hasCacheBreakpoint(body []byte) bool {
	if !bytes.Contains(body, []byte("cache")) && !bytes.Contains(body, []byte(`\u`)) {
		return false
	}
	return schema.CountBreakpointsEscaped(body).Total() > 0
}

// prevLen / putLen track, per session, how many normalized messages the previous
// turn carried — the boundary between the already-cached prefix and this turn's
// uncached tail. Stored in the same Store as offload state (TTL+LRU); a miss (first
// turn / expired) yields 0 so the whole request is treated as tail.
func prevLen(st store.Store, session string) int {
	b, ok := st.Get("cg:len:" + session)
	if !ok || len(b) == 0 {
		return 0
	}
	n := 0
	for _, ch := range b {
		if ch < '0' || ch > '9' {
			return 0
		}
		n = n*10 + int(ch-'0')
	}
	return n
}

// loadSessionState restores a session's state from the store's disk copy when memory has none
// (after a restart, or a pause longer than the state lifetime). It runs before the pipeline reads
// the store. A store without a disk copy does nothing. It reads one session, once per lifetime
// (store.SessionLoader), and a disk error is absorbed there: the request goes on with memory only.
//
// The tenant-less alias id (the content hash that cg:seen: and cg:ttl: are also keyed by) is
// loaded too, so a session that comes back under its other id finds its clocks.
func loadSessionState(st store.Store, session string) {
	if l, ok := st.(store.SessionLoader); ok {
		l.LoadSession(session)
	}
}

func putLen(st store.Store, session string, n int) {
	st.Put("cg:len:"+session, []byte(strconv.Itoa(n)))
}

// storeBoundary is the store-backed twin of modes.Tracker.TurnFrom, for callers without a
// tracker: the key's own record through modes.Boundary, else the parent's (read only), capped at
// n. It reads only; the caller records the key's own length.
func storeBoundary(st store.Store, key, parent string, n int) int {
	if _, ok := st.Get("cg:len:" + key); ok || parent == "" {
		return modes.Boundary(prevLen(st, key), n)
	}
	return min(prevLen(st, parent), n)
}

// inheritKey is the tracker key of the parent thread (thread.Result.InheritsFrom), or "" when the
// request inherits from none. Inherits is set only on a thread's first request, which is the one
// request whose own key has no record yet. The same two values go on Ctx.ThreadParent and
// Ctx.ThreadInherits, so components and this fallback agree on the parent.
func inheritKey(session, parent string, inherits bool) string {
	if inherits {
		return thread.Key(session, parent)
	}
	return ""
}

// peekTTL reads a TTL record without writing it, 0 when there is none.
func peekTTL(st store.Store, key string) time.Duration {
	if st == nil || key == "" {
		return 0
	}
	if b, ok := st.Get(store.TTLPrefix + key); ok {
		if d, err := time.ParseDuration(string(b)); err == nil {
			return d
		}
	}
	return 0
}

// messagesArray is the ONE gate on a body's message array: it must exist and be an array. An
// invalid Result means "no messages", which every caller must treat as a request with nothing to
// derive from.
//
// Shared because two copies of this condition diverged immediately. SessionIDFor originally fell
// back to `input` where BodyOpts required array `messages`, so a body carrying `input` produced a
// session id from one and nothing from the other — and the billed-input record then landed under an
// id no pipeline would ever read. The bug was invisible: both functions were individually
// reasonable.
func messagesArray(body []byte) gjson.Result {
	msgsRaw := gjson.GetBytes(body, "messages")
	if !msgsRaw.Exists() || !msgsRaw.IsArray() {
		return gjson.Result{}
	}
	return msgsRaw
}

// normalizeSessionMessages is shared by the keep-alive touch and observe-mode
// billed-input recorder. Both must derive the same session head as BodyOpts.
func normalizeSessionMessages(provider bschemas.ModelProvider, body []byte) []bschemas.ChatMessage {
	if msgsRaw := messagesArray(body); msgsRaw.Exists() {
		norm, _ := normalize(provider, msgsRaw.Array())
		return norm
	}
	if provider == bschemas.OpenAI {
		norm, _ := normalizeResponses(body)
		return norm
	}
	return nil
}

// NormalizeMessages is normalizeSessionMessages, exported for a caller outside this package
// that needs the SAME normalization BodyOpts itself uses on a raw wire body — the body stash (bodystash.Stash)
// is the first one, which has to derive a cheap identity for a previously-forwarded body in
// order to answer components.PrefixCoverage.CoversSpan with the same message boundaries a
// components/offload caller computed over its own, freshly-normalized request.
func NormalizeMessages(provider bschemas.ModelProvider, body []byte) []bschemas.ChatMessage {
	return normalizeSessionMessages(provider, body)
}

// sessionIDFrom is the ONE derivation of a request's session id, given its normalized messages.
//
// Every checkpoint, cold-cache decision and billed-input figure is keyed by this string, so two
// implementations of it are two different sessions the moment either changes.
func sessionIDFrom(tenant, explicitSess string, body []byte, norm []bschemas.ChatMessage) string {
	sys, firstUser := schema.SessionHead(norm)
	return session.Scoped(tenant, ExplicitSession(explicitSess, body), sys, firstUser)
}

// graceAliasID is the ONE rule for the restart grace's alias id (#766): the id a turn of
// this body runs under when no session header is present — the METADATA session id when
// the body carries one (metadata.user_id / metadata.taskId), else the content hash of the
// head — always derived over the TRANSFORMED body, the same input the pipeline's own turn
// derives its id from. Both sides of the grace resolve it through here: the ask side (the
// alias keys handed to Tracker.TurnFrom) calls it directly, and the record side reaches the
// identical sessionIDFrom(tenant, "", ...) through EnforcedSessionIDFor's empty-explicit-id
// path over the same transform. Two private copies of this rule drifted apart twice (#766
// rounds 3 and 4: the pristine body, then the bare hash); one rule cannot.
func graceAliasID(tenant string, body []byte, norm []bschemas.ChatMessage) string {
	return sessionIDFrom(tenant, "", body, norm)
}

// SessionIDFor derives the session id apply WOULD use for a request, without running a pipeline.
//
// It exists for the response path in OBSERVE mode. There the enforced path never calls BodyOpts at
// all — that is what makes observe's byte-identity guarantee structural — so it has no Trace and no
// session id, and RecordBilledInput had nothing to key on. The consequence was that
// Ctx.PrevBilledInput stayed 0 forever on an observe tenant, FracResolvable read false, and
// summarize's shipped 0.9 default reported window_not_exact on every turn: a permanent zero in the
// one mode whose entire purpose is showing an operator what enforcing WOULD have saved.
//
// It shares BOTH halves with BodyOpts — messagesArray for the gate and sessionIDFrom for the
// derivation — rather than reproducing them. An earlier version claimed that agreement in a comment
// while actually holding a second copy, and the two had already drifted apart on which body shape
// they accepted.
//
// It re-parses the body, so it is for callers with no Trace. A caller holding one uses Trace.Session.
func SessionIDFor(tenant, explicitSess string, provider bschemas.ModelProvider, body []byte) string {
	norm := normalizeSessionMessages(provider, body)
	if len(norm) == 0 {
		return ""
	}
	return sessionIDFrom(tenant, explicitSess, body, norm)
}

// EnforcedSessionIDFor derives the session id BodyOpts will use for this request on an ENFORCED
// path: it runs the same envelope transform first (toolfilter's skills half rewrites the head
// message that the session hash reads), then derives the id exactly as BodyOpts does. A host that
// must write state under the pipeline's session BEFORE the pipeline runs (the proxy's expand
// repair, #175) calls this, so the two cannot disagree. It costs a transform and a re-parse, so
// call it only when there is state to write.
func EnforcedSessionIDFor(pipe *components.Pipeline, tenant, explicitSess, api string, provider bschemas.ModelProvider, bypass bool, body []byte) string {
	if schema.IsResponses(schema.WireFor(string(provider), api)) {
		out, _, _, _, _, _, _ := transformEnvelope(body, pipe, bypass, responsesEnvelopeAdapter{})
		return SessionIDFor(tenant, explicitSess, provider, out)
	}
	out, _, _, _, _, _, _ := transformEnvelope(body, pipe, bypass, chatEnvelopeAdapter{})
	return SessionIDFor(tenant, explicitSess, provider, out)
}

// ProjectFor returns the directory the agent was started in, as stated in the request's own
// prompt, or "" when the request does not state one.
//
// Here rather than in the caller because the normalization it needs — one provider-agnostic
// message slice out of an Anthropic or OpenAI body — is this package's job and is unexported.
// SessionIDFor is the same shape for the same reason, and the two share
// normalizeSessionMessages so that a body shape one accepts is a body shape the other accepts.
//
// It must be given the PRISTINE inbound body. A rewritten transcript may have had the
// environment block compacted out of it, and the project would then flip to unattributed on
// exactly the requests the pipeline acted on — the ones whose cost is most worth attributing.
func ProjectFor(provider bschemas.ModelProvider, body []byte) string {
	norm := normalizeSessionMessages(provider, body)
	if len(norm) == 0 {
		return ""
	}
	return schema.WorkingDirOf(norm)
}

// RecordBilledInput stores the provider's own input-token count for a finished turn, so the NEXT
// turn of the same session can be compared against the model's context window in the units that
// window is stated in. Call it once per response, with fresh + cache-read + cache-write.
//
// EXPORTED, and the only writer, because the read and the write must agree on the key or the
// figure is silently always zero — which reads as "not full" and disables every fraction gate
// that depends on it. The host has to hand back the session id the pipeline itself derived
// (Trace.Session): re-deriving it from the outgoing body would hash a transcript this pipeline
// had just rewritten, producing a different key on exactly the sessions where compaction is
// happening.
//
// A ping must never come through here. Its usage describes a keep-alive touch of the cached
// prefix, not the agent's transcript, and it would understate the fill for a session that is
// merely idle. Only the real request path calls this.
func RecordBilledInput(st store.Store, session string, tokens int64) {
	if st == nil || session == "" || tokens <= 0 {
		return
	}
	st.Put(store.BilledPrefix+session, []byte(strconv.FormatInt(tokens, 10)))
}

// RecordBilledInputThread stores the same figure per thread, for the billed-growth horizon. Call it next
// to RecordBilledInput, with the thread id the request was served under.
func RecordBilledInputThread(st store.Store, session, threadID string, tokens int64) {
	if st == nil || session == "" || tokens <= 0 {
		return
	}
	st.Put(store.BilledThreadPrefix+thread.Key(session, threadID), []byte(strconv.FormatInt(tokens, 10)))
}

// RecordRatioThread stores the request ratio of a finished turn for its thread (#1533): the provider's billed tokens
// of the forwarded text and its bytes (accountant.Ratio.Text). Call it next to RecordBilledInputThread. A turn with
// no ratio writes nothing, and the previous one stays.
func RecordRatioThread(st store.Store, session, threadID string, tokens, bytes int) {
	if st == nil || session == "" || tokens <= 0 || bytes <= 0 {
		return
	}
	st.Put(store.RatioThreadPrefix+thread.Key(session, threadID), []byte(strconv.Itoa(tokens)+":"+strconv.Itoa(bytes)))
}

// prevRatioThread reads back what RecordRatioThread stored, or 0, 0 (unknown).
func prevRatioThread(st store.Store, session, threadID string) (tokens, bytes int) {
	if st == nil {
		return 0, 0
	}
	b, ok := st.Get(store.RatioThreadPrefix + thread.Key(session, threadID))
	if !ok || len(b) == 0 {
		return 0, 0
	}
	t, by, found := strings.Cut(string(b), ":")
	if !found {
		return 0, 0
	}
	tn, err1 := strconv.Atoi(t)
	bn, err2 := strconv.Atoi(by)
	if err1 != nil || err2 != nil || tn <= 0 || bn <= 0 {
		return 0, 0
	}
	return tn, bn
}

// prevBilledInputThread reads back what RecordBilledInputThread stored, or 0 (unknown).
func prevBilledInputThread(st store.Store, session, threadID string) int {
	if st == nil {
		return 0
	}
	b, ok := st.Get(store.BilledThreadPrefix + thread.Key(session, threadID))
	if !ok || len(b) == 0 {
		return 0
	}
	n, err := strconv.Atoi(string(b))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// prevBilledInput reads back what RecordBilledInput stored, or 0 when this session has no earlier
// response — its first turn, an evicted key, or a host that never calls the writer. 0 means
// UNKNOWN, and a component deciding how full the context is must decline rather than read it as
// an empty transcript (see Trigger.FracResolvable).
func prevBilledInput(st store.Store, session string) int {
	if st == nil {
		return 0
	}
	b, ok := st.Get(store.BilledPrefix + session)
	if !ok || len(b) == 0 {
		return 0
	}
	n, err := strconv.Atoi(string(b))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// LastBilledInput is the billed input of the previous finished turn of this thread, else of this session,
// or 0 (unknown). A host calls it BEFORE RecordBilledInput of the current turn (#1629).
func LastBilledInput(st store.Store, session, threadID string) int {
	if n := prevBilledInputThread(st, session, threadID); n > 0 {
		return n
	}
	return prevBilledInput(st, session)
}

// attemptedTokens sums the tokens of the messages an age/supersession offloader
// was allowed to touch this turn (Ctx.TailOnly). With cache-awareness off it is
// the whole request; with it on it is the uncached tail, and the difference is
// what cache safety cost us in foregone compaction.
// attemptedTokens is the eligible denominator: the tokens the depth gate let
// age/supersession offloaders touch on this request. frozen_tokens is the rest — the
// price of cache safety, reported next to its benefit.
//
// It reads the GATE, which means it must read the cold lift too. Ctx.TailOnlyCold lets an
// opted-in component act at any depth once the prompt cache has provably expired, and the
// deterministic offloaders (mask, failed_run, collapse) opt in by default — so on a cold
// turn nothing is frozen for cache safety and counting the prefix as frozen made the
// biggest lever in the system invisible on its own dashboard: 742 `ttl_expiry` requests
// reported 38.4M frozen tokens (90.8% of their context) on turns where there was no cache
// left to protect.
//
// ponytail: reads Ctx.ColdCache rather than asking each component whether it opted in. A
// deployment that sets `cold_cache: false` on every offloader therefore over-reports
// `attempted` (under-reports `frozen`) on cold turns only. Plumb the pipeline's resolved
// opt-in set into Ctx if that config ever needs an exact number.
func attemptedTokens(norm []bschemas.ChatMessage, c *components.Ctx) int {
	n := 0
	for i := range norm {
		if c.TailOnlyCold(i, c.ColdCache) {
			n += schema.TextTokens(schema.MessageText(norm[i]))
		}
	}
	return n
}

// Change is one rewritten message, captured for the CONTEXT_GURU_DUMP trace and
// for the dashboard's before/after diff view, so a human can see exactly what
// context-guru did to the wire.
type Change struct {
	Path         string `json:"path"`
	BeforeTokens int    `json:"before_tokens"`
	AfterTokens  int    `json:"after_tokens"`
	Before       string `json:"before"`
	After        string `json:"after"`
	// Components names which components rewrote this message, IN THE ORDER THEY
	// TOUCHED IT. A LIST, not a single id, and that is not a hedge: several components
	// routinely rewrite the same message in sequence (a reformatter then an offloader),
	// and the before/after pair here is their cumulative result — a single field would
	// have to name a winner and would be wrong for every other toucher.
	//
	// A REVERTED component is absent. The pipeline only records indices for a run that
	// survived its guards (see components.runOne), so a component rolled back by an
	// error, a panic, or the never-worse rule is never credited with the change.
	Components []string `json:"components,omitempty"`
}

// TraceTextCap bounds Change.Before/After — the copy of the text that goes into a trace
// or a dashboard row. It is NOT a cap on the message: the pipeline rewrote the whole
// thing, and BeforeTokens/AfterTokens are counted on the FULL string, so a Change can
// legitimately report 2,658 tokens next to 4,000 bytes of text. clip() appends a visible
// "…[+N bytes]" so a reader is told, and the original is recoverable through the expand
// tool when the after-text carries a <<cg:HASH>> marker.
//
// It is exported because it is the cap that actually binds. apply is an importable
// library — the bifrost plugin embeds it and has its own reason to bound trace size — so
// an embedder that stores these rows must be able to report the EFFECTIVE limit rather
// than assert its own, larger one. dash does exactly that for content_cap_bytes.
const TraceTextCap = 4000

func mkChange(path, before, after string, comps []string) Change {
	return Change{
		Path: path, BeforeTokens: schema.TextTokens(before), AfterTokens: schema.TextTokens(after),
		Before: clip(before, TraceTextCap), After: clip(after, TraceTextCap), Components: comps,
	}
}

// touchedBy inverts the run report into "normalized message index -> the components
// that changed it, in pipeline order". Report.ChangedIdx is already computed by the
// pipeline for the discard attribution, so this costs one pass over indices that
// already exist — no extra comparison of message text on the hot path.
func touchedBy(rr *components.RunReport) map[int][]string {
	if rr == nil {
		return nil
	}
	var out map[int][]string
	for _, rep := range rr.Components {
		for _, i := range rep.ChangedIdx {
			if out == nil {
				out = map[int][]string{}
			}
			out[i] = append(out[i], rep.Component)
		}
	}
	return out
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// truncate on a rune boundary so the trace stays valid UTF-8
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…[+" + strconv.Itoa(len(s)-n) + " bytes]"
}

var dumpPath = os.Getenv("CONTEXT_GURU_DUMP")

// dumpChanges appends one JSON line describing this request's rewrites.
func dumpChanges(session string, changes []Change) {
	f, err := os.OpenFile(dumpPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	before, after := 0, 0
	for _, c := range changes {
		before += c.BeforeTokens
		after += c.AfterTokens
	}
	rec := map[string]any{
		"session": session, "n_changed": len(changes),
		"tokens_before": before, "tokens_after": after, "saved": before - after,
		"changes": changes,
	}
	if b, err := json.Marshal(rec); err == nil {
		f.Write(append(b, '\n'))
	}
}

// normalize builds the message slice the pipeline runs on plus a write-back slot
// per message. For OpenAI (and any non-Anthropic dialect) every message maps
// 1:1 to a whole-message slot — the request is already in the shape components
// expect. For Anthropic, a user message that holds a `tool_result` block is
// walked block by block: each `tool_result` with string content becomes a
// synthetic role=tool message with a text-field write-back slot, and each
// sibling top-level TEXT block (mid-turn user text, a system reminder, a task
// or teammate notification, …) becomes a synthetic read-only role=user message
// — both in the SAME order they appear in the body (#457). Any other sibling
// block kind (image, …) is skipped and left for the raw body to carry verbatim,
// as before. A user message with no `tool_result` at all is untouched by any of
// this and falls through to the ordinary whole-message slot below.
func normalize(provider bschemas.ModelProvider, arr []gjson.Result) (norm []bschemas.ChatMessage, slots []slot) {
	for i, m := range arr {
		if provider == bschemas.Anthropic &&
			m.Get("role").String() == string(bschemas.ChatMessageRoleUser) {
			// Fetched once, not twice (IsArray, then Array): every Get re-scans the whole
			// message, and these messages carry the real tool_result payloads (tens of KB).
			blocks := m.Get("content")
			handled := false
			// IsArray stays a guard, not just a shape hint: Array() on a bare object
			// would yield that object as element 0 and mint a `content.0.content`
			// write-back path the body has no such index for.
			blks := []gjson.Result(nil)
			if blocks.IsArray() {
				blks = blocks.Array()
			}
			// A plain text (or text-array) user message, with no tool_result anywhere in
			// it, is untouched by any of this and falls through to the ordinary
			// whole-message slot below — exactly as before #457. Checked up front, rather
			// than inferred from `handled` after the fact, so a sibling TEXT block never
			// gets a slot of its own unless this message actually earns the special
			// handling by also carrying a tool_result (the thing #457 is about).
			hasToolResult := false
			for _, blk := range blks {
				if blk.Get("type").String() == "tool_result" {
					hasToolResult = true
					break
				}
			}
			addSibling := func(text string, b int) {
				handled = true
				sm := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleUser}
				schema.SetMessageText(&sm, text)
				pre, _ := json.Marshal(sm)
				norm = append(norm, sm)
				slots = append(slots, slot{
					kind:    anthropicSiblingText,
					path:    "messages." + strconv.Itoa(i) + ".content." + strconv.Itoa(b) + ".text",
					preText: text, pre: pre, raw: m.Raw,
				})
			}
			if hasToolResult {
				for b, blk := range blks {
					switch blk.Get("type").String() {
					case "tool_result":
						add := func(text, path string) {
							handled = true
							out, tail := splitTrailingReminders(text)
							tm := toolMessage(out, blk.Get("tool_use_id").String())
							pre, _ := json.Marshal(tm)
							norm = append(norm, tm)
							slots = append(slots, slot{
								kind: anthropicToolText, path: path, preText: text, tail: tail, pre: pre, raw: m.Raw,
							})
						}
						base := "messages." + strconv.Itoa(i) + ".content." + strconv.Itoa(b) + ".content"
						content := blk.Get("content")
						if content.Type == gjson.String {
							add(content.String(), base)
							continue
						}
						// The Messages API also permits an ARRAY of content blocks, and many clients
						// emit that shape. Extract each TEXT block as its own synthetic tool message
						// with a write-back slot one level deeper — otherwise the whole message fell
						// to the whole-message slot, which bifrost cannot model, and 100% of that
						// request's tool output was silently uncompactable. Non-text blocks (images,
						// …) are skipped and left in the body untouched: never lose one.
						if content.IsArray() {
							for k, cb := range content.Array() {
								if cb.Get("type").String() != "text" || cb.Get("text").Type != gjson.String {
									continue
								}
								add(cb.Get("text").String(), base+"."+strconv.Itoa(k)+".text")
							}
						}
					case "text":
						// A sibling of the tool_result(s) above or below it in this same message
						// (#457): the mid-turn text Claude Code appends next to a tool_result block.
						if txt := blk.Get("text"); txt.Type == gjson.String {
							addSibling(txt.String(), b)
						}
					default:
						// images and other block kinds: left in the body untouched, as before.
					}
				}
			}
			if handled {
				continue // this user message contributed its tool_result/sibling blocks; body carries the rest
			}
		}
		// Default: whole-message slot. Unmarshal via bifrost, keeping the raw bytes for
		// the (lazy) lossless check.
		//
		// UnmarshalJSON is called DIRECTLY rather than through encoding/json.Unmarshal:
		// bifrost's ChatMessage implements json.Unmarshaler, so encoding/json's only
		// contribution is a full checkValid re-scan of bytes gjson has already parsed —
		// ~40% of the unmarshal cost, and a third of it on the biggest messages in the
		// request. A malformed message still fails (sonic reports it) and is still left in
		// the body untouched.
		var cm bschemas.ChatMessage
		if err := cm.UnmarshalJSON([]byte(m.Raw)); err != nil {
			continue // unparseable message — leave it in the body untouched
		}
		attachToolUse(&cm, m)
		preMarshal, _ := json.Marshal(cm)
		norm = append(norm, cm)
		slots = append(slots, slot{
			kind: wholeMessage,
			path: "messages." + strconv.Itoa(i),
			pre:  preMarshal,
			raw:  m.Raw,
		})
	}
	return norm, slots
}

// attachToolUse lifts an Anthropic assistant turn's `tool_use` blocks into bifrost's
// OpenAI-shaped ToolCalls, so the normalized transcript exposes WHICH tool produced
// each tool_result in both dialects (schema.ToolCalls pairs them by id).
//
// It is needed because bifrost's chat schema does not model `tool_use`: unmarshalling
// `{"type":"tool_use","id":…,"name":…,"input":{…}}` keeps the block's TYPE and drops
// its id, name and input entirely. Every capture of real Claude Code traffic is this
// dialect, so without the lift a command-keyed filter would only ever fire on
// OpenAI-shaped requests.
//
// Purely additive to the NORMALIZED view: the raw body is untouched, and a message
// that no component changes is still emitted from its original bytes (the writeback
// compares the post-pipeline marshal against slot.pre, which is taken after this
// runs). Such a message is already not round-trip-lossless — the dropped tool_use
// fields are why — so this changes no writeback decision.
func attachToolUse(cm *bschemas.ChatMessage, m gjson.Result) {
	if cm.Role != bschemas.ChatMessageRoleAssistant {
		return
	}
	content := m.Get("content")
	if !content.IsArray() {
		return
	}
	var calls []bschemas.ChatAssistantMessageToolCall
	for _, blk := range content.Array() {
		if blk.Get("type").String() != "tool_use" {
			continue
		}
		id, name := blk.Get("id").String(), blk.Get("name").String()
		fn := bschemas.ChatAssistantMessageToolCallFunction{Arguments: blk.Get("input").Raw}
		if name != "" {
			fn.Name = &name
		}
		call := bschemas.ChatAssistantMessageToolCall{Index: uint16(len(calls)), Function: fn}
		if id != "" {
			call.ID = &id
		}
		calls = append(calls, call)
	}
	if len(calls) == 0 {
		return
	}
	if cm.ChatAssistantMessage == nil {
		cm.ChatAssistantMessage = &bschemas.ChatAssistantMessage{}
	}
	cm.ChatAssistantMessage.ToolCalls = append(cm.ChatAssistantMessage.ToolCalls, calls...)
}

// toolMessage builds a synthetic OpenAI-shaped tool message from an Anthropic
// tool_result so the (provider-agnostic) components can process it.
func toolMessage(text, toolUseID string) bschemas.ChatMessage {
	m := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleTool}
	schema.SetMessageText(&m, text)
	if toolUseID != "" {
		id := toolUseID
		m.ChatToolMessage = &bschemas.ChatToolMessage{ToolCallID: &id}
	}
	return m
}

// jsonEqual reports whether two JSON documents are semantically equal (ignoring
// key order and whitespace). Used to decide whether bifrost's schema round-trips
// a message without dropping fields.
func jsonEqual(a, b []byte) bool {
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

// rebuildCountChanged reconstructs the messages array after a component changed
// the message count. Each output message that byte-matches a pre-pipeline
// normalized message (a survivor) is emitted as its ORIGINAL body raw bytes
// (byte-lossless); genuinely new messages (the summary) are marshaled fresh.
// Fail-open (returns body,false) if any survivor can't be mapped to the body.
func rebuildCountChanged(body []byte, orig []gjson.Result, slots []slot, out []bschemas.ChatMessage) ([]byte, bool) {
	// The rebuild emits ONLY slot-mapped messages, so a body message normalize skipped
	// (unparseable — it has no slot) would be silently DELETED from the forwarded
	// request. Deleting a message is an ALTERED request, not a fail-open one, so decline
	// the rebuild entirely and let the caller forward the original.
	covered := map[int]bool{}
	for _, s := range slots {
		if bi, _, ok := splitSlotPath(s.path); ok {
			covered[bi] = true
		}
	}
	if len(covered) != len(orig) {
		return body, false
	}
	// A RETAINED TOOL MESSAGE WHOSE TEXT A COMPONENT REWROTE, which byte-matching cannot see.
	//
	// Anthropic has no tool role: a synthetic role=tool message is this package's internal
	// representation of a tool_result content block. The loop below matches survivors by BYTES, so
	// a tool message that some component rewrote (format compacting indented JSON, extract_llm
	// reducing a retained output) no longer matches its pre-image, falls through to the
	// "new message" branch, and is marshaled from the bifrost struct — putting `"role":"tool"` on
	// the wire, which the provider rejects outright:
	//
	//	400 messages: Unexpected role "tool". Allowed roles are "user" or "assistant."
	//
	// It needs TWO components in one turn, which is why it went unseen: one to change the count so
	// this rebuild runs at all, and one to rewrite a tool message the first one kept. Observed as a
	// real 400 on a live session.
	//
	// Fixed the same way the equal-count path already handles tool text: write the new text into
	// the body's tool_result block, so the rebuild only ever decides WHICH messages to keep and
	// never how to serialize one. Then match those messages by tool_call_id rather than by bytes,
	// since their text may now legitimately differ from the pre-image. Doing only the second half
	// would emit the original bytes and silently discard the compaction.
	if nb, no, ok := writeBackToolText(body, orig, slots, out); ok {
		body, orig = nb, no
	}
	used := make([]bool, len(slots))
	// toolSlotByID indexes the tool-text slots so a rewritten tool message can still be
	// recognised as a survivor. Built once; the matching loop is already O(out × slots).
	toolSlotByID := map[string]int{}
	for k := range slots {
		if slots[k].kind != anthropicToolText {
			continue
		}
		if id := toolCallIDAt(orig, slots[k]); id != "" {
			toolSlotByID[id] = k
		}
	}
	// keptWireOf is the wire message a kept tool message names, by its tool_call_id. A text block that sits
	// beside a tool_result in one wire message has the same bytes on every turn ("continue"), so matching
	// it by bytes alone takes the first turn's slot, which a splice may have removed. It would emit that
	// turn's wire message, with its orphan tool_result, and leave the survivor's message out (#910).
	// A sibling text is therefore matched to a slot of the wire message that its ADJACENT kept tool message
	// names. Nothing else uses this preference: a standalone message (a wholeMessage slot) has the same
	// bytes as a sibling text, and giving it the sibling's wire would put a tool_result before its tool_use.
	keptWireOf := func(i int) (int, bool) {
		if i < 0 || i >= len(out) {
			return 0, false
		}
		m := out[i]
		if m.Role != bschemas.ChatMessageRoleTool || m.ChatToolMessage == nil || m.ChatToolMessage.ToolCallID == nil {
			return 0, false
		}
		k, ok := toolSlotByID[*m.ChatToolMessage.ToolCallID]
		if !ok {
			return 0, false
		}
		bi, _, ok := splitSlotPath(slots[k].path)
		return bi, ok
	}
	// byteMatch[i] is the slot that kept message i matches by bytes, or -1 when no slot matches (a tool message, matched by
	// its tool_call_id below, or a new message such as the summary). It is chosen from the END of
	// the transcript back, each message taking the LAST unused slot with the same bytes at or before the
	// body index of the kept message after it. A kept message therefore maps to the latest identical body
	// message, never to an early removed one with the same bytes, and the kept order is the original
	// order (#1179). Normalization drops a thinking block's signature, so such copies are common. A
	// message with no slot in that range takes the last slot overall, and wireOrderValid refuses a
	// rebuild that this breaks.
	byteMatch := make([]int, len(out))
	{
		taken := make([]bool, len(slots))
		bound := len(orig)
		for i := len(out) - 1; i >= 0; i-- {
			byteMatch[i] = -1
			if out[i].Role == bschemas.ChatMessageRoleTool && out[i].ChatToolMessage != nil &&
				out[i].ChatToolMessage.ToolCallID != nil {
				if k, ok := toolSlotByID[*out[i].ChatToolMessage.ToolCallID]; ok && !taken[k] {
					taken[k] = true // matched by id in the loop below; it only sets the bound here
					if bi, _, ok := splitSlotPath(slots[k].path); ok {
						bound = bi
					}
					continue
				}
			}
			mb, err := json.Marshal(out[i])
			if err != nil {
				return body, false
			}
			// The wire messages of the kept tool messages next to this one: a sibling text sits before or
			// after the tool_result block of its own wire message.
			prevWire, hasPrev := keptWireOf(i - 1)
			nextWire, hasNext := keptWireOf(i + 1)
			inRange, inRangeWhole, sibling, anyK := -1, -1, -1, -1
			for k := range slots {
				if taken[k] || !bytes.Equal(mb, slots[k].pre) {
					continue
				}
				bi, _, ok := splitSlotPath(slots[k].path)
				if !ok {
					continue
				}
				anyK = k
				if bi > bound {
					continue
				}
				inRange = k
				if slots[k].kind == wholeMessage {
					inRangeWhole = k
				}
				if slots[k].kind == anthropicSiblingText && ((hasPrev && bi == prevWire) || (hasNext && bi == nextWire)) {
					sibling = k // the sibling text of the kept tool message beside it
				}
			}
			// Without a tool message beside it, a message is a standalone one: it takes a whole-message
			// slot. A sibling text slot would emit the wire message of a tool_result, which has the
			// same bytes as the text beside it (#910).
			k := sibling
			if k < 0 {
				k = inRangeWhole
			}
			if k < 0 {
				k = inRange
			}
			if k < 0 {
				k = anyK
			}
			if k < 0 {
				continue
			}
			byteMatch[i] = k
			taken[k] = true
			if bi, _, ok := splitSlotPath(slots[k].path); ok {
				bound = bi
			}
		}
	}
	var parts [][]byte
	// emitted guards against emitting one body message TWICE: several normalized
	// messages can share a body index (an Anthropic user message with several
	// tool_result blocks), and a count-changing component may leave them
	// non-contiguous — which duplicated the raw message, and with it its tool_use_id.
	emitted := map[int]bool{}
	var order []int // the body index of each kept message, in emitted order
	for i := range out {
		mb, err := json.Marshal(out[i])
		if err != nil {
			return body, false
		}
		matched := -1
		// A synthetic tool message is identified by its tool_call_id, not its bytes: the text
		// may have been rewritten (and written back into the body just above), and the id is
		// what pairing actually depends on.
		if out[i].Role == bschemas.ChatMessageRoleTool && out[i].ChatToolMessage != nil &&
			out[i].ChatToolMessage.ToolCallID != nil {
			if k, ok := toolSlotByID[*out[i].ChatToolMessage.ToolCallID]; ok && !used[k] {
				matched = k
			}
		}
		if matched < 0 {
			matched = byteMatch[i]
		}
		if matched < 0 {
			parts = append(parts, mb) // new message (e.g. the summary) — fresh, lossless (plain text)
			continue
		}
		used[matched] = true
		bi, _, ok := splitSlotPath(slots[matched].path)
		if !ok || bi < 0 || bi >= len(orig) {
			return body, false
		}
		if emitted[bi] {
			continue // several normalized messages share one body message — emit it once
		}
		emitted[bi] = true
		parts = append(parts, []byte(orig[bi].Raw))
		order = append(order, bi)
	}
	// Defence in depth: a matching mistake must never reach the provider as an invalid body.
	if !wireOrderValid(orig, order) {
		slog.Warn("context-guru: rebuilt messages break the wire order; forwarding the original", "kept", order)
		return body, false
	}
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, p := range parts {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(p)
	}
	buf.WriteByte(']')
	res, err := sjson.SetRawBytes(body, "messages", buf.Bytes())
	if err != nil {
		return body, false
	}
	return res, true
}

// wireOrderValid checks the kept body messages of a rebuild, in emitted order. Two rules must hold.
// The kept messages keep their original relative order. A message that holds a tool_result does not
// come before the message that holds its tool_use. If a rule fails, the caller forwards the original.
func wireOrderValid(orig []gjson.Result, order []int) bool {
	useAt := map[string]int{} // tool_use id -> position in order of the message that holds it
	for pos, bi := range order {
		if pos > 0 && bi <= order[pos-1] {
			return false
		}
		for _, blk := range orig[bi].Get("content").Array() {
			if blk.Get("type").String() == "tool_use" {
				useAt[blk.Get("id").String()] = pos
			}
		}
	}
	// A tool_result is checked against the use in the ORIGINAL body, so a use that was removed is not blamed here.
	origUse := map[string]int{}
	for bi := range orig {
		for _, blk := range orig[bi].Get("content").Array() {
			if blk.Get("type").String() == "tool_use" {
				origUse[blk.Get("id").String()] = bi
			}
		}
	}
	for pos, bi := range order {
		for _, blk := range orig[bi].Get("content").Array() {
			if blk.Get("type").String() != "tool_result" {
				continue
			}
			id := blk.Get("tool_use_id").String()
			if u, ok := origUse[id]; ok && u >= bi {
				continue // the original body already had this order; not our change
			}
			if up, ok := useAt[id]; ok && up >= pos {
				return false
			}
		}
	}
	return true
}

// toolCallIDAt reads the tool_use_id of the tool_result block a tool-text slot points at.
// The slot path is "messages.<i>.content.<b>.content", so the block is its parent.
func toolCallIDAt(orig []gjson.Result, s slot) string {
	bi, rel, ok := splitSlotPath(s.path)
	if !ok || bi < 0 || bi >= len(orig) {
		return ""
	}
	blk := strings.TrimSuffix(rel, ".content")
	if blk == rel { // not a tool-text path
		return ""
	}
	return orig[bi].Get(blk + ".tool_use_id").String()
}

// writeBackToolText splices rewritten tool-output text into the body's tool_result blocks before
// the count-change rebuild reads them, so a retained-but-rewritten tool message can be emitted
// from body bytes (role intact) instead of marshaled from the bifrost struct (role leaked).
//
// This is deliberately the SAME shape of edit the equal-count path makes — only the block's
// `content` string changes, so the rest of the message stays byte-identical — and it is why the
// rebuild can keep the rule "decide which messages to keep, never how to serialize one".
//
// Returns ok=false when nothing needed writing, so the caller keeps its original slices and no
// body copy is made on the common path.
func writeBackToolText(body []byte, orig []gjson.Result, slots []slot,
	out []bschemas.ChatMessage) ([]byte, []gjson.Result, bool) {
	byID := map[string]int{}
	for k := range slots {
		if slots[k].kind != anthropicToolText {
			continue
		}
		if id := toolCallIDAt(orig, slots[k]); id != "" {
			byID[id] = k
		}
	}
	var wrote bool
	for i := range out {
		if out[i].Role != bschemas.ChatMessageRoleTool || out[i].ChatToolMessage == nil ||
			out[i].ChatToolMessage.ToolCallID == nil {
			continue
		}
		k, ok := byID[*out[i].ChatToolMessage.ToolCallID]
		if !ok {
			continue
		}
		txt := slots[k].writeTail(schema.MessageText(out[i]))
		if txt == slots[k].preText {
			continue // unchanged; the original bytes already carry it
		}
		nb, err := sjson.SetBytes(body, slots[k].path, txt)
		if err != nil {
			return nil, nil, false // fail open: leave the body alone
		}
		body, wrote = nb, true
	}
	if !wrote {
		return nil, nil, false
	}
	return body, gjson.GetBytes(body, "messages").Array(), true
}

// splitSlotPath splits a slot path into the body message index and the remainder of
// the path RELATIVE to that message: "messages.3.content.2.content" -> 3,
// "content.2.content". A whole-message slot has an empty remainder.
func splitSlotPath(path string) (idx int, rel string, ok bool) {
	s, found := strings.CutPrefix(path, "messages.")
	if !found {
		return 0, "", false
	}
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		s, rel = s[:dot], s[dot+1:]
	}
	i, err := strconv.Atoi(s)
	if err != nil {
		return 0, "", false
	}
	return i, rel, true
}

// rawLen is the wire length of message i of msgs, for wireSizes.
func rawLen(msgs []gjson.Result) func(i int) (int, bool) {
	return func(i int) (int, bool) {
		if i < 0 || i >= len(msgs) {
			return 0, false
		}
		return len(msgs[i].Raw), true
	}
}

// rawTotal is the wire length of every message of msgs.
func rawTotal(msgs []gjson.Result) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Raw)
	}
	return n
}

// wireGroups builds components.Ctx.WireGroup (#457): for each slot, the wire (body) message
// index its path names — i.e. the thing that must never be split by a span boundary. A
// wholeMessage slot's path is always "messages.<i>" for a DISTINCT i (one wholeMessage slot per
// body message), so it is automatically its own group; an anthropicToolText or
// anthropicSiblingText slot's path names the SHARED body message several of them were
// extracted from, which is exactly the grouping summarizeSpan needs. Returns nil (meaning "no
// grouping, nothing to align") if any slot's path doesn't parse — fail open, never guess.
func wireGroups(slots []slot) []int {
	groups := make([]int, len(slots))
	for i, s := range slots {
		bi, ok := accwire.Messages.WireIndex(s.path)
		if !ok {
			return nil
		}
		groups[i] = bi
	}
	return groups
}

// spliceMessages rebuilds body with each edited message's bytes swapped in at that
// message's exact byte span, in a single pass.
//
// This replaces one sjson.SetBytes over the WHOLE body per changed message. That was
// O(k * body): sjson allocates and copies the entire request for every write, so 30
// rewritten tool outputs on a 600 KB body copied ~18 MB to produce one 600 KB result.
//
// The output is byte-identical to those sequential writes, not merely equivalent JSON,
// because sjson's splice is purely local: appendRawPaths (sjson@v1.2.5) emits
// json[:res.Index], then recurses into that subtree's own Raw, then appends
// json[res.Index+len(res.Raw):]. Editing a message's bytes and putting them back at the
// message's span therefore produces the same bytes as editing at "messages.<i>.<rest>"
// on the whole body. Everything outside the edited spans — key order, whitespace, every
// untouched message — is copied verbatim, which is what invariant I1 (unmodified
// messages keep their original bytes) requires.
//
// gjson documents Index as "index of raw value in original json, zero means index
// unknown", and it is relative to whatever json the Result was parsed from. So the span
// is never trusted on its word: the body's own bytes at that span must equal the
// message's Raw, or we decline (ok=false) and the caller forwards the original request.
func spliceMessages(body []byte, msgs []gjson.Result, edits map[int][]byte) ([]byte, bool) {
	idx := slices.Sorted(maps.Keys(edits))
	out := make([]byte, 0, len(body))
	prev := 0
	for _, i := range idx {
		if i < 0 || i >= len(msgs) {
			return nil, false
		}
		m := msgs[i]
		start := m.Index
		end := start + len(m.Raw)
		// start <= prev also rejects an unset (0) Index and any overlap, so the spans are
		// strictly increasing and disjoint — the messages array is walked once.
		if start <= prev || end > len(body) || string(body[start:end]) != m.Raw {
			return nil, false
		}
		out = append(out, body[prev:start]...)
		out = append(out, edits[i]...)
		prev = end
	}
	return append(out, body[prev:]...), true
}

// finishRestore inserts the plan's restored copies into res.Body. If they cannot be inserted, the
// pipeline's output cannot be forwarded either: it compacted the originals on the promise of a
// copy. So it falls back to fallback, the body before the pipeline, which carries every original in
// full at its own position.
func finishRestore(res Result, plan restorePlan, wire string, fallback []byte, client []gjson.Result, dryRun bool) Result {
	if len(plan) == 0 {
		return res
	}
	pre := gjson.GetBytes(res.Body, expand.MessagesField(wire)).Array()
	at := plan.positions(pre, client)
	nb, tokens, ok := plan.insertAt(wire, res.Body, at)
	if !ok {
		// The fallback forwards the pre-pipeline body: no pipeline operation describes it, and nothing
		// was compacted on the wire. The tail mark, added afterwards in BodyOpts, is reported there.
		res.Trace.OpsDropped += len(res.Trace.Ops)
		res.Trace.Ops = nil
		if res.Trace.Run != nil {
			res.Trace.Run.TokensAfter = res.Trace.Run.TokensBefore
		}
		res.Body, res.Changed = fallback, true
		return res
	}
	res.Body, res.Changed = nb, true
	res.Restored, res.RestoredTokens = len(plan), tokens
	// The pipeline's token counts stop before the copies, so a saving read off them would credit
	// the compaction of an output that is back on the wire in full (#481).
	if res.Trace.Run != nil {
		res.Trace.Run.TokensAfter += tokens
	}
	// The pipeline's operations stay valid: the library maps their positions through the copies'
	// splices, which come last in pipeline order. If a copy cannot be placed, none can be trusted.
	ro, placed := plan.ops(at, gjson.GetBytes(nb, expand.MessagesField(wire)).Array(), dryRun)
	if !placed {
		// Unlike the fallback above, the compaction and the copies are on the wire here, so the report
		// (only the tail mark, added later in BodyOpts) is incomplete and OpsDropped says so.
		res.Trace.OpsDropped += len(res.Trace.Ops)
		res.Trace.Ops = nil
		return res
	}
	res.Trace.Ops = append(res.Trace.Ops, ro...)
	return res
}
