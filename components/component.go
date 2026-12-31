// Package components defines context-guru's component model: the abstract API
// every context-engineering operation implements, the per-component report used
// for metrics, the runtime context handed to each component, and the pipeline
// that stacks them in configured order.
//
// The API is split by lossiness (design D3, after headroom's Rust traits) so
// reversibility is type-enforced:
//
//   - Reformat: lossless repack (re-encode, skeletonize, add cache_control).
//     No information leaves the wire, so nothing needs stashing.
//   - Offload: drops bytes and MUST return a non-optional cache_key proving it
//     stashed the original in the Store — you cannot compile an Offload that
//     silently loses data.
//
// The pipeline is fail-open (any error/panic reverts that component), applies a
// never-worse guard (a component that grows the request is reverted), and emits
// one Report per component.
package components

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

// Component is the common surface: identity + a per-request enable check.
type Component interface {
	Name() string
	Enabled(*Ctx) bool
}

// Reformat is a lossless component: it repacks the request denser in place and
// loses no information. Examples: format re-encode, code skeleton, cache_control
// injection.
type Reformat interface {
	Component
	Reformat(req *schemas.BifrostChatRequest, rep *Report, c *Ctx) error
}

// Offload is a lossy-but-reversible component: it drops bytes from the wire and
// returns the cache_keys under which it stashed the originals (via c.Store) —
// one per offloaded item. If it shrinks the request but returns no keys, the
// pipeline treats it as a failed offload and reverts (you cannot silently lose
// data) — UNLESS it set rep.Irreversible, the deliberate lossy drop a non-`full`
// marker_mode makes (summary/off: no stash, no restoration). Returning no keys
// AND leaving the request unchanged is a legitimate no-op (set rep.Skipped).
// Examples: collapse, dedup, cmdfilter, extract, smartcrush.
type Offload interface {
	Component
	Offload(req *schemas.BifrostChatRequest, rep *Report, c *Ctx) (cacheKeys []string, err error)
}

// Optional capability interfaces a component MAY also implement.

// Configurable receives its typed config block from the registry/loader.
type Configurable interface {
	Configure(raw []byte) error
}

// NeedsModel is implemented by components that call an LLM (extract's code/rlm
// strategies, summarize). A component that needs a model but finds none
// available (Ctx.Model.For returns nil) MUST degrade gracefully — fall back to a
// deterministic path or no-op — never fail the request.
type NeedsModel interface {
	NeedsModel() bool
}

// Model is the minimal LLM surface a component may call: one prompt in, text
// out. internal/cheapmodel's Anthropic and OpenAI clients implement it.
type Model interface {
	Complete(ctx context.Context, prompt string) (string, error)
}

// Remodeler is an optional interface on a Model: the same endpoint and the same credential,
// pointed at a DIFFERENT model id. It exists for one measured reason.
//
// The incoming-source client is the proxied request's own model, which for a coding agent is a
// frontier model. Compaction on a frontier model cannot pay: measured on a real Claude Code
// session through the hosted service, a cold-cache sweep cut the provider bill by $0.63 and
// spent $1.25 of opus doing it — net MINUS $0.62. The same work on a cheap model is roughly an
// order of magnitude less on the call side, which is the difference between a component that
// pays and one that does not.
//
// The static ("config") source cannot supply that cheap model on a multi-tenant deployment,
// because there the operator will not spend its own credential on a tenant's traffic. So the
// remaining honest option is the tenant's OWN credential and upstream with a cheaper model id
// on it, which is exactly what this returns.
type Remodeler interface {
	AsModel(id string) Model
}

// Budgeter is an optional interface on a Model: the same endpoint, the same credential and the same
// model id, with a larger REPLY budget.
//
// It exists because a truncated reply is the worst outcome available — full price, zero result — and
// it is indistinguishable from a model declining to act. MEASURED (`659e7a6`): the batched
// adjudication arm had 24 of 34 replies unparseable, and the cause was the client's default output
// budget, not the prompt. A verdict array over a dozen items, each carrying an obligation label and a
// verbatim quote, is simply long; a request model running adaptive thinking spends part of the budget
// before emitting any text at all. The array was cut mid-flight, the parse failed, and the caller
// changed nothing — misread as "the model declined" for three iterations.
//
// Why an interface rather than raising cheapmodel.DefaultMaxTokens: the budget a caller needs is a
// property of what it ASKS FOR, not of the endpoint. A one-tool-output compaction reply and a
// twelve-verdict array are different lengths, and raising the shared default would move both.
//
// Output tokens bill as generated, not as budgeted, so a raised ceiling costs nothing until used.
// Optional, and callers must fall back to the client as-is: a Model implementation that does not
// support it still works, it just keeps its own budget.
type Budgeter interface {
	WithMaxTokens(n int) Model
}

// PrefixUsage reports what one PrefixAsk cost, straight from the provider's usage block. It exists
// because the whole point of a prefix ask is the cache READ, and a cache read that silently is not
// happening looks identical to one that is — except on the bill.
//
// RETURNED rather than merely recorded, and that is the load-bearing part of this type. A caller
// whose entire justification is the cache read has to be able to gate on whether the read happened,
// which a metrics counter cannot support.
type PrefixUsage struct {
	CacheRead  int
	CacheWrite int
	// CacheWrite1h is the SUBSET of CacheWrite the provider billed at the one-hour write
	// premium rather than the default five-minute rate — never an addition to CacheWrite. Kept
	// in the same position as cheapmodel.PrefixUsage's own field of the same name: proxy/
	// prefixask.go converts directly between the two types, which Go only permits when every
	// field name, type and order matches.
	CacheWrite1h int
	Fresh        int
	Output       int
	// ViaTool records that the answer arrived as a tool_use for the proxy's own structured-answer
	// tool rather than as reply TEXT. Reported for the same reason CacheRead is: a caller that
	// declares a verdict tool in order to get a schema-shaped answer cannot otherwise tell whether it
	// got one. A sweep whose tool is never used and a sweep that works look IDENTICAL in every other
	// counter -- both return parsed verdicts and real savings -- because the prose parser accepts
	// both. Measured: a review of PR #137 found 0 of 5 live asks using the declared tool while every
	// verdict arrived through the text path, and no counter in this repo could show that.
	ViaTool bool
	// OtherTool is the name of the first tool call in the reply that is NOT the declared
	// verdict tool, or "" when there was none. Kept in the same position as
	// cheapmodel.PrefixUsage's own field of the same name -- see that field's doc comment for why
	// it exists (context-guru#164).
	OtherTool string
	// Blocks is the reply's content block types, each qualified by name for a tool call (for example
	// "thinking,text,tool_use:Bash"). WIRE order for the Anthropic and Responses paths; the Chat
	// path lists its tool calls first, then its message, regardless of wire order. Kept in the same
	// position as cheapmodel.PrefixUsage's own field of the same name.
	Blocks string
}

// PrefixAsker completes `ask` as a trailing user message appended to the EXACT body this session
// sent upstream on the PREVIOUS turn.
//
// WHY THE PREVIOUS TURN'S SENT BODY AND NOT THE INCOMING ONE. The provider's prompt cache was
// populated by what context-guru emitted, which is the COMPACTED form. The incoming body is
// uncompacted, so it diverges from the cached bytes at the first thing any component removed, and
// everything after that point is a miss. Appending to the bytes actually sent is the only
// construction that reliably reads the cache — measured at 19,595 read against 0 created.
//
// THE CONSEQUENCE, stated here rather than left to be rediscovered: the ask sees the transcript as of
// the PREVIOUS turn, so the newest tool output is invisible to it. That is acceptable for the
// judgement this serves — the missing part is tail content, which has had no turns in which to be
// superseded and would be kept anyway — and it has the side benefit of keeping a large model call off
// the agent's critical path.
//
// nil when the host cannot support it: no asker exists for the route's wire (Anthropic, Responses and
// Chat Completions have one), no incoming client, or the feature switched off. A first turn with no
// stashed body yet is not nil: Ask returns ErrNoPrefix. A caller must decide for itself what nil means;
// see extract_llm_sweep, which DECLINES rather than falling back, because the fallback is the cost the
// mechanism exists to avoid.
//
// session is the THREAD key, thread.Key(Ctx.Session, Ctx.Thread) (#423): the host stashes each
// thread's last body apart, because each thread is its own conversation. Pass Ctx.Session alone
// and a subagent's question is answered against the main thread's transcript.
type PrefixAsker interface {
	Ask(ctx context.Context, session, ask string) (reply string, usage PrefixUsage, err error)
}

// SpanHash is a stable content hash of a normalized message span, shared by every caller that
// needs to tell whether two slices of a transcript are the same conversation. Exported so a
// PrefixCoverage implementation living outside this package (the host's own stash) can compute
// the identical hash a components/offload caller computes over its own span, without either
// package importing the other.
//
// Hashes each message in its canonical form (schema.CanonicalMessage, #783): cache_control
// removed, and a list of one plain text block read as its string. Neither is anything the model
// reads. A client that moves the cache marker to the newest message every turn (Claude Code
// does) must not change this hash: that false mismatch sent cache_aware_summarizer's
// stale-prefix guard into declining every commission at small keep_last_turns values (PR #402
// re-review). The same holds for a client that sends one message as a block on one request and
// as a string on the next.
//
// A hash stored by an earlier version is compared with SpanHashMatches, not with ==.
func SpanHash(msgs []schemas.ChatMessage) string {
	return spanHash(msgs, schema.CanonicalMessage)
}

// LegacySpanHash is SpanHash as it was before #783: cache_control removed, and nothing else. A
// message that never carried a list of one plain text block hashes the same under both. It
// exists only so a hash stored before the upgrade still matches (see SpanHashMatches).
func LegacySpanHash(msgs []schemas.ChatMessage) string {
	return spanHash(msgs, legacyStripCacheControl)
}

// LegacySpanHashes returns the hashes the rule before #783 may have stored for a span that is
// msgs under the canonical rule. The old rule told a string from a one-text-block list, so one
// canonical span has several old hashes. Three are tried:
//
//   - msgs as they are: a message stored as a block is still a block, or was always a string.
//   - msgs with the LAST message's string content written as one text block: a checkpoint
//     whose span held the then-newest message (keep_last_turns: 0). Claude Code sends that
//     message as a block with cache_control on that turn, and as a string on every later one.
//   - msgs with every string content written as one text block.
//
// Each one is the same span under the canonical rule, so none accepts a span SpanHash rejects.
func LegacySpanHashes(msgs []schemas.ChatMessage) []string {
	out := []string{LegacySpanHash(msgs)}
	if n := len(msgs); n > 0 && isStringContent(msgs[n-1]) {
		last := append(append([]schemas.ChatMessage(nil), msgs[:n-1]...), asTextBlock(msgs[n-1]))
		out = append(out, LegacySpanHash(last))
	}
	all := make([]schemas.ChatMessage, len(msgs))
	flipped := 0
	for i := range msgs {
		all[i] = msgs[i]
		if isStringContent(msgs[i]) {
			all[i] = asTextBlock(msgs[i])
			flipped++
		}
	}
	if flipped > 1 || (flipped == 1 && !isStringContent(msgs[len(msgs)-1])) {
		out = append(out, LegacySpanHash(all))
	}
	return out
}

func isStringContent(m schemas.ChatMessage) bool {
	return m.Content != nil && m.Content.ContentStr != nil
}

// asTextBlock returns a copy of m with its string content written as one text block.
func asTextBlock(m schemas.ChatMessage) schemas.ChatMessage {
	text := *m.Content.ContentStr
	m.Content = &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
		{Type: schemas.ChatContentBlockTypeText, Text: &text}}}
	return m
}

// SpanHashMatches reports whether msgs hash to want, under SpanHash or under one of
// LegacySpanHashes. Every hash a caller compares against a STORED value goes through here: a
// checkpoint written before #783 over a span with a one-text-block message must not read as a
// different conversation once after the upgrade. The fallback never accepts a span SpanHash
// would reject: every form it tries is the same span under the canonical rule.
func SpanHashMatches(msgs []schemas.ChatMessage, want string) bool {
	if SpanHash(msgs) == want {
		return true
	}
	for _, h := range LegacySpanHashes(msgs) {
		if h == want {
			return true
		}
	}
	return false
}

func spanHash(msgs []schemas.ChatMessage, canon func(schemas.ChatMessage) schemas.ChatMessage) string {
	h := sha256.New()
	for i := range msgs {
		b, _ := json.Marshal(canon(msgs[i]))
		h.Write(b)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// legacyStripCacheControl returns a shallow copy of m with every content block's CacheControl
// cleared: the canonical form before #783. It copies rather than mutates, as
// schema.CanonicalMessage does.
func legacyStripCacheControl(m schemas.ChatMessage) schemas.ChatMessage {
	if m.Content == nil || len(m.Content.ContentBlocks) == 0 {
		return m
	}
	marked := false
	for i := range m.Content.ContentBlocks {
		if m.Content.ContentBlocks[i].CacheControl != nil {
			marked = true
			break
		}
	}
	if !marked {
		return m
	}
	content := *m.Content
	content.ContentBlocks = make([]schemas.ChatContentBlock, len(m.Content.ContentBlocks))
	copy(content.ContentBlocks, m.Content.ContentBlocks)
	for i := range content.ContentBlocks {
		content.ContentBlocks[i].CacheControl = nil
	}
	m.Content = &content
	return m
}

// PrefixCoverage, when a PrefixAsker also implements it, answers whether the body it would
// append `ask` to actually covers a given prefix of the conversation: the first `count`
// normalized messages, content-hashed with SpanHash to `hash`. A PrefixAsker that does not
// implement this interface is assumed to always cover — a caller MAY skip the check rather
// than refuse an asker it cannot verify, since that is what every caller did before this
// interface existed.
//
// WHY THIS EXISTS: the host's stash holds the LAST body forwarded for a session, which Ask
// appends to on the theory that it is the current transcript. That theory breaks when the
// stash declines to hold a body (too large, see bodystash.DefaultMaxBody) and keeps an
// OLDER one instead — Ask then silently answers from a transcript that does not include
// everything the caller is about to claim its checkpoint covers. CoversSpan lets the caller
// catch that BEFORE paying for the call, by checking the stash's actual coverage against the
// span it is about to commission a summary for.
type PrefixCoverage interface {
	CoversSpan(session string, count int, hash string) bool
}

// PrefixCoveredAsker, when a PrefixAsker also implements it, checks coverage and asks on ONE
// snapshot of the stash. PrefixCoverage.CoversSpan followed by Ask reads the stash twice: when the
// call runs detached, the thread's next request can replace the stashed body between the two
// reads, and the ask then goes out over a body the check never approved. AskCovered returns
// ErrStalePrefix when the snapshot does not cover the first `count` normalized messages hashed to
// `hash`, ErrNoPrefix when nothing is stashed, and otherwise asks on exactly the body it checked.
type PrefixCoveredAsker interface {
	AskCovered(ctx context.Context, session string, count int, hash, ask string) (string, PrefixUsage, error)
}

// PrefixReadAsker, when a PrefixAsker also implements it, asks over ONE snapshot of the stash and also
// returns the text of the messages the model read in that snapshot. The sweep checks a judge's quote
// against that text, because that is what the model was shown. The ping registry's snapshot is one
// request newer, so a quote taken from the newest message there is real but not in what the model read.
// count < 0 skips the coverage check; count >= 0 behaves as in PrefixCoveredAsker. The text is only used
// to count fabricated quotes. It never decides a drop.
type PrefixReadAsker interface {
	AskRead(ctx context.Context, session string, count int, hash, ask string) (reply string, usage PrefixUsage, read string, err error)
}

// ErrNoPrefix is what Ask returns on the FIRST turn of a session: nothing has been forwarded yet, so
// there is no cached prefix to append to.
//
// Declared here rather than in the host so a component can tell it apart from a transport failure
// without string matching. The distinction is worth a sentinel because the two mean opposite things to
// an operator: "there was nothing to read yet", which every session does once and which needs no
// attention, against "the read failed", which does.
var ErrNoPrefix = errNoPrefix{}

type errNoPrefix struct{}

func (errNoPrefix) Error() string { return "no stashed prefix for this session" }

// ErrStalePrefix is what a caller should treat an attempted PrefixAsk as having returned when it
// checks PrefixCoverage.CoversSpan itself and finds the stash does not (or no longer) cover the
// span it is about to claim as summarized — see cache_aware_summarizer's own call closure for the
// PrefixAsk path, which checks CoversSpan immediately before calling Ask and substitutes this for
// the call entirely rather than paying for an answer it would then have to discard. Declared
// alongside ErrNoPrefix and distinct from it for the same reason the two have different counters:
// one means "nothing stashed yet" (every session's first turn, routine), the other means
// "something IS stashed and it is not enough of the right thing" (caught before paying for it).
var ErrStalePrefix = errStalePrefix{}

type errStalePrefix struct{}

func (errStalePrefix) Error() string { return "stashed prefix does not cover the span to summarize" }

// ErrCoordsShifted is what a caller should treat an attempted PrefixAsk as having returned when
// an earlier component in the pipeline changed the MESSAGE COUNT, so the span the caller wanted
// to verify against the host's stash cannot be located at all: rawSpanForHash reports !ok and
// there is no slice of either coordinate system safe to compare. Kept apart from
// ErrStalePrefix for the same reason the two have different counters: the stash itself can be
// perfectly current here — the pipeline geometry moved, not the data — and on a `high` or
// `xhigh` pipeline, where `summarize` runs before the later guards and compacts, this is the
// expected decline on every turn rather than a defect in the stash.
var ErrCoordsShifted = errCoordsShifted{}

type errCoordsShifted struct{}

func (errCoordsShifted) Error() string {
	return "an earlier component changed the message count, so the stashed span cannot be located"
}

// MessagesModel is an OPTIONAL capability on a Model: a client that can send a full
// message ARRAY rather than one flattened prompt string. Components detect it by type
// assertion and must degrade gracefully when a client does not implement it.
//
// IT EXISTS FOR CACHE-REUSE COMPACTION, and the reason is arithmetic. A summarizer that
// builds a fresh prompt ("summarize this trajectory: {text}") shares no prefix with the
// conversation it is summarizing, so the call pays full prefill on every token — measured
// at ~57k prompt tokens per call on a 50-task SWE-bench arm. A summarizer that sends the
// conversation ITSELF plus a short trailing instruction reuses the prefix the agent's own
// turn just cached, and pays prefill only on the appended suffix.
//
// That is the shape Anthropic's own caching guidance prescribes for exactly this case:
// "Fork operations must reuse the parent's exact prefix. Side computations (summarization,
// compaction, sub-agents) often spin up a separate API call. If the fork rebuilds system /
// tools / model with any difference, it misses the parent's cache entirely."
//
// system is the parent request's system prompt, passed verbatim so the fork's prefix can
// match the parent's. "" means send no system block — which is what a component on
// Anthropic-shaped traffic must do, because the top-level `system` field is not part of
// the messages array and the pipeline never sees it (see Ctx: there is no System field to
// read). On that path the shared prefix therefore starts after the system block, and the
// saving is correspondingly smaller. Measure it; do not assume it.
type MessagesModel interface {
	CompleteMessages(ctx context.Context, system string, msgs []schemas.ChatMessage) (string, error)
}

// ModelSpec carries the LLM clients a NeedsModel component may use, resolved per
// request by the host adapter. Incoming is the proxied request's own model +
// credentials (nil when unavailable, e.g. a sidecar-plugin host); Static is a
// configured cheap model (nil when none is configured). A component selects one
// by its own `model.source` config via For.
type ModelSpec struct {
	Incoming Model
	Static   Model
}

// For returns the client the component's configured source asks for: "config" ->
// the static cheap model; anything else ("incoming"/unset) -> the incoming model,
// falling back to the static one when there is no incoming client. Returns nil
// when nothing is available, and the caller must degrade gracefully.
// ForModel is For plus an optional model-id override: when id is set and the selected client
// can be re-pointed, the returned client talks to id instead of its own model. An id the
// client cannot honour is ignored rather than fatal — the component still runs, on the model
// it would have used anyway, and the caller sees that in the recorded model name.
func (m ModelSpec) ForModel(source, id string) Model {
	c, _ := m.ForModelSource(source, id)
	return c
}

// ForModelSource is ForModel plus the source actually used — see ForSource.
func (m ModelSpec) ForModelSource(source, id string) (Model, string) {
	c, used := m.ForSource(source)
	if id == "" || c == nil {
		return c, used
	}
	if r, ok := c.(Remodeler); ok {
		if swapped := r.AsModel(id); swapped != nil {
			return swapped, used
		}
	}
	return c, used
}

func (m ModelSpec) For(source string) Model {
	c, _ := m.ForSource(source)
	return c
}

// ForSource is For, plus the source that was ACTUALLY used. It exists because the fallback
// below is silent and the substitution is not cosmetic: `source: incoming` means "spend on the
// model and credential the caller is already paying for", and falling back to the static one
// spends a DIFFERENT credential on a DIFFERENT model. A component that cannot tell the
// difference cannot report it, and an operator reading `model.source: incoming` in their config
// has no way to learn that none of their calls went there.
//
// Cost a real investigation: a local run's extraction calls failed authentication, and because
// the fallback is invisible there was no way to tell whether the caller's credential or the
// operator's static one was being presented. Callers should record `used` (extract_llm gates on
// it) rather than assume the configured source is the one that ran.
func (m ModelSpec) ForSource(source string) (c Model, used string) {
	if source == "config" {
		return m.Static, "config"
	}
	if m.Incoming != nil {
		return m.Incoming, "incoming"
	}
	return m.Static, "config"
}

// Mode is context-guru's operating mode for one request. The host sets it explicitly
// (proxy Options / config `mode:`); it is NEVER inferred.
//
//	ModeSync    — compact inline; the caller waits and the compacted request is sent.
//	              The default, byte-identical to pre-mode behavior.
//	ModeObserve — the pipeline runs on a copy whose output is discarded. The agent
//	              receives the untouched original; results land in a strictly separate
//	              (hypothetical) metric namespace.
//
// An async mode — deferring compaction off the request path — is designed and
// implemented on a separate branch (#31/#35), held back because its measured benefit
// collapsed once the expensive component stopped running on caching backends. Mode is a
// closed set here so an unknown value fails loudly rather than silently meaning sync.
type Mode string

// The operating modes. See Mode.
const (
	ModeSync    Mode = "sync"
	ModeObserve Mode = "observe"
)

// ParseMode validates a configured mode string; empty means sync.
func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case "", ModeSync:
		return ModeSync, nil
	case ModeObserve:
		return ModeObserve, nil
	}
	return ModeSync, fmt.Errorf("mode must be sync|observe, got %q", s)
}

// CutFracProvider is implemented by a component that cuts the conversation when billed input reaches a
// fraction of the window: cache_aware_summarizer and summarize (their trigger's min_request_frac). The
// pipeline asks each once, before any component runs, and hands the SMALLEST positive value to every
// component as Ctx.CutFrac, so the warm sweep can estimate how many turns are left before the conversation is cut
// (#491) without reaching into a sibling component. 0 means "no fraction".
type CutFracProvider interface {
	CutFrac() float64
}

// Ctx is the per-request runtime handed to every component.
type Ctx struct {
	// OnSpliceInput, when set, is called once by the pipeline for a component that replaced a run of messages (a
	// summary), before the pipeline goes on. at is the req.Input index where the run starts. removed are the messages of
	// the run as the component READ them, after every earlier component. The slice is the pipeline's own: the hook reads
	// it at once and keeps no reference. A host uses it to fingerprint what the splice read (accountant#200).
	OnSpliceInput func(at int, removed []schemas.ChatMessage)
	Ctx           context.Context
	Session       string
	// RequestID is the host's id for this request ("" when the host has none). A component copies it into
	// ModelCall.ParentRequestID of each call it starts, also a call that ends after the request. It is an
	// opaque id: no component reads it for a decision.
	RequestID string
	// Thread is the thread of the session this request belongs to (main agent, a subagent, a
	// fork): "" for the primary thread. A component that keeps per-CONVERSATION state between
	// requests, outside the Store's session keys, keys it by thread.Key(Session, Thread) — each
	// thread is its own conversation with its own provider cache entry. See thread.
	Thread string
	// ThreadInherits says this request starts a NEW thread that continues another thread's prefix
	// (a Claude Code side request, a fork), and ThreadParent names that thread: "" with
	// ThreadInherits true means the parent is the primary (main) thread. Package thread sets it
	// only on the FIRST request of a new thread, the one request whose own per-thread state is
	// still empty, so a component may fall back to thread.Key(Session, ThreadParent) there and
	// nowhere else. apply's cached boundary does exactly that (modes.Tracker.TurnFrom).
	ThreadParent   string
	ThreadInherits bool
	// DeclaresTools says the request declares tools: the metadata package thread uses to tell the
	// main agent (and a fork of it) from a tool-less side request (a title, a quota check, an
	// end-of-turn note). cache_aware_summarizer and summarize use it to decide whether a new
	// inheriting thread keeps a copy of its parent's checkpoint (see offload.adoptParentCheckpoint).
	DeclaresTools bool
	// ClientCompaction says this request is the client's own compaction request (agent.IsClientCompaction:
	// the client's mark, then the prompt match). The request asks the model for a summary of the whole
	// conversation, and the client then replaces its history with that summary, so the next request
	// shares no prefix with this one. A component that would pay for work on this transcript (a summary
	// call, a keep-alive candidate) has no use for the result. apply sets it, from the request body and
	// the Client in apply.Opts, so every host that calls apply gets it. false is "not a compaction, or
	// unknown": the component keeps today's behavior (a host with no body, such as the bifrost adapter).
	ClientCompaction bool
	Store            store.Store
	// DisallowCountChange prevents transcript-restructuring components from
	// running when a host cannot safely write their output back to its wire shape.
	DisallowCountChange bool
	// Restored maps the content key (extract.ContentKey) of each expanded original that the host
	// re-inserts this turn as a separate message at a fixed anchor, to that original's marker id
	// (`expand.fixed_restore`, #407). For those, kept-verbatim no longer applies: the compacted
	// bytes at the original position are replayed exactly as before the expand, so nothing inside
	// the cached prefix changes, and the model reads the content from the inserted copy instead.
	// Nil (the default, and whenever the anchor cannot be honoured) is today's behaviour.
	Restored map[string]string
	// CacheAnchorToolID is set by a component that SPLICED the transcript (cache_aware_summarizer,
	// #723): the tool_call_id of the last tool_result it kept verbatim after the summary. The host's
	// count-changing rebuild writes one cache_control breakpoint onto that block in the raw body,
	// when the provider's 4-breakpoint cap leaves room. Without it, the history after a splice is
	// text turns only, and a provider entry that ends at a text turn is never read by the next
	// request, so every turn after a splice re-writes the whole kept history. "" = no anchor.
	CacheAnchorToolID string
	// NoCacheBreakpoint is true when the backend takes no explicit cache breakpoint (OpenAI and
	// Gemini shaped wires cache an implicit prefix). The host cannot write the CacheAnchorToolID
	// mark there, so a summary span has no reason to stop before the last tool exchange (#730).
	// False (the default) keeps the retreat.
	NoCacheBreakpoint bool
	// AllowSummarySpan is supplied by a wire adapter when only some normalized
	// spans can be rebuilt without dropping opaque provider state. Nil means the
	// ordinary Chat/Anthropic adapter has no extra restriction.
	AllowSummarySpan func(start, end int) bool
	// SummaryStashPayload lets an adapter preserve exact provider wire items in
	// the expand stash when normalized ChatMessages omit opaque fields. Nil uses
	// the ordinary normalized-message JSON payload.
	SummaryStashPayload func(start, end int, span []schemas.ChatMessage) ([]byte, error)
	Model               ModelSpec
	// Bypass short-circuits the whole pipeline (x-context-guru-bypass header).
	Bypass bool
	// CtxWindow is the model's max input tokens for THIS request, resolved by the
	// host (dynamically, via internal/modelinfo). 0 = unknown, in which case
	// fraction-based Trigger thresholds are ignored and only absolutes apply. Stored
	// as a resolved int so Trigger stays a pure, network-free, unit-testable function.
	CtxWindow int
	// CtxWindowExact says CtxWindow is a figure published for THIS model, not a family
	// guess. It matters because ok=true from the resolver is not the same as right: the
	// substring table of last resort answers 200,000 for every Opus, and LiteLLM publishes
	// those at 1,000,000. A fraction resolved against the guess fires five times too early.
	//
	// A per-item FLOOR may act on a guess — too small a window merely raises the floor. A
	// decision about how FULL the context is may not, and Trigger declines rather than
	// guessing (see Trigger.CacheAllows). Zero value is false, so a Ctx built without it
	// fails closed for the fraction and unchanged for everything else.
	CtxWindowExact bool
	// PrevBilledInput is the provider's own input-token count for this session's PREVIOUS turn
	// — fresh input + cache reads + cache writes — or 0 when this session has no earlier
	// response to read (its first turn, a lost store key, or a host that does not record it).
	//
	// It is the ONLY figure on this Ctx that can be compared against CtxWindow, and that is
	// why it exists. schema.MessagesTokens counts message TEXT only: no system prompt, no tool
	// declarations, no JSON envelope. A context window is stated in the units the provider
	// bills, which include all of those. Measured on this deployment's uncompacted traffic the
	// two differ by a median 3.38x (p25 2.43, p90 6.80 — dash/overview.go's
	// EstimatorDivergence, computed over requests where nothing was compacted, so the two are
	// describing the same prompt). Testing `MessagesTokens >= 0.9 * window` therefore waits for
	// roughly three times a 1M window's worth of transcript and never becomes true: the
	// provider rejects the request, or the client compacts, long before the gate opens. That is
	// not a rounding error, it is a gate that silently never fires.
	//
	// One turn stale by construction — it is written from a response and read on the next
	// request. Not an approximation to apologize for: a transcript only grows, so the previous
	// turn is a sound lower bound on this one, and a size gate that opens one turn late is the
	// harmless direction. A component must treat 0 as UNKNOWN and decline a fill decision, the
	// same rule CtxWindowExact carries, for the same reason.
	PrevBilledInput int
	// PrevBilledInputThread is PrevBilledInput for THIS request's thread only: the billed input of the
	// previous turn of the same thread, or 0 when the thread has none (unknown). A session holds the main
	// agent, subagents and side requests, and PrevBilledInput is whichever answered last. Use this one for
	// every question about THIS transcript: how full it is (the window-fraction trigger, Trigger.Fires) and
	// how it GROWS (the billed-growth horizon). PrevBilledInput describes no single transcript, so do not
	// use it to ask how full this request's context is (#1183).
	PrevBilledInputThread int
	// PrevRatioTokens and PrevRatioBytes are the request ratio of the previous turn of THIS thread (#1533): the
	// provider's billed tokens of the forwarded text, and the bytes of that text (accountant.Ratio.Text). Both are 0
	// when the thread has none (unknown), when its last turn was capped, or on a host that does not record it. 0 is
	// UNKNOWN: a component keeps its own answer, as for PrevBilledInputThread.
	PrevRatioTokens, PrevRatioBytes int
	// CacheAware is true when this request goes to a prompt-caching backend and the
	// pipeline should avoid mutating already-cached content. When true, supersession/
	// age-based offloaders (failed_run, mask, collapse) must restrict their
	// mutations to the uncached tail (message index > MaxCachedIdx) so they don't
	// invalidate the provider's KV cache at a full→collapsed transition. Deterministic
	// tail/in-place offloaders (dedup, cmdfilter, extract) are already byte-stable on
	// the unchanged prefix and ignore this. False = legacy compact-everything.
	CacheAware bool
	// ColdCache is true when this session has been idle longer than the provider's prompt
	// cache TTL, so the cached prefix CacheAware exists to protect is certainly gone.
	//
	// It is INFORMATION, not a global lifting of the tail gate: the gate stays where it is
	// and each component opts in. mask, failed_run and collapse opt in BY DEFAULT since
	// 2026-08 (their replacements are pure functions of (content, config), which is what
	// makes a decision taken at depth re-derivable on every later warm turn); readlifecycle
	// and skeleton do not, because theirs are not. `cold_cache: false` restores the gate per
	// component. See coldCacheDefault in components/offload for the measurement that flipped
	// it — 90.8% of the context was being frozen on turns whose cache had already expired.
	//
	// False means "warm, or unknown". A new session, an evicted tracker entry and the first
	// turn after a restart all read false: acting on a fabricated idle time would invalidate
	// a live cache, which costs a full cache-write of the suffix at 1.25x the fresh rate.
	ColdCache bool
	// ModelName is the id of the model this request targets, so a component that reuses it
	// (model.source: incoming, the default for the LLM components) can say WHICH model it
	// called instead of recording an empty string.
	ModelName string
	// SelfRates are the per-token rates for the model a component would call itself — the
	// incoming model's, since that is what `source: incoming` uses. Zero when unknown.
	SelfRates TokenRates
	// RatesFor resolves the operator's rate card for ANY model id, not just the incoming
	// one. nil, or a zero return, means "not on the card" and the component must fall back.
	//
	// It exists because a component that names its own cheap model (`model.model:
	// claude-haiku-4-5`) could not price it: SelfRates covers the request's model and nothing
	// reached the host's price table, so the economic gate spent against the built-in haiku
	// LIST rates while the dashboard priced the same call from the operator's card. MEASURED
	// on this deployment: `cheap_model_price_unconfigured` was recorded on 1,770 of 1,770
	// requests, so every allow/suppress decision in the window was made against the wrong
	// card, and the same 93 calls were booked at $0.7946 in extraction_calls.cost_usd against
	// $0.6039 in requests.cg_llm_cost_usd — 32% apart, for one set of calls. Two numbers for
	// one invoice is not a rounding difference; it is a component and a dashboard disagreeing
	// about whether a configuration pays.
	RatesFor func(model string) TokenRates
	// IdleMs is how long this session was idle before this request, in milliseconds. Carried
	// alongside ColdCache so a component can demand MORE idle time than the provider TTL implies,
	// and so the figure can be reported rather than re-derived.
	//
	// NEGATIVE MEANS UNKNOWN — there is no previous turn on record, or the clock went backwards.
	// ZERO MEANS ZERO IDLE, which is a positive fact about the warmest possible cache.
	//
	// The distinction is load-bearing and it was missing. IdleMs used to be 0 for both, so
	// CacheRemaining reported "cannot tell" for a request that arrived in the same millisecond as
	// the previous one — and CachePhase turned that into Unknown, which the compaction gate
	// PERMITS. A live run reached it with nothing exotic: four concurrent requests on one session,
	// which any agent issuing parallel sub-requests does routinely, produced 13 of 26 turns
	// classified Unknown over an 8-message live cached prefix. A turn with genuinely zero idle is
	// the warmest cache there can be and must classify as Warm, not as "no information".
	//
	// Writers must therefore initialise this to -1, not 0, when they have no previous timestamp.
	IdleMs int64
	// CompactionPoint is C: the provider-billed input at which the CONVERSATION'S OWN compaction
	// mechanism acts — the largest prompt that mechanism allows before it rewrites the transcript.
	// 0 = unknown, and a caller must then fall back to CtxWindow.
	//
	// IT IS THE DENOMINATOR THE FILL FRACTION BELONGS OVER, not the model window, and that is the
	// argument for this whole component: compacting just before the conversation's own mechanism
	// would have acted captures the saving of a large prefix going cold and costs no accuracy that
	// was not already going to be lost — because a compaction was going to happen there anyway.
	// Comparing against the window is only correct when C equals the window.
	//
	// Measured in the same units as PrevBilledInput and CtxWindow: provider-billed input. Never the
	// client's own token count, which for one real request read ~168,000 where the provider billed
	// 199,184 — the same event in a different ruler. See compactionpoint.
	CompactionPoint int
	// CompactionPointSource says where CompactionPoint came from: observed on real traffic, assumed
	// from reported behaviour, set by the user's own client setting ("configured"), the client's own verified default ("client_default"), stated by the operator per model ("operator"), or fallen back to the window. Carried so a decision made on a guess
	// is distinguishable from one made on a measurement — the discipline CtxWindowExact keeps.
	CompactionPointSource string
	// MaxCachedIdx is the highest req.Input index considered already committed to the
	// provider cache (the messages present on the previous turn of this session).
	// -1 = unknown/first turn/cache off ⇒ no tail restriction. Only meaningful when
	// CacheAware is true.
	MaxCachedIdx int
	// RawInput is the normalized message array AS APPLY HANDED IT TO THE PIPELINE, before any
	// component — including the first one configured — ran. apply sets it once, from a shallow
	// copy taken before Pipeline.Run starts, so a later component's in-place rewrite (SetMessageText
	// replaces the Content pointer; it never mutates a message this slice still points at) cannot
	// change what RawInput reports.
	//
	// It exists for a stale-prefix guard that must hash the SAME span the host's prefix stash
	// recorded (the body stash's (bodystash.Stash) preBody, via components.PrefixCoverage.CoversSpan). That stash is
	// keyed on apply's own pre-pipeline body, in RAW coordinates — MaxCachedIdx is in those same
	// coordinates. req.Input, read at a component's OWN position in the pipeline, is for every
	// component but the first already the OUTPUT of every earlier one: a prior Reformat/Offload
	// (textclean, format, dedup, cmdfilter, …) can rewrite a message inside the cached span on
	// every turn, so hashing req.Input there and comparing against the raw stash disagrees even
	// though the stash is exactly right (PR #431 round 1 review). Hash RawInput[:n], never
	// req.Input[:n], for any guard whose other side is a pre-pipeline stash.
	//
	// apply sets it on every route (Messages and Responses). It is nil only for a Ctx built
	// directly, as most component unit tests do. A guard then falls back to req.Input
	// (offload.rawSpanForHash), which is correct only when no component runs before the guarded
	// one. So every host path that builds a Ctx for a real request must set this field.
	//
	// A component BEFORE the guarded one that changes the MESSAGE COUNT (summarize, a
	// count-changing extract path) shifts req.Input's indices out of RawInput's coordinates even
	// though both are non-nil; a guard must therefore also decline whenever len(req.Input) at its
	// own position differs from len(RawInput), rather than hash the wrong span under a matching
	// nil-ness check alone.
	RawInput []schemas.ChatMessage
	// CutFrac is the smallest trigger fraction of the window at which a component of THIS pipeline cuts
	// the conversation (CutFracProvider), or 0 when none does. Set by Pipeline.Run before any
	// component runs. The cache-rewrite horizon (and the warm sweep's) reads it to estimate the turns left
	// before the cut. A summarizer's min/max_request_tokens gates can cut earlier than this fraction
	// says, so the horizon can be an overestimate.
	CutFrac float64
	// WireGroup names, for each req.Input index, the ORIGINAL wire message it came from (#457).
	// On Anthropic traffic several normalized messages can share one wire message — a
	// tool_result's synthetic role=tool message and a sibling text block beside it (mid-turn
	// user text, a system reminder, a task/teammate notification) — and a span boundary that
	// landed between them would ask the count-changing rebuild to keep half of one wire message
	// and summarize the other half, which it cannot represent. summarizeSpan's groups parameter
	// uses this to push a boundary candidate out to the nearest WIRE-message edge instead.
	//
	// Nil (OpenAI-shaped traffic, and a Ctx built directly as most component unit tests do) means
	// every normalized message already is its own wire message, so no boundary can ever split
	// one — summarizeSpan treats a nil/length-mismatched groups slice as "nothing to align".
	// apply sets it in the SAME coordinates as RawInput (pre-pipeline), for the same reason: a
	// value computed against req.Input at a later component's own position would already be
	// shifted by any earlier count-changing component.
	WireGroup []int
	// PrefixAsk, when non-nil, lets a component put a question to the request's own model with the
	// previous turn's SENT body as the prefix, so the provider reads its prompt cache instead of
	// being re-sent the transcript. See PrefixAsker for why that body and not the incoming one.
	//
	// HOST CONTRACT: a host that sets this must stash each request's forwarded body when its
	// upstream answers, then call offload.ResolveDeferredCacheAwareSummary(session, thread) when
	// the request ends. cache_aware_summarizer holds a prefix-ask commission until then, so it
	// reads that request's body and not the previous one (#722). It must also call
	// offload.ResolveWarmQuestion(session, thread, forwarded, cacheRead) when the request ends: the
	// sweep's warm question runs from it, and it drops the copy kept for that question (#1193).
	PrefixAsk PrefixAsker
	// CanSweepAtPing, when non-nil, reports whether the sweep can ask its question at a keep-alive ping
	// of THIS request's thread: the policy is on, the kill switch is off, an audit sink exists, and the
	// provider supports the question (Anthropic only). It is NOT "the keeper pings this thread": the
	// keeper also pings OpenAI threads, and this is false for them. A component that prepares
	// something for a ping (extract_llm_sweep's question) registers for the ping only when it returns
	// true, so a thread that will never get that question keeps nothing for a ping. nil => false: a host
	// with no keep-alive leaves it unset. (extract_llm_sweep with warm on keeps a copy for its warm
	// question alone, only while that question is due; no ping reads it.)
	CanSweepAtPing func() bool
	// CacheTTLMs is a known cache lifetime in milliseconds: Anthropic's explicit
	// expiry tier or GPT-5.6+'s documented 30-minute minimum. The latter has
	// CacheTTLMinimum set, because OpenAI may retain the entry longer. 0 means unknown.
	//
	// Carried alongside IdleMs and ColdCache so a component can reason about where in the cache's
	// LIFETIME this turn falls, not merely whether the entry is already gone. extract_llm_sweep
	// needs exactly that: a prefix ask must read a cache that still EXISTS, while rewriting deep
	// history wants one that is nearly worthless — which is a window before expiry, not after it.
	CacheTTLMs int64
	// CacheTTLMinimum means CacheTTLMs is a guaranteed minimum, not a known
	// expiry. GPT-5.6+ entries may outlive their default 30-minute guarantee;
	// after that point their phase is Unknown, never Cold by arithmetic alone.
	CacheTTLMinimum bool
	// FilterStats receives cmdfilter's per-filter ledger (which command families pay
	// off, and which output shapes matched nothing). nil = not recording.
	//
	// Read it through Stats(), never directly: in observe mode nothing is forwarded, so
	// recording into an enforced-namespace field would report savings that never happened.
	FilterStats FilterStatsSink
	// ExistingBreakpoints is how many prompt-cache breakpoints the RAW request already
	// carries, counted across `system`, `tools` and `messages` — which is what the
	// provider's cap of four applies to. A component that spends breakpoint slots must
	// budget against this number rather than what it can see in Input, for two reasons
	// measured on real Claude Code traffic: 2 of its 3 breakpoints live in the
	// top-level `system` array, which components never see at all, and the third sits
	// on a `tool_result` block whose mark the host's own normalize step drops. Both
	// were invisible, so the budget came out as 3 free slots when only 1 was free —
	// enough to put 6 on the wire and take a 400 (issue #32). The host fills it from
	// the raw body; 0 means "unknown, fall back to what you can see".
	ExistingBreakpoints int
	// Mode is the operating mode this request runs under. Components that behave
	// differently off the request path read this rather than inferring anything.
	Mode Mode
	// ToolSchema says the host already stripped JSON-Schema annotation keywords from
	// the top-level `tools` array for this request. Only `toolschema` reads it, and
	// only to report itself honestly.
	ToolSchema bool
	// FilteredDecls is how many tool/MCP declarations the host dropped from `tools` on
	// this request under the account's opt-in removal list. Set for the same reason
	// ToolSchema is: `tools` is a top-level field no component can see, so toolfilter
	// would otherwise report itself as skipped on every request where it just acted.
	FilteredDecls int
}

// effMode is Ctx.Mode with the zero value normalized to sync, so a Ctx built by older
// code (or a test) reports the default rather than an empty mode string.
func (c *Ctx) effMode() Mode {
	if c == nil || c.Mode == "" {
		return ModeSync
	}
	return c.Mode
}

// FilterStatsSink records cmdfilter's per-filter/per-family ledger. metrics.Aggregator
// implements it; the pipeline depends only on this interface. Implementations must be
// safe for concurrent use.
type FilterStatsSink interface {
	// FilterAct notes one applied filter: its family (builds/tests/iac/pkg/net/...),
	// its name, the content key (so a compaction re-sent verbatim next turn is counted
	// once), and the tokens saved.
	FilterAct(family, filter, contentKey string, saved int)
	// FilterMiss notes a selector that matched no filter — the ledger that says which
	// filter is worth writing next (after rtk's parse_failures table).
	FilterMiss(selector string)
}

// TailOnly reports whether a supersession/age-based offloader may mutate the message
// at index i without risking the provider's cached prefix. When cache-awareness is
// off or the boundary is unknown, every index is fair game (legacy behavior).
func (c *Ctx) TailOnly(i int) bool {
	if c == nil || !c.CacheAware || c.MaxCachedIdx < 0 {
		return true
	}
	return i > c.MaxCachedIdx
}

// TailOnlyCold is TailOnly with the depth restriction lifted on a turn whose prompt cache
// is provably gone (ColdCache), for a component that opted in.
//
// The opt-in is per component. It defaults ON for the three whose replacement is a pure
// function of (content, config) — mask, failed_run, collapse — and OFF for the two whose is
// not. When ColdCache is right there is no prefix to disturb, so acting at depth is free by
// construction; when it is WRONG the component flips content the provider is still holding
// and forces a cache-write of the whole suffix at 1.25x the fresh rate, where a missed cold
// turn only forgoes a saving. That asymmetry is why the DETECTION is conservative rather
// than why the default is off: see cacheIsCold, sessionTTL and the alias clock in
// apply/apply.go, and docs/design.md.
//
// Only safe for a component whose replacement is a pure function of (content, config) —
// the same property repairLostFreeze requires — because the decision it makes at depth is
// frozen and replayed on every later (warm) turn.
func (c *Ctx) TailOnlyCold(i int, optIn bool) bool {
	if c != nil && optIn && c.ColdCache {
		return true
	}
	return c.TailOnly(i)
}

// Stats returns the per-filter ledger sink, or nil in observe mode.
//
// Observe computes what compaction WOULD have done and forwards the request untouched, so
// every enforced-namespace metric must stay zero: a figure that cannot be told apart from
// a real saving is worse than no figure, because it silently inflates the product's own
// headline. The savings totals are already namespaced (potential_* / projected_*), but the
// filter ledger is not — an observe-only run was reporting real-looking `cmdfilter_families`
// and `cmdfilter_filters` entries with no mode label and no hypothetical counterpart.
//
// Gating here rather than at the call site is deliberate. A component author reaching for
// c.FilterStats has no reason to think about modes, and the next sink added to Ctx would
// reproduce the bug; an accessor makes the safe path the only convenient one.
//
// Two enforced fields are deliberately NOT suppressed in observe mode, because they are real
// rather than hypothetical: cg_added_ms_avg (a true measurement of the enforced path, which
// correctly reads ~0) and context-guru's own model spend (observe measures off-path, and that
// costs real money). Those are labelled instead — see metrics.Snapshot's observe notices.
func (c *Ctx) Stats() FilterStatsSink {
	if c == nil || c.Mode == ModeObserve {
		return nil
	}
	return c.FilterStats
}

// Change is one message a component rewrote, in bytes. The pipeline fills it, so no component
// has to. Hash is of the text BEFORE the run: the same content re-sent next turn gets the same
// hash, which is what lets the savings code recognise a replay (accountant ChangeID).
type Change struct {
	Idx                     int // index in req.Input; for a splice, where the splice starts
	BytesBefore, BytesAfter int
	Hash                    string
	// Splice is set, on the one Change of a count-changing run, to the contiguous range of
	// messages the run replaced. BytesBefore/After are then the bytes of the removed and the
	// inserted messages.
	Splice *Splice
}

// Splice says a run replaced Removed messages of its input, starting at At, with Inserted
// messages. At is a req.Input index (the same before and after the range).
type Splice struct{ At, Removed, Inserted int }

// Report is the per-component result, modelled after lean-ctx's ToolOutput
// token accounting and headroom's record_pipeline_run inputs. The pipeline
// fills TokensBefore/After/DurationMs; the component fills CacheKey and may set
// Skipped. It feeds every Emitter.
type Report struct {
	Component    string
	Kind         string // "reformat" | "offload"
	TokensBefore int
	TokensAfter  int
	DurationMs   float64
	// CacheKeys are this run's content-derived dedup keys. An Offload sets them itself,
	// one per stashed original (they double as the store keys the expand loop resolves). A
	// Reformat stashes nothing, so the PIPELINE fills them from the pre-fold text of each
	// message it rewrote — without that, every Reformat took metrics' keyless fallback and
	// reported SavedUnique == Saved by construction (overcount_ratio 1.0 for
	// format/textclean/toon/searchfold, against a measured token replay of 10x-95x). The
	// pipeline does the same for an Irreversible Offload that returned no keys (marker_mode
	// summary/off), whose keys are then dedup keys only, not store keys.
	CacheKeys    []string
	Skipped      bool // component ran but chose not to act
	Reverted     bool // pipeline reverted it (error/panic/never-worse)
	Irreversible bool // Offload dropped content on purpose without stashing (marker_mode summary/off)
	Err          error
	// ChangedIdx are the req.Input indices this component modified, filled by the
	// pipeline. The writeback layer uses them to attribute a discarded change back to
	// the component that made it (see Pipeline.RecordDiscards).
	ChangedIdx []int
	// Changes is ChangedIdx with sizes and a content hash. When CountChanged it holds exactly one
	// Change, with Splice set, describing the replaced range.
	Changes []Change
	// CountChanged says the run added or removed messages (a summary, a drop). ChangedIdx is
	// empty then, because indices before and after do not line up; Changes carries the splice.
	CountChanged bool
	// Discarded counts changes this component made that the WRITEBACK layer then threw
	// away (bifrost could not round-trip the message, so splicing would have dropped
	// provider fields). A report carrying Discarded > 0 is a follow-up attribution, not
	// a fresh run — emitters must not count it as one. A component that mutates and is
	// then silently discarded looked identical to one that works, which is how issue
	// #32 survived two benchmark studies.
	Discarded int
	// Mode is the operating mode the run happened under, stamped by the pipeline from
	// Ctx.Mode. Emitters MUST branch on it: an observe-mode report is a HYPOTHETICAL and
	// may never be summed into enforced savings.
	Mode Mode
	// Gates counts, per named gate, how many CANDIDATES this component turned away — either
	// declined outright or resolved without a fresh decision (extract_llm's reapplied_*).
	// "acted: 0" is the one number a diagnosis can't use — it cannot tell a component
	// with nothing to do from one whose guard is misfiring, which is how eight components
	// sat at zero on a whole workload without anyone being able to say which case each
	// was in. Filled by the component via Gate(); rolled up into /stats per component.
	Gates map[string]int
	// Events counts, per named event, things this component DID rather than declined — a cache
	// hit replayed, a candidate reached at depth, an output removed, an inventory offered.
	//
	// Separate from Gates because they were one map and the name lied. Everything in Gates is
	// exported as `cg_component_gate_declines_total`, so `reapplied_same_session` (a cache HIT)
	// and `sweep_dropped` (a removal that WORKED) were being counted as declines: anyone summing
	// that series to gauge whether the pipeline was doing anything got the wrong SIGN, because the
	// more a component succeeded the higher its "declines" climbed. Splitting the map rather than
	// classifying names in the exporter puts the judgement at the call site, where the author knows
	// which one it is, instead of in a lookup table that goes stale the next time a gate is added.
	//
	// A name must not appear in both maps for one component: that would mean the component cannot
	// say whether the thing succeeded or was refused, and TestGatesAndEventsAreDisjoint pins it.
	// Filled via Event()/EventN(); rolled up into /stats beside Gates.
	Events map[string]int
	// Calls records each LLM call this component made on this request. Empty for every
	// deterministic component; one entry per model call for the two that make them.
	//
	// Assigned SERIALLY by the component, never appended to from a goroutine: a Report is
	// copied by value all over this codebase (emitters take one), so it cannot carry a lock.
	// extract_llm fans out into a pre-sized slice and assigns the result once, which is the
	// same shape its projected-output collection already uses.
	Calls []ModelCall
	// AppliedCall is the id (ModelCall.ID) of the model call whose result this run put in the body, for
	// example a summary that an earlier call made and a checkpoint kept. "" when the run applied no call's
	// result, or when the call has no id (a checkpoint written before ids existed). A host maps it to
	// OpsHostFacts.AppliedCalls of the run's rewrite operation (accrec.AppliedCalls), so a later request
	// names the call whose result it used (acct.ops[].applied_call).
	AppliedCall string
	// Replays counts changes this component made by REPLAYING a decision it had already taken
	// and frozen — the same bytes it emitted on an earlier turn, spliced again with no model
	// call and no new spend.
	//
	// It exists because /stats could not tell a replay from an act (#176). `acted` is
	// `Saved() > 0`, and a replay saves tokens, so a component whose every activation was a
	// free replay of work done days ago reported `acted: 239` — indistinguishable from 239
	// paid extractions. MEASURED (iteration 023, arm B): 239 acts, 2,291 replays, and the
	// component's own record showing zero surviving candidates, i.e. not one fresh call. The
	// two readings have opposite consequences ("this component is expensive, turn it off"
	// against "this component is amortizing, leave it on"), so they cannot share a counter.
	//
	// Set via Replay(), which also files the descriptive Event, so the count and the histogram
	// cannot drift apart.
	Replays int
	// SummaryGateBasis and SummaryGateTokens carry cg.summary.gate_basis/.gate_tokens
	// (docs/events/events.md §6.9.1, context-guru#1910): the billed input cache_aware_summarizer's
	// own size gate (components.Trigger.Fires) reads this turn, and on which ruler
	// ("thread" | "session"). SummaryGateBasis is "" when the turn never reaches that point at
	// all — only one of the three early declines (wire_groups_stale, summary_span_empty,
	// summary_span_empty_after_expand_trim) returns before it. A reuse, a graduated reserve, a
	// side_request turn and a client_compaction turn all reach it and set these, even though none
	// of them then runs Trigger.Fires itself. Only cache_aware_summarizer sets these; no other
	// component has a gate_basis concept.
	SummaryGateBasis  string
	SummaryGateTokens int
	// SummaryReserveWritten, SummaryReserveUsed and SummaryReserveAgeS carry
	// cg.summary.reserve_written/.reserve_used/.reserve_age_s: the cache_state: pre_expiry reserve
	// this turn found. Written is the reserve's size whenever one exists (used or not); Used is
	// set only on the turn that actually splices it (graduates it); AgeS is its age in seconds.
	// All three are nil when no reserve applies (`any` mode, no checkpoint, a non-reserve
	// checkpoint) AND when the checkpoint carries no commit time (one a build before this field
	// existed wrote): a 0 there is an unmeasured placeholder, not a real size or age of 0.
	SummaryReserveWritten *int
	SummaryReserveUsed    *int
	SummaryReserveAgeS    *int
}

// TokenRates are per-token USD rates for the model a component would call ITSELF, so a
// component that spends money can price its own calls correctly.
//
// It exists because the alternative was a constant. extract_llm priced every call it made at
// claude-haiku rates, while the shipped default routes extraction to the AGENT's model — so a
// call on a sonnet-class model was recorded, and judged by the economic gate, at roughly a
// third of what it actually cost. MEASURED on a real session: a call recorded at $0.0276 had
// really cost about $0.083.
//
// Zero means unknown, and a caller must then fall back rather than treat a call as free.
type TokenRates struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
	// Tiers are the rates a request bills above a prompt size (the price table's tiers, resolved to
	// absolute rates). All zero means a flat price. Read them with At and LineBelow.
	Tiers [MaxRateTiers]RateTier
}

// RateTier is one price tier as absolute per-token rates. AbovePromptTokens 0 means the entry is unused.
type RateTier struct {
	AbovePromptTokens                    int64
	Input, Output, CacheRead, CacheWrite float64
}

// At returns the rates for a request with promptTokens prompt tokens. Above a tier's line the tier's
// rates apply to every token. With several tiers, the highest line below the prompt size wins. The result
// has no tiers.
func (r TokenRates) At(promptTokens int64) TokenRates {
	q := TokenRates{Input: r.Input, Output: r.Output, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite}
	if i, ok := modelinfo.TierBelow(promptTokens, r.lines()); ok {
		t := r.Tiers[i]
		q = TokenRates{Input: t.Input, Output: t.Output, CacheRead: t.CacheRead, CacheWrite: t.CacheWrite}
	}
	return q
}

// lines lists the tier lines, 0 for an unused entry.
func (r TokenRates) lines() []int64 {
	var l [MaxRateTiers]int64
	for i := range r.Tiers {
		l[i] = r.Tiers[i].AbovePromptTokens
	}
	return l[:]
}

// LineBelow returns the highest tier line that promptTokens is above. ok is false when the price is flat
// or the prompt is at or below every line.
func (r TokenRates) LineBelow(promptTokens int64) (line int64, ok bool) {
	i, ok := modelinfo.TierBelow(promptTokens, r.lines())
	if !ok {
		return 0, false
	}
	return r.Tiers[i].AbovePromptTokens, true
}

// Zero reports whether no rate is known.
func (r TokenRates) Zero() bool {
	return r.Input == 0 && r.Output == 0 && r.CacheRead == 0 && r.CacheWrite == 0
}

// Cost prices one call's four token tiers. A card with tiers prices the whole call at the rates of its
// prompt size (fresh + cache write + cache read), as the provider bills it.
func (r TokenRates) Cost(fresh, output, cacheWrite, cacheRead int64) float64 {
	r = r.At(modelinfo.PromptTokens(fresh, cacheRead, cacheWrite))
	return float64(fresh)*r.Input + float64(output)*r.Output +
		float64(cacheWrite)*r.CacheWrite + float64(cacheRead)*r.CacheRead
}

// ModelCall is one LLM call a component made, with what it cost and what it bought.
//
// It exists because "this component spent money" was previously a single dollar figure per
// REQUEST, priced at the agent model's rate, with no record of how many calls made it up,
// which candidate each looked at, whether it was accepted, or what the gate thought. For the
// one component that can be net-negative, that is the difference between an operator being
// able to answer "was that worth it?" and having to guess.
//
// Before/After hold the candidate's text either side of the call. They are transcript
// content, so whether they are ever PERSISTED is decided downstream by the same per-account
// capture consent that governs the diff view — this struct only carries them.
type ModelCall struct {
	Component string
	Model     string
	Strategy  string
	// Aggressiveness is the compaction target asked for, so a level's real effect on this
	// workload can be read off recorded calls instead of inferred.
	Aggressiveness string
	// Cold marks a call made during a cold-cache sweep, whose economics differ by ~12.5x.
	Cold bool
	// Escalated marks a call that fell back to the agent's own model because the transcript
	// did not fit the extraction model's window.
	Escalated       bool
	CandidateTokens int
	SavedTokens     int
	LatencyMs       float64
	// Token usage of the CALL itself, split by tier, and its cost priced with the extraction
	// model's rates rather than the agent's.
	PromptTokens     int64
	CompletionTokens int64
	CacheRead        int64
	CacheWrite       int64
	// CacheWrite1h is the part of CacheWrite the provider billed at the one-hour rate: a subset, never an
	// addition (0 when unknown or none).
	CacheWrite1h int64
	CostUSD      float64
	Accepted     bool
	// ID is the op id of this call, from NewCallID. It is the same on every record of the call: the report,
	// the accountant operation (accrec.CallOps) and any later request that names the call. "" when the
	// component does not mint one.
	ID string
	// ParentRequestID and ParentThread name the request that caused the call and its thread ("" for the
	// primary thread). A late call carries them, so it can be joined to its parent after the parent's own
	// record is written. ParentRequestID is "" when the host gave the pipeline no request id (Ctx.RequestID).
	ParentRequestID string
	ParentThread    string
	// Reason is why the call started: one of the Reason* constants, "" when unknown.
	Reason string
	// BilledElsewhere says another record already books this call's spend: the keeper books a committed
	// keep-alive substitute on the ping it replaced (accrec.KeepAliveEntries). A host that books spend operations
	// must not book this call again (accrec.CallOps skips it). The call's tokens and cost still show in a report.
	BilledElsewhere bool
	// StartedAt, Status, Failure and ProviderError are the call's own outcome, as metadata only (#1844): when it
	// was sent (the zero time when unknown), the upstream status (0: no answer, or unknown), the class of a
	// transport failure (an events.Failure value, "" for none), and the provider error class of a 4xx
	// (providerfacts.ClassifyProviderError: a type, a fixed class and numbers, never the message text). A late
	// call carries them from its deferred record, so its accountant.call event has its own time and outcome
	// (accrec.LateCall).
	StartedAt     time.Time
	Status        int
	Failure       string
	ProviderError providerfacts.ProviderError
	// EventSent says the host's record hook already sent this late call's accountant.call event when its record
	// was written (CallBooking.Event): accrec.RunCalls and accrec.LateCalls skip it. SpendBooked says the hook
	// already booked its spend (CallBooking.Spend): accrec.LateSpendOps skips it. A call with both marks is on
	// the report for the dashboard's rows only.
	EventSent, SpendBooked bool
	// Merged is the number of calls in an overflow row (a row the session's deferred record made when it was
	// full): 0 for a normal row; an overflow row counts every call it holds, also when it holds one. An overflow
	// row's tokens are those of every call it holds.
	Merged int
	// GateReason is what the economic gate concluded, including when it was overridden — the
	// counterfactual an operator needs to see after choosing to override it.
	GateReason string
	// Rejection says why a call produced nothing: no usable reply, a result that was not
	// smaller, or one the acceptance check refused. Empty on success. Without it every
	// failure looked identical, and they have opposite fixes.
	Rejection string
	Summary   string
	Before    string
	After     string
}

// FailedUnbilled says the call failed (a transport failure, or a status of 400 or above) and billed nothing:
// all four token tiers and the output are 0. Such a call is on a report only so its accountant.call event
// says it was sent and why it failed (#1844). A view of spend or of work done (the dashboard's call list, a
// fresh-or-replay count) leaves it out, so it shows no row of zeros and changes no total or average.
func (c ModelCall) FailedUnbilled() bool {
	failed := c.Failure != "" || c.Status >= 400
	return failed && c.PromptTokens == 0 && c.CompletionTokens == 0 && c.CacheRead == 0 && c.CacheWrite == 0
}

// Gate records that one candidate was declined by the named gate. Names are the
// component's own vocabulary (e.g. "min_size", "no_filter_match", "marker_no_win");
// keep them stable, they are read off /stats.
func (r *Report) Gate(name string) {
	if r == nil {
		return
	}
	if r.Gates == nil {
		r.Gates = map[string]int{}
	}
	r.Gates[name]++
}

// GateN records n at once, for a gate whose subject is a COUNT rather than a single candidate.
//
// It exists because a per-candidate loop cannot express "this many were OFFERED". The distinction is
// not cosmetic: a live batched-adjudication arm reported 2.80 verdicts per call and that was read as
// the batch size, when it counted what the model chose to ANSWER rather than what it was SHOWN. The
// truncation counter was firing on 43 of 162 calls at the same time, which is arithmetically
// impossible for batches of 2.8 — the resolution being that the model silently omitted labels.
// Without a way to count the offer, "the batch is starved" and "the model answered for a third of the
// batch" are the same number, and the first reading cost three iterations.
func (r *Report) GateN(name string, n int) {
	if r == nil || n <= 0 {
		return
	}
	if r.Gates == nil {
		r.Gates = map[string]int{}
	}
	r.Gates[name] += n
}

// Event records that the component DID the named thing once — a replay served, a candidate reached
// at depth, an output removed. The counterpart to Gate, and the distinction is the whole reason both
// exist: a decline and a success exported under one metric name called "declines" produced a series
// whose value rose as the component worked better. See Report.Events.
//
// Same stability rule as Gate: the names are read off /stats and scraped by label.
func (r *Report) Event(name string) {
	if r == nil {
		return
	}
	if r.Events == nil {
		r.Events = map[string]int{}
	}
	r.Events[name]++
}

// Replay records that one change on this request came from replaying an already-frozen
// decision, under the descriptive event name the component uses for it.
//
// It files BOTH the Event and Report.Replays deliberately, in one call: the Events histogram is
// the operator-facing vocabulary ("reapplied_same_session" vs "reapplied_cross_session") and
// Replays is the machine-readable "this cost nothing" that /stats needs to keep replays out of
// `acted`. Two separate calls at each site is how one of them gets forgotten when a third
// replay path is added — which is precisely how the free path came to be counted as paid work.
func (r *Report) Replay(name string) {
	if r == nil {
		return
	}
	r.Event(name)
	r.Replays++
}

// EventN records n at once, for an event whose subject is a COUNT rather than a single candidate —
// how many were offered, how many were removed. GateN's rationale applies unchanged.
func (r *Report) EventN(name string, n int) {
	if r == nil || n <= 0 {
		return
	}
	if r.Events == nil {
		r.Events = map[string]int{}
	}
	r.Events[name] += n
}

// Saved returns non-negative tokens saved by this component.
func (r Report) Saved() int {
	if r.TokensAfter > r.TokensBefore {
		return 0
	}
	return r.TokensBefore - r.TokensAfter
}

// RunReport aggregates a whole pipeline run for one request.
type RunReport struct {
	Session      string
	TokensBefore int
	TokensAfter  int
	DurationMs   float64
	Components   []Report
	// Mode is the operating mode this run happened under (see Report.Mode).
	Mode Mode
}

// Saved returns the net tokens saved across the run.
func (rr RunReport) Saved() int {
	if rr.TokensAfter > rr.TokensBefore {
		return 0
	}
	return rr.TokensBefore - rr.TokensAfter
}

// Emitter receives one Report per component and one RunReport per request.
// Defined here (not in metrics) so the pipeline has no dependency on any
// concrete telemetry backend; metrics provides the implementations.
type Emitter interface {
	Component(Report)
	Run(RunReport)
}

// NopEmitter discards all telemetry. Default when none is configured.
type NopEmitter struct{}

func (NopEmitter) Component(Report) {}
func (NopEmitter) Run(RunReport)    {}

// SweepAnswerTokens is the usage of a sweep question's answer, by tier. Each field is a part of the matching
// field of the KeepAliveReport (CacheWrite1h is a part of CacheWrite, as there).
type SweepAnswerTokens struct {
	FreshInput, CacheRead, CacheWrite, CacheWrite1h, Output int64
}

// IsZero reports whether the answer holds no tokens.
func (t SweepAnswerTokens) IsZero() bool { return t == SweepAnswerTokens{} }

// KeepAliveReport is the per-ping result the host-level idle keep-alive mechanism
// (proxy/keepalive.go) reports — independent of any particular sink. It carries what that
// mechanism itself knows and prices about one ping: who it was for, what the ping's own
// usage tiers were, what it cost, and how it went.
//
// Most of this mirrors Report's shape deliberately (tokens by tier, cost, status, duration)
// because the keep-alive IS a component in every sense except the one that matters for
// Pipeline.Run: it fires between requests, with nothing on the wire to hook (see
// keepalive.go's package comment, "Why it is host-level and not a component"). This type
// lets it still report through the same Emitter a host already has, instead of reaching
// into a concrete sink directly the way it used to.
//
// Agent, Preset, StopReason, Strategy, FreshInput, CacheWrite1h and MaxTokens go beyond the
// fields issue #382 sketched. They are here because dropping them would be a real behavior
// change for the one sink that exists today: cmd/context-guru-proxy's dashEmitter writes a
// dash.Event carrying all of them (the agent and preset the dashboard groups by, the
// strategy a manager-controlled policy resolved, the stop reason and output-token budget an
// operator reads off the row, the usage tiers beyond cache-read/cache-write/output), and
// dropping any one would silently blank a column on every keep-alive row a dashboarded
// deployment has always shown. If this drifts from what docs/proposals/cortex-integration.md
// §5 implies, that doc is the one to correct, not this.
type KeepAliveReport struct {
	Tenant, Session, Model, Provider, Route string
	// Thread is the session thread the ping kept warm ("" = the primary thread), so a ping row
	// says WHICH cache entry it protected. See thread.
	Thread                        string
	Pings                         int
	CacheRead, CacheWrite, Output int64
	CostUSD                       float64
	// Currency is the price table's own unit (modelinfo.Price.Unit()) that CostUSD is really
	// priced in, despite CostUSD's own name one line up: an operator's MODEL_PRICES can name any
	// currency, and nothing here converts it. "" when CostUSD was never priced, the same "0 or
	// unpriced?" ambiguity accrec.PingFields' own comment on CostUSD describes. A sink maps this
	// the same way accrec.BuildCostFacts maps cost.currency: "usd" when strings.EqualFold(Currency,
	// modelinfo.USD), else "other" (#1751).
	Currency   string
	Status     int
	DurationMs float64
	// TS is when this ping was recorded (the keeper's own clock, which production reads from
	// time.Now but a replay/test may inject), in epoch milliseconds — not derivable from
	// anything else here, and a sink that timestamps its own row from wall-clock-at-receipt
	// would disagree with a keeper running on an injected clock.
	TS int64
	// Agent is the agent.Client.Label of the request that established this ping (agent.Identify), so a
	// ping row and a request row of one client carry the same label. Preset, StopReason and Strategy
	// are copied verbatim from the kaEntry that
	// established this ping — see keepalive.go's record1 — so a sink that mirrors the
	// pre-existing dash.Event can reproduce every column it wrote before this type existed.
	// Strategy is the manager-controlled keep-alive strategy id that resolved this ping's
	// policy, "" when none did (account config or a session override supplied it instead).
	Agent, Preset, StopReason, Strategy string
	// UserKey is the raw person key of the request that established this entry (accrec.RawUserKey),
	// "" when that request's body named no person. A sink hashes it into user_hash, as
	// accrec.BuildPing does for the accountant.ping event (context-guru#1908).
	UserKey string
	// ParentThread is the thread.parent of the request that established this entry (keepalive.Record.
	// ParentThread), "" when that request has none. A sink hashes it into thread.parent, as
	// accrec.BuildPing does for the accountant.ping event (context-guru#1915).
	ParentThread string
	// Project is the raw project of the request that established this entry (keepalive.Record.
	// Project), "" when that request named none. A sink hashes it into project_hash, as
	// accrec.BuildPing does for the accountant.ping event (context-guru#1915).
	Project string
	// FreshInput and CacheWrite1h are the ping's own usage tiers beyond CacheRead/CacheWrite/
	// Output, carried for the same reason.
	FreshInput, CacheWrite1h int64
	// OneHour marks a ping (the old 1-hour-on-wait ping, #1243; none since v0.7.12) whose body carried every cache marker at the 1-hour tier.
	// The accountant uses it to book the rescue when the thread returns after the 5-minute lifetime.
	OneHour bool
	// MaxTokens is what the ping itself asked for (see keepalive.go's pingOutputBudget), so a
	// sink can record what was requested rather than reading as a request with no output
	// budget at all.
	MaxTokens int
	// Manual marks a ping the USER asked for (keepalive.Keeper.PingNow), not one the keeper
	// scheduled; Strategy is then "manual". A sink keeps it off every strategy's ledger. The write
	// it avoided is not on the report: the accountant credits it on the thread's next real request (#1460).
	Manual bool
	// RewriteUSD was the cache write a manual ping avoided.
	//
	// Deprecated: the keeper no longer sets it (#1460). It stays so that importers still build. A sink must not
	// book it: the accountant credits the rescue on the thread's next real request.
	RewriteUSD float64
	// SweepAnswerUSD is, when extract_llm_sweep's question stood in for this ping, what the ANSWER cost
	// beyond the read a plain ping would have paid (#404 point 9): the output (thinking included), plus
	// any fresh input or cache write. Booked here once, on the ping row the question replaced, as the
	// summary's call is (#458). Part of CostUSD, not added to it. 0 for every other ping.
	SweepAnswerUSD float64
	// SweepAnswer is the same answer in tokens, by tier: the part of this report's usage that the sweep owns
	// and the keeper does not (#1566). The keeper's ping part is the report's usage minus these. The keeper
	// sets it, from the split it priced SweepAnswerUSD with, so a host splits the ledger without a price. Zero
	// when SweepAnswerUSD is 0.
	SweepAnswer SweepAnswerTokens
	// SummarySubstitute marks a ping row booked by cache_aware_summarizer's own committed call
	// (recordSummarySubstitute) standing in for the keeper's plain read, as SweepAnswerUSD marks the
	// sweep's own substitute. Unlike the sweep, the summary's call has no split: the keeper's own read
	// contributed nothing beyond what the committed call already paid for, so the WHOLE CostUSD is the
	// summarizer's own call cost. A sink uses this, not SweepAnswerUSD/SweepAnswer (always 0/zero here),
	// to tell a summary substitute from a plain ping (#1785).
	SummarySubstitute bool
	// SummaryRefresh is the keeper's own refresh decision for THIS ping (keepalive/substitute.go's
	// fireSummarySubstitute, issue #415): "paid" when a pre_expiry reserve already existed, new
	// material had arrived, the expected saving covered the extra cost, AND the summary call then
	// actually committed, so it replaced this ping and grew the reserve (SummarySubstitute is then
	// also true — a gate pass whose dispatch fails to commit leaves this "", not "paid": see
	// fireSummarySubstitute's own comment); "not_worth_it" when the refresh was declined for this
	// ping because the call would have cost more than it saved. This usually means the row is an
	// ordinary ping instead, but not always: a decline here can still end up on a committed
	// sweep-question row when both substitutes are tried for the same ping (PingNone), because the
	// decision was still made for THIS ping regardless of which row ends up carrying it.
	// "" (absent) when the ping was never a refresh decision at all — no candidate, no existing
	// reserve to refresh (a session's first reserve has no prior size to compare against), or the
	// candidate declined before reaching the refresh gate. The accountant never computes this; the
	// keeper reports it as a plain fact (events.PingHostFields.SummaryRefresh).
	SummaryRefresh string
	// CallID is the id (components.ModelCall.ID, from components.NewCallID) of the committed
	// cache_aware_summarizer call this ping row books, set only when SummarySubstitute is true.
	// It is the same id a later rewrite's splice names as components.Report.AppliedCall, so the
	// accountant.call event this ping becomes (accrec.BuildPing, events.Ping.CallID) carries the
	// id that acct.ops[].applied_call will name, instead of naming a call with no event
	// (rossoctl/accountant#254, context-guru#1878). "" for a plain ping or a sweep-question
	// substitute: neither names a call a later rewrite can apply.
	CallID string
	// Window is the start of the idle gap this ping served: the start of the last upstream
	// request the entry was kept warm after (kaEntry.startedAt as it stood before this ping
	// began). Zero when the emitter site cannot know it; consumers must then not treat the ping
	// as belonging to a window.
	Window time.Time
	// Header is the ping response's headers. On a substitute call (a summary or sweep question
	// in the ping's place) it is that call's response headers (#1016), but only when the call
	// used the user's own credential. It is nil when no response came back (a host can also send
	// none). A sink reads only the metadata it needs from it,
	// such as the subscription limit headers (#995), and must not change it.
	Header http.Header
	// TimedOut marks a ping that ran to the keeper's ping timeout with no answer (#754). The
	// provider probably billed it, so CostUSD is the keeper's PROJECTED cost of one ping and every
	// usage field is 0. A sink should count it as spend, mark it as an estimate, and not count it
	// as a refresh: nobody knows whether the provider read the cached entry.
	TimedOut bool
	// RefuseReason is set on a report of a ping the keeper decided NOT to send: one of the refuse reasons of
	// the accountant events spec (§6.10 cg.ping.refuse_reason, for example "cost_ceiling", "max_pings",
	// "over_budget"). "" for a ping that was sent or failed. A refused report has no status, no usage and no
	// cost (accrec.PingFields reports outcome "refused"). The keeper sends it only through
	// KeepAliveRefusalEmitter, never through KeepAlivePing.
	RefuseReason string
}

// KeepAliveEmitter is an OPTIONAL capability an Emitter implementation may add. Most Emitter
// implementations don't care about keep-alive specifically, so this is a separate interface
// rather than a new required method on Emitter — adding a required method would break every
// existing implementer the next time this type is embedded or asserted against. The keeper
// type-asserts for this and no-ops if absent, the same pattern used elsewhere in this
// codebase for optional capabilities (e.g. store.Stasher, FilterStatsSink above).
//
// It exists so the host-level keep-alive mechanism — which cannot be a Component (see its
// package comment) and therefore never runs through Pipeline.Run — can still report through
// whatever Emitter the host already configured, instead of calling a concrete sink (dash)
// directly from the keeper itself. That direct call was the one piece of host-specific
// machinery wired into the keeper, and it is what blocked exporting the keeper as a
// host-agnostic package (docs/proposals/cortex-integration.md §5; issue #382).
type KeepAliveEmitter interface {
	KeepAlivePing(KeepAliveReport)
}

// KeepAliveRefusalEmitter is an OPTIONAL capability, beside KeepAliveEmitter, for a sink that records a ping
// the keeper decided NOT to send (KeepAliveReport.RefuseReason is set). It is separate so a sink that counts
// pings (the dashboard, the metrics) never sees a refusal as a ping: only a sink that asks for refusals, the
// events stream, gets them.
type KeepAliveRefusalEmitter interface {
	KeepAliveRefused(KeepAliveReport)
}

// clock is injectable in tests; production uses time.Now.
var clock = time.Now
