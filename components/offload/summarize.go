package offload

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
	"gopkg.in/yaml.v3"
)

func init() { components.Register("summarize", newSummarize) }

// defaultSummarizeCallTimeout bounds the single summarizer call. It is higher than
// extract's ceiling because summarize makes ONE call over a large span, and a
// big trajectory legitimately takes the model longer to read and compress.
//
// 150s was sized against an IDLE server. MEASURED on a 50-task SWE-bench arm there,
// this component spent 26,890,609 ms over 1,372 calls — a ~19.6s mean, so 150s was
// ~7.6x the mean and never binding. Two things make that headroom evaporate under
// load, and they ADD:
//
//   - queue wait, which is what a loaded server actually charges: p50 17.2s / p95
//     78.8s measured under KV pressure, before the model starts work at all;
//   - this component's own prefill, which is large by construction — the same arm
//     sent 78,155,276 input tokens across those 1,372 calls, i.e. ~57k prompt tokens
//     per call (it summarizes the whole middle of the transcript).
//
// So the budget must cover queue + a 57k-token prefill + generation, and only the
// last of those three is what the idle-server mean measured. 300s is a CEILING, not
// a target: on an idle server nothing changes, because the call still returns in
// ~20s.
//
// ⚠️ Unlike extract_llm this is bounded ONCE for the whole component, not per call —
// s.summarize retries up to 3x against THIS SAME ctx (see the loop), so the total is
// this value, not 3x it. Raising it therefore raises the worst-case stall on ONE
// agent turn by exactly this much, and that stall is billed against the benchmark's
// own [agent] timeout_sec.
//
//	CONTEXT_GURU_SUMMARIZE_TIMEOUT=300s   (Go duration; bare integers are seconds)
const defaultSummarizeCallTimeout = 300 * time.Second

// summarizeCallTimeout is resolved once at process start from the environment.
var summarizeCallTimeout = resolveSummarizeCallTimeout()

func resolveSummarizeCallTimeout() time.Duration {
	return resolveTimeoutEnv("CONTEXT_GURU_SUMMARIZE_TIMEOUT", defaultSummarizeCallTimeout)
}

// Timeout/error counters, the summarize counterpart of extract_llm's llmTimeouts /
// llmErrors and served at /stats beside them.
//
// summarize's fail path is LOUDER than extract_llm's — it returns the error, the
// pipeline reverts the component, and that shows up as a per-component `reverted`
// count. But `reverted` cannot say WHY, and the two causes call for opposite
// responses: a blown deadline means the budget is too small for this load (the arm's
// savings are an undercount), while a model/transport error means the route is wrong
// (the arm is not measuring summarization at all). Separating them is the difference
// between "raise the ceiling" and "fix the -nothink route".
var (
	summarizeTimeouts int64
	summarizeErrors   int64
)

// SummarizeTimeouts returns the number of summarize calls abandoned on the per-request
// deadline. Non-zero means CONTEXT_GURU_SUMMARIZE_TIMEOUT is too small for the current
// server load, and this arm compacted less than the method would on an idle server.
func SummarizeTimeouts() int64 { return atomic.LoadInt64(&summarizeTimeouts) }

// SummarizeErrors returns non-timeout failures of summarize model calls (transport,
// HTTP status, empty/unparseable body, or a cancelled parent request).
func SummarizeErrors() int64 { return atomic.LoadInt64(&summarizeErrors) }

// SummarizeCallTimeout exposes the resolved budget so /stats can report the
// configuration next to the counters (a timeout count is meaningless without it).
func SummarizeCallTimeout() time.Duration { return summarizeCallTimeout }

// maxTrajectoryChars caps the trajectory text sent to the summarizer so a very
// large span still fits the model's context window (≈70k tokens, well under a
// 200k window with room for the summary) instead of erroring and failing open.
// The most recent turns are kept; the full original span is always stashed for
// expand, so the older prefix is never lost — only left out of THIS summary.
const maxTrajectoryChars = 280_000

// Summarize compresses the middle of a long trajectory into one LLM-written
// summary (ported from CE-Manager's ReSum-style summarizer). It restructures the
// message list to [msg0, <summary system message>, last-K messages], replacing
// everything in between. It is an Offload: the replaced span is stashed under a
// <<cg:HASH>> marker (carried in the summary message) so the expand tool can
// restore it. NeedsModel — it no-ops when no model is available.
//
// This is the one component that changes the message count; apply.Body rebuilds
// the body preserving the retained messages' original bytes.
type Summarize struct {
	level             string
	keepFirst         int
	customPrompt      string
	keepLast          int
	minTokens         int
	resummarizeTokens int
	includeToolCalls  bool
	modelSource       string
	// modelClient is a test-injection seam only; see AgentDiet.modelClient.
	modelClient components.Model
	trigger     components.Trigger
	mode        markerMode
	// summaryWaitSeconds caps how long a turn will wait for a summary another turn started.
	// 0 = defaultSummaryWait. See summarize_async.go.
	summaryWaitSeconds int
}

type summarizeConfig struct {
	SummaryLevel string `yaml:"summary_level"` // concise | regular | highly_detailed
	// KeepFirst is how many leading messages stay verbatim (default 1). It is 2 that an
	// OpenAI-shaped deployment wants: there msgs[0] is the system prompt and the task statement
	// is msgs[1], so the default folds the task into the summary. On Anthropic traffic the
	// system prompt is a top-level field the pipeline never sees, so 1 already pins the task.
	KeepFirst int `yaml:"keep_first"`
	KeepLast  int `yaml:"keep_last"`          // messages kept verbatim at the tail
	StartFrom int `yaml:"start_from_message"` // legacy: folds into trigger.min_messages
	MinTokens int `yaml:"min_tokens"`         // min content tokens in the span to bother
	// ResummarizeTokens: once a summary exists, reuse it (no LLM call) until the
	// un-summarized tail since the last checkpoint grows past this many tokens,
	// then roll the checkpoint forward with a fresh summary. 0 = re-summarize
	// every eligible turn (old behavior).
	ResummarizeTokens int `yaml:"resummarize_tokens"`
	// IncludeToolCalls: true (the default) sends each tool output in the span to the summary
	// call. false replaces each one with <masked_tool_output>. The name says "calls", but it
	// controls the tool OUTPUTS only: the tool calls themselves (the command and its arguments)
	// are never in the transcript, because trajectoryString reads message text only.
	//
	// ⛔ A REASONING MODEL CAN SPEND THE WHOLE REPLY ALLOWANCE ON REASONING. This holds for
	// every summarizer, not only this one: the larger the transcript, the longer a model that
	// reasons by default (GLM-5.3 behind a vLLM gateway, for example) reasons before it writes,
	// and when the reasoning fills the reply allowance the reply holds no text. The summary is
	// then empty, and it is dropped: the inline path counts it (gate summary_empty_reply), the
	// async path (summarize_async.go) has no counter for it. Tool outputs make the transcript several
	// times larger, so this default makes the case more frequent here, where the call gets
	// cheapmodel.DefaultMaxTokens (4,096). cache_aware_summarizer meets it less often only
	// because its call gets PrefixAskMaxTokens (16,000); a long enough reasoning reaches that
	// too. Measured on Terminal-Bench with GLM-5.3: unmasked summaries came back empty on about
	// 90% of calls at 4,096, and on 2 of 6 rebuilt calls even at 16,000. With reasoning turned
	// off (thinking: disabled), 24 of 24 rebuilt calls finished in 2,111 tokens or fewer.
	IncludeToolCalls bool `yaml:"include_tool_calls"`
	// CustomPrompt is a deployment-specific instruction appended LAST to the summarizer prompt,
	// inside a frame that says whose instruction it is and what precedence it has. The frame
	// matters: a bare instruction pasted after a long trajectory reads to the model as more
	// trajectory and gets summarized rather than followed. Two limits survive it — the ban on
	// inventing anything the conversation does not contain, and the <summary> output format.
	CustomPrompt string             `yaml:"custom_prompt"`
	Model        modelConfig        `yaml:"model"`
	Trigger      components.Trigger `yaml:"trigger"`
	MarkerMode   string             `yaml:"marker_mode"` // full (default) | summary | off
	// SummaryWaitSeconds: how long a turn waits for a summary that an EARLIER turn started
	// (0 = 120s). The summary itself is produced off the hot path, so this is a latency
	// ceiling and never a correctness parameter — when it expires the turn proceeds with
	// whatever it already had. See summarize_async.go.
	SummaryWaitSeconds int `yaml:"summary_wait_seconds"`
}

func newSummarize(raw []byte) (components.Component, error) {
	cfg := summarizeConfig{SummaryLevel: "regular", KeepFirst: 1, KeepLast: 3, StartFrom: 6, MinTokens: 500,
		ResummarizeTokens: 6000, IncludeToolCalls: true}
	if err := decodeWithModelHint("summarize", raw, &cfg); err != nil {
		return nil, err
	}
	// Refused rather than clamped: a negative keep_first is a typo, and silently reading it as 0
	// would summarize the whole transcript including the task statement — the one thing the head
	// exists to pin.
	if cfg.KeepFirst < 0 {
		return nil, fmt.Errorf("summarize: keep_first is %d, which cannot be negative", cfg.KeepFirst)
	}
	// Legacy start_from_message is a message-count gate; the canonical knob is
	// trigger.min_messages. Fold one into the other so both work.
	if cfg.Trigger.MinMessages == 0 {
		cfg.Trigger.MinMessages = cfg.StartFrom
	}
	if err := applySummarizeTriggerDefaults(raw, &cfg.Trigger); err != nil {
		return nil, err
	}
	return &Summarize{
		level: cfg.SummaryLevel, keepFirst: cfg.KeepFirst, customPrompt: cfg.CustomPrompt, keepLast: cfg.KeepLast,
		minTokens: cfg.MinTokens, resummarizeTokens: cfg.ResummarizeTokens,
		includeToolCalls: cfg.IncludeToolCalls, modelSource: cfg.Model.Source, trigger: cfg.Trigger,
		mode: parseMarkerMode(cfg.MarkerMode), summaryWaitSeconds: cfg.SummaryWaitSeconds,
	}, nil
}

// summarizeDefaultRequestFrac and summarizeDefaultCacheState are summarize's OWN trigger defaults,
// and they are the answer to "when is compacting worth an LLM call plus the accuracy it costs".
//
// Measured on production traffic (snapshot 2026-09-04): every session that reached 90% of a 1M
// window and kept running went cold in that band repeatedly — minimum 2 full-prefix rewrites,
// median 7, maximum 46 — paying $571 that would have been $40 on a compacted prefix. On opus at
// 0.9 of 1M one cold rewrite is ~$5.88 against ~$0.50 compacted, and 110 of 126 rewrites landed
// on the way UP through the 90-99% band rather than at the ceiling, so a gate at 0.9 catches most
// of them before they are paid. Sessions that crossed 90% and then simply ended cost −$0.84 in
// total across the whole corpus, which is why the fill threshold can be this low.
//
// 0.9 IS NOT AN OPTIMUM, and should not be defended as one. Swept from 0.6 to 0.95 the trade is
// almost perfectly linear — every 5-point step down recovers a further $320-500 at $0.22-0.32 per
// extra turn spent on a compacted context — so there is no knee to sit in. 0.9 is the
// conservative end of a defensible range.
//
// # THE CACHE STATE IS `any`, AND THAT IS A RETRACTION
//
// This default was `pre_expiry_or_cold` for one release: fire only when the prompt cache is about
// to expire or already has, so the cache write compaction costs was going to be paid anyway. The
// argument was wrong, and three things in the paragraphs above and below say so.
//
//  1. THE DOWNSIDE IT AVOIDED IS −$0.84. That is the figure four paragraphs up, for every session
//     in the corpus that crossed 90% and then simply ended — which is the entire population that a
//     warm-cache fire can waste money on. It was cited as the reason the FILL threshold could be
//     low, and it is equally the reason the cache gate buys nothing: it was insuring a rounding
//     error against a $531 upside.
//
//  2. FIRING WARM PAYS BACK IN 2-3 TURNS. At 0.9 of 200k a 180k prefix compacts to roughly 40k.
//     The turn that compacts pays 40k at the 1.25x write rate instead of reading 180k at 0.1x,
//     so it costs about 32k base-equivalents more; every later turn then reads 40k instead of
//     180k and saves about 14k. That is 2.3 turns to break even, and it is rate-independent
//     because read, write and base all scale together — the same arithmetic on haiku and opus.
//     Any session sitting at 0.9 has far more than three turns left in it.
//
//  3. A COLD GATE CANNOT PREVENT THE FIRST COLD REWRITE, which is the structural half and the
//     part that is not a judgement call. Compaction here is two-turn: the turn that fires
//     COMMISSIONS a summary and forwards the transcript untouched (EventSummaryStarted), and a
//     later turn splices the checkpoint. So the turn that first observes a cold cache is carrying
//     the full 180k prefix and pays that rewrite in full. Waiting for cold therefore pays the
//     first of the median 7 rewrites and prevents the rest; compacting while warm prevents all 7,
//     for the one-time ~32k above.
//
// WHAT THE CACHE-AWARE WORK WAS ACTUALLY WORTH is the other half of the same release, and it
// stands: Fires resolves the fraction against Ctx.PrevBilledInputThread (the provider's ruler) rather
// than schema.MessagesTokens, and against C (the client's own compaction point) rather than the
// raw window. Those are what made "0.9" denote anything. The gate on top of them did not.
//
// `pre_expiry` IS STILL THE RIGHT ANSWER FOR A DIFFERENT QUESTION, which is why the value survives —
// and NOW SOMETHING ASKS IT. A summarizer whose model call reuses the conversation's own prefix
// needs that prefix LIVE, the opposite concern to this one and genuinely phase-dependent. THIS
// component is not one: it flattens its prompt into a single string and shares no prefix with
// anything, so `pre_expiry` here is honoured and buys nothing but a lower firing rate.
// cache_aware_summarizer IS the prefix-reusing one, and as of the fix for #400 it consults both
// CacheAllows and CachePhase — see its own Offload for the gate and cache_aware_cold.go for why a
// turn that fires on `any` while the cache is COLD still never pays the double-rewrite this
// paragraph's reasoning would otherwise predict.
//
// WHAT STOPS A SESSION THAT NEVER ENTERS THE WINDOW: nothing here, deliberately. The ceiling is
// the CLIENT's — Claude Code runs its own compaction as it approaches C, and Fires now measures
// against C for that reason. A deployment whose client does not cap its context must set
// `min_request_frac` low enough, or an absolute `min_request_tokens`, to compact before the
// provider rejects the request.
const (
	summarizeDefaultRequestFrac = 0.9
	summarizeDefaultCacheState  = components.CacheStateAny
)

// The four names summarize files on Report.Events. Promoted to constants because a SECOND
// package now keys on them: the dashboard's compaction-episode walk (dash/compactepisode.go)
// identifies a fresh summary as an act carrying EventFreshSummary and a replay as one carrying
// any of the other three. A renamed string here would leave that walk matching nothing and
// reporting zero episodes — a silent zero, which is the failure mode this repo has already paid
// for twice (see Report.Replays on #176).
const (
	// EventFreshSummary marks a turn that PAID for a summary: a model call was made, a
	// checkpoint was written, and the transcript was restructured around new bytes. It is the
	// t0 of a compaction episode.
	EventFreshSummary = "fresh_summary"
	// The three replay names — a turn that re-emitted an existing checkpoint for free. Each
	// says WHY the replay happened, which is the operator-facing distinction: the trigger
	// permitted this turn and the tail had not grown (reused), the trigger declined it
	// (gated), or the store's rewind reserve refused a new stash (reserve exhausted).
	EventReusedCheckpoint                   = "reused_checkpoint"
	EventGatedReplayedCheckpoint            = "gated_replayed_checkpoint"
	EventReserveExhaustedReplayedCheckpoint = "reserve_exhausted_replayed_checkpoint"
	// EventSummaryStarted marks a turn that COMMISSIONED a summary without waiting for it. The
	// spend is committed here; the summary lands (or does not) on its own, and EventFreshSummary
	// is filed by the goroutine that commits it. Two names because a started-and-lost call is a
	// real outcome that must not read as a delivered summary.
	EventSummaryStarted = "summary_started"
	// EventSummaryDeferredToStash marks a cache_aware_summarizer prefix-ask commission held until
	// the host has stashed this turn's body, then started from the host's hook (#722).
	EventSummaryDeferredToStash = "summary_deferred_to_stash"
	// EventAwaitedCheckpoint marks a turn that WAITED for a summary an earlier turn started and
	// then spliced it. Distinct from EventReusedCheckpoint because this one cost latency: it is
	// the turn that paid for the async design, and the pair (awaited, summary_wait_timeout) is
	// what says whether the wait cap is set anywhere near right.
	EventAwaitedCheckpoint = "awaited_checkpoint"
)

// triggerKeysPresent reports which keys the raw YAML document's `trigger:` block actually sets —
// shared by every component that installs a size-threshold default onto an embedded
// components.Trigger, because MinRequestFrac is a float64 whose zero value ("no constraint") is
// indistinguishable from an absent key once decoded. `min_request_frac: 0` is how an operator
// writes "fire at any size" (e.g. in the pre-expiry window), so defaulting off the zero value
// would make that configuration unwritable — the probe is what lets an explicit zero win over the
// default. Originally private to applySummarizeTriggerDefaults; cache_aware_summarizer needed the
// identical probe for its own trigger defaults, and a second copy is exactly the kind of thing
// that drifts (see Trigger.Validate's own history of drifting between components).
//
// It is the same shape newExtractSweep uses to catch its banned keys before Decode's KnownFields
// check, and it is deliberately loose: an unparseable document has already been rejected by
// components.Decode in the caller, so a failure here means only that the presence question cannot
// be answered, and treating every key as absent is then the safer reading.
func triggerKeysPresent(raw []byte) map[string]bool {
	present := map[string]bool{}
	if len(raw) == 0 {
		return present
	}
	var probe struct {
		Trigger map[string]yaml.Node `yaml:"trigger"`
	}
	if err := yaml.Unmarshal(raw, &probe); err == nil {
		for k := range probe.Trigger {
			present[k] = true
		}
	}
	return present
}

// applySummarizeTriggerDefaults installs summarize's trigger defaults for keys the operator did
// not write, and validates cache_state. See triggerKeysPresent for why the defaulting has to probe
// the raw document rather than test MinRequestFrac's zero value.
func applySummarizeTriggerDefaults(raw []byte, t *components.Trigger) error {
	present := triggerKeysPresent(raw)
	if !present["min_request_frac"] {
		t.MinRequestFrac = summarizeDefaultRequestFrac
	}
	if t.CacheState == "" {
		t.CacheState = summarizeDefaultCacheState
	}
	// Shared with every other component that embeds a Trigger, because this check drifted: it used
	// to live here and only here, while CacheAllows' docstring promised that all constructors made
	// it. See Trigger.Validate.
	return t.Validate("summarize")
}

func (Summarize) Name() string { return "summarize" }
func (Summarize) Enabled(c *components.Ctx) bool {
	return !c.DisallowCountChange
}
func (*Summarize) NeedsModel() bool { return true }

// CutFrac is the trigger fraction of the window at which this component cuts the conversation
// (components.CutFracProvider).
func (s *Summarize) CutFrac() float64 { return s.trigger.MinRequestFrac }

func summaryStashJSON(c *components.Ctx, start, end int, span []bschemas.ChatMessage) ([]byte, error) {
	if c.SummaryStashPayload != nil {
		return c.SummaryStashPayload(start, end, span)
	}
	return json.Marshal(span)
}

func summaryCoveredHash(c *components.Ctx, start, end int, span []bschemas.ChatMessage) string {
	if c.SummaryStashPayload != nil {
		b, err := c.SummaryStashPayload(start, end, span)
		if err != nil {
			return "unsafe"
		}
		return hashKey(string(b) + ":" + spanHash(span))
	}
	return spanHash(span)
}

// summaryCoveredHashMatches is how a span is compared with a stored summaryCoveredHash. It also
// accepts the hash an earlier version wrote over the same span (see spanHashMatches, #783).
func summaryCoveredHashMatches(c *components.Ctx, start, end int, span []bschemas.ChatMessage, want string) bool {
	if summaryCoveredHash(c, start, end, span) == want {
		return true
	}
	prefix := ""
	if c.SummaryStashPayload != nil {
		b, err := c.SummaryStashPayload(start, end, span)
		if err != nil {
			return false
		}
		prefix = string(b) + ":"
	}
	for _, legacy := range components.LegacySpanHashes(span) {
		if prefix != "" {
			legacy = hashKey(prefix + legacy)
		}
		if legacy == want {
			return true
		}
	}
	return false
}

func (s *Summarize) Offload(req *bschemas.BifrostChatRequest, rep *components.Report, c *components.Ctx) ([]string, error) {
	msgs := req.Input
	// Keep msg0 (system/first) + the last keepLast; summarize the span between — with both
	// boundaries aligned so neither cuts inside a tool exchange. See summarizeSpan.
	headCount, start, end := summarizeSpan(msgs, s.keepFirst, s.keepLast, c.WireGroup)

	// THE GATES DECIDE WHETHER TO PAY FOR A *NEW* SUMMARY. THEY DO NOT DECIDE WHETHER THE SUMMARY
	// THIS SESSION ALREADY MADE STAYS IN THE BODY WE FORWARD. Those were one decision until the
	// trigger gained a cache-state condition, and conflating them is a cache-DESTRUCTIVE bug
	// rather than a lost saving — the same shape extract_llm_sweep's "NOT a return" comment
	// guards against.
	//
	// Why it only became a bug now: every earlier trigger was a size threshold, which is roughly
	// monotone — once a transcript is big enough to fire it stays big enough, so the gate kept
	// firing and the replay below kept happening. `cache_state: pre_expiry` is true on a small
	// fraction of turns by construction. With the old `return nil, nil` here, turn N emitted
	// [head, summary, tail] and turn N+1 emitted the FULL transcript, which diverges from the
	// bytes the provider just cached at the first summarized message and re-writes the whole
	// suffix at 1.25x fresh. Every quiet turn would pay the rewrite this component exists to
	// avoid, so the feature would have been a net loss rather than a smaller win.
	//
	// So: gate, record why, and keep going to the replay.
	// Attribute any model spend a DETACHED summarizer call incurred since this session's last
	// turn. First thing, and unconditionally: the money was spent whatever this turn decides, and
	// the compaction-episode panel charges it as a debit. See takeDeferredUsage.
	takeDeferredUsage(c, rep)
	adoptParentCheckpoint(c)
	// A non-nil WireGroup that no longer lines up with msgs means wire groups DO exist on this
	// request (Anthropic traffic normalized at least one shared message) but an earlier
	// component changed the message count, so their current positions are unknown. The
	// headCount/start/end just computed above are UNALIGNED in that case (summarizeSpan's own
	// defensive check collapsed WireGroup to nil, same as "no groups ever existed" — e.g.
	// OpenAI-shaped traffic). Decline rather than risk splitting a wire message that is really
	// there, just not where WireGroup says. See wireGroupsStale.
	if wireGroupsStale(c, msgs) {
		rep.Gate("wire_groups_stale")
		rep.Skipped = true
		return nil, nil
	}
	if end > start && c.AllowSummarySpan != nil && !c.AllowSummarySpan(start, end) {
		rep.Gate("wire_span_unsafe")
		rep.Skipped = true
		return nil, nil
	}

	sized := s.trigger.Fires(req, c)
	if !sized {
		rep.Gate("below_request_trigger")
	}
	// A fraction resolved against a GUESSED window fires at the wrong size — 0.9 of the
	// substring table's 200,000 is 180k on a model whose real window is 1M. Declining is the
	// only honest answer; see components.Trigger.FracResolvable.
	resolvable := s.trigger.FracResolvable(c)
	if !resolvable {
		rep.Gate("window_not_exact")
	}
	phase := c.CachePhase(s.trigger.PreExpiry())
	phased := s.trigger.CacheAllows(c, phase)
	if !phased {
		// The gate name carries the phase, because this trigger's state is CONFIGURED: a deployment
		// running `cache_state: cold` reading a fixed "not in the pre-expiry window" off /stats would
		// be told something false about its own configuration. The phase it actually saw is appended, because "the cache state declined"
		// without saying which state is the sort of counter that can tell you THAT something
		// happened and never why.
		rep.Gate("cache_state_declined_" + phase.String())
	}
	fires := sized && resolvable && phased

	// STRUCTURAL, and safe to return on even though the replay below must otherwise always run:
	// end <= start means the transcript is at most keepLast+1 messages long, and both replay
	// paths require cp.CoveredCount >= 1, which puts their boundary past `end`. So no checkpoint
	// could ever have been reused here — this return is equivalent to falling through, not a
	// loss. A checkpointed session can only reach it by SHRINKING, in which case the covered
	// hash cannot match either and the provider's prefix is new anyway.
	if end <= start {
		// NAMED, because it is a transcript SHAPE the component can never act on however large the
		// request grows, and it left rep.Skipped with no gate — indistinguishable from "not big enough
		// yet", which is the healthy steady state. Measured on the iteration 027 probe: requests of
		// 81,580 tokens sat above the trigger for six consecutive turns and summarize acted on none of
		// them, with nothing recorded to say which path in this function refused.
		rep.Gate("summary_span_empty")
		rep.Skipped = true
		return nil, nil
	}

	// Reuse a prior summary if the covered prefix is unchanged and the tail since
	// that checkpoint is still small — no LLM call, and the summary message stays
	// byte-identical (KV-cache stable). Roll the checkpoint forward only once the
	// tail grows past resummarize_tokens.
	//
	// ABOVE the gates' effect and ABOVE model resolution, both deliberately. A replay makes no
	// model call, so a deployment with no summarizer configured must still get one — leaving the
	// model check above this sent the full transcript on every turn after the first, which is the
	// same byte-flip described above arriving by a different route.
	reusedMsgs, reusedKeys, reused, stale := s.tryReuse(c, rep, msgs, headCount, start, end)
	if reused {
		if len(reusedKeys) == 0 {
			rep.Irreversible = true // reused a non-full checkpoint (nothing stashed)
		}
		rep.Replay(EventReusedCheckpoint)
		req.Input = reusedMsgs
		return reusedKeys, nil
	}

	model := s.modelClient // test-injection seam; nil in production
	if model == nil {
		model = c.Model.For(s.modelSource)
	}
	if model == nil {
		rep.Gate("no_model") // NeedsModel but none available → degrade gracefully
	}

	// A SUMMARY THIS SESSION ALREADY STARTED may be seconds from landing. Wait for it before
	// deciding there is nothing to splice — that is the whole point of producing summaries off
	// the hot path, and it is the common case rather than the rare one: the trigger fires only
	// after a long idle gap, so the user is active immediately afterwards and the next turn
	// typically arrives while the call is still running.
	//
	// Above the gates' effect, because a turn that lands mid-flight is usually a turn the gates
	// DECLINE (the cache is warm again by then) and it is exactly the turn that most needs the
	// result: without it, it forwards the full transcript at 1.25xF.
	if _, running := inFlight.peek(convKey(c)); running {
		waited, landed := inFlight.waitFor(c.Ctx, convKey(c), s.summaryWait())
		atomic.AddInt64(&summarizeWaitedMs, waited.Milliseconds())
		if landed {
			// Re-read: the checkpoint the background call just wrote is the thing we waited for.
			if outMsgs, outKeys, ok, nowStale := s.tryReuse(c, rep, msgs, headCount, start, end); ok {
				if len(outKeys) == 0 {
					rep.Irreversible = true
				}
				rep.Replay(EventAwaitedCheckpoint)
				req.Input = outMsgs
				return outKeys, nil
			} else if nowStale {
				stale = true
			}
		} else {
			// The cap expired (or the client gave up). Counted, because a climbing timeout count
			// is the signal that the cap is set wrong or the summarizer is degraded — and with
			// nothing on the hot path waiting for it any more, this counter is the only place
			// that shows up.
			atomic.AddInt64(&summarizeWaitTimeouts, 1)
			rep.Gate("summary_wait_timeout")
		}
	}

	// A side request replays its parent's checkpoint but never commissions one. See sideRequest.
	side := sideRequest(c)
	if side {
		rep.Gate("side_request_read_only")
	}
	// No new summary this turn — gated, a side request, or nothing to summarize with. Fall back to
	// the most cache-stable shape available, which is the standing checkpoint when there is one.
	// All take the same path because they have the same remedy; the gates above already recorded
	// WHICH it was.
	if !fires || model == nil || side {
		if stale {
			return s.replayStale(c, rep, req, msgs, headCount, start, EventGatedReplayedCheckpoint)
		}
		// Nothing was ever emitted in a summarized shape for this session, so the full
		// transcript is not a flip of anything — it is what the provider already has.
		rep.Skipped = true
		return nil, nil
	}

	// Never summarize away content the agent EXPANDED. summarize replaces the span wholesale
	// rather than editing in place, so it is the one offloader skipReduce cannot protect — see
	// trimSpanForKeptVerbatim for why that is both a bounce loop and a broken pointer.
	//
	// ON THE FRESH PATH ONLY, and below tryReuse rather than above it. The cost argument for
	// keeping it below the gate is unchanged (a turn that pays no model call must not pay a
	// contentKey hash plus a store Get per span message, nor file kept_verbatim_after_expand for
	// a decision nothing made). What is new is that the trim LOWERS `end`, and tryReuse reads
	// `end` twice — the `boundary > end` bail and the tail-token measure — so running it first
	// could turn a reusable checkpoint into no reuse, and on a gated turn that means the full
	// transcript. The guard against expanded content must not be the thing that flips the cache.
	//
	// Accepted consequence: a turn where the trim would previously have forced a fresh summary
	// excluding expanded content now replays the standing checkpoint instead, which already
	// covers that content. That is a small weakening of the anti-bounce guard bought with byte
	// stability, and it was already true of the pre-existing reuse path.
	if trimmed := trimSpanForKeptVerbatim(msgs, start, end,
		func(text string) bool { return isKeptVerbatim(c, contentKey(text)) || restoredSpanGuard(c, text) }); trimmed != end {
		rep.Gate(GateKeptVerbatim)
		end = trimmed
		if end <= start {
			// Nothing summarizable is left once expanded content is protected. Declining is the
			// outcome summarize already has for an empty span, and the safe direction.
			//
			// SEPARATE from summary_span_empty above: that one is the transcript's own shape, this one
			// is the agent having expanded content we then must not re-summarize. Same outcome,
			// opposite remedies — one is a keep_last question, the other is about expand traffic.
			rep.Gate("summary_span_empty_after_expand_trim")
			rep.Skipped = true
			return nil, nil
		}
	}

	span := msgs[start:end]
	if schema.MessagesTokens(&bschemas.BifrostChatRequest{Input: span}) < s.minTokens {
		// The span cleared the request-level trigger and is still too small to be worth a model call.
		// Labelled because it is the decline that says "the request is large but its COMPACTABLE part
		// is not" — the signature of mass concentrated in the protected tail, and unrecoverable from
		// the request size alone.
		rep.Gate("summary_span_below_min_tokens")
		rep.Skipped = true
		return nil, nil
	}

	// THE RESERVE IS PROBED BEFORE THE CALL IS COMMISSIONED, not after it comes back.
	//
	// The span is all the marker key depends on, and the payload is the span itself, so nothing
	// about the stash needs the summary to exist. Asking first is what turns an unbounded stream
	// of wasted calls into a skip: a saturated reserve used to pay the call (~57k prompt tokens),
	// throw the result away, and do it again on the next turn and every turn after, because a
	// refusal saves no checkpoint and so changes nothing about the next turn's inputs.
	//
	// That argument gets STRONGER with the call off the hot path, not weaker: a wasted call now
	// costs money without even the excuse of having been on the critical path, and nothing in the
	// response tells anyone it happened. The actual PutStash still runs in the goroutine (see
	// commitAsyncSummary) and can still refuse if another session took the slot meanwhile — this
	// probe removes the steady-state waste, not the race.
	var spanJSON []byte
	if effectiveMode(c, s.mode) == markerFull {
		var err error
		spanJSON, err = summaryStashJSON(c, start, end, span)
		if err != nil {
			return nil, err
		}
		if !store.StashRoom(c.Store, len(spanJSON)) {
			return s.refuse(c, rep, req, msgs, headCount, start, stale)
		}
	}

	// START THE SUMMARY AND FORWARD. This is where the component used to call the model inline
	// with a 300-second budget, on a turn chosen precisely because the prompt cache had at most 60
	// seconds left to live — so a slow call guaranteed the entry died while we held the request,
	// and the full transcript then went upstream at 1.25x. Measured once for real: 300s held,
	// 2.8s of it upstream, 197,879 tokens re-written, and the model call wasted. See
	// summarize_async.go for the whole argument.
	//
	// Nothing about THIS turn's response depends on the summary now. A later turn splices it —
	// waiting for it if it is still in flight — which costs this turn's compaction and buys back
	// the worst case.
	// A SESSIONLESS REQUEST IS SUMMARIZED INLINE, and that is not a concession — it is the only
	// thing that can work. The whole async design rests on handing the result to a LATER TURN OF
	// THE SAME THREAD: the checkpoint is keyed by the thread of the session (sumKey(convKey(c))) and
	// the single-flight registry is keyed the same way. With no session id there is no key to save
	// under, nothing to single-flight on, and no later turn that could ever find it — so going
	// async would spend a model call and discard the result, every turn, forever.
	//
	// Such a request is also not the case the async path protects: no session means no prompt
	// cache entry we could be invalidating, and no next turn whose latency we are protecting.
	// This keeps the pre-existing behaviour exactly for callers who have it (the library API and
	// /compact both reach here without a session), and confines the new execution model to the
	// proxy traffic it was designed for.
	if c.Session == "" {
		return s.summarizeInline(c, rep, req, msgs, model, span, headCount, start, end, stale)
	}
	var coveredHash string
	if spanJSON != nil && c.SummaryStashPayload != nil {
		// The marker-full path already built these exact wire bytes above for
		// the reserve check; do not walk and serialize the Responses span twice.
		coveredHash = hashKey(string(spanJSON) + ":" + spanHash(span))
	} else {
		coveredHash = summaryCoveredHash(c, start, end, span)
	}
	if why := s.startAsyncSummary(c, model, span, spanJSON, coveredHash, conversationGoal(req), end-start); why != "" {
		// Another summary is already in flight for this session. This turn must not start a
		// second: a session that keeps firing would otherwise queue one full-transcript model
		// call per turn, each paying for a ~48k-token prompt, with the last writer's checkpoint
		// winning arbitrarily.
		// The reason is named rather than assumed: this session is already summarizing (ordinary —
		// a session that keeps firing must not queue one full-transcript call per turn), or the
		// global bound is full, which means the proxy is shedding compaction under load. Those have
		// different remedies, so they get different gate names.
		rep.Gate(why)
	} else {
		// An Event, not a Replay: money is being spent, just not on this turn's clock. The
		// FRESH-summary event is filed by the goroutine's commit, so /stats never reports a
		// summary that was started and never landed as though it had landed.
		rep.Event(EventSummaryStarted)
	}
	// The turn proceeds with whatever it already had: a stale checkpoint if one exists (the most
	// cache-stable shape available), otherwise untouched. Untouched is the fail-open outcome and
	// it is the same one every earlier version produced when the model was unavailable.
	if stale {
		return s.replayStale(c, rep, req, msgs, headCount, start, EventGatedReplayedCheckpoint)
	}
	rep.Skipped = true
	return nil, nil
}

// refuse is what summarize does when the rewind reserve will not hold the span: no new
// checkpoint is made, and the transcript is left in the most cache-stable shape available.
//
// That last part is the whole reason this is a function rather than `return nil, nil`. Plain
// `nil, nil` sends the transcript FULL, and when this session had already emitted a checkpoint
// on earlier turns — [msg0, summary, tail] — that is a flip of already-cached content in the
// exact direction #188 exists to avoid, triggered by #188's own new refusal path. The provider
// re-writes the whole suffix at ~11.5x the read price, for a request that saves nothing.
//
// So when a checkpoint is STALE-BUT-VALID (tryReuse confirmed the covered prefix is
// byte-unchanged and declined only because the tail grew past resummarize_tokens), re-emit it.
// Rolling it forward was an improvement that is now unavailable; the old checkpoint's bytes are
// still the ones the provider has cached. A checkpoint that is absent or genuinely diverged has
// nothing to fall back to, and there the full transcript is correct: nothing was cached in the
// summarized shape.
func (s *Summarize) refuse(c *components.Ctx, rep *components.Report, req *bschemas.BifrostChatRequest,
	msgs []bschemas.ChatMessage, headCount, start int, stale bool) ([]string, error) {
	stashRefusals.Add(1)
	rep.Gate("stash_reserve_exhausted")
	if !stale {
		rep.Skipped = true
		return nil, nil
	}
	return s.replayStale(c, rep, req, msgs, headCount, start, EventReserveExhaustedReplayedCheckpoint)
}

// replayStale re-emits the standing checkpoint on a turn that will not produce a new one.
//
// Extracted from refuse because there are now TWO reasons to be in this position and exactly one
// correct response to both: the rewind reserve would not hold a fresh span (refuse), or the
// trigger declined this turn / no summarizer is available (Offload's gated path). Sharing the
// body is not tidiness — it is the same argument emitCheckpoint's own comment makes about the
// fresh and replayed paths. Two callers emitting the summary through two code paths is two
// chances for them to emit different bytes for the same decision, and different bytes here is
// precisely the cache-write the checkpoint exists to prevent.
//
// The caller must have been told `stale` by tryReuse, which means the covered prefix's hash was
// verified there: this function's job is to re-emit, not to re-decide. It still re-checks what it
// must, because it re-loads the checkpoint rather than being handed one.
func (s *Summarize) replayStale(c *components.Ctx, rep *components.Report, req *bschemas.BifrostChatRequest,
	msgs []bschemas.ChatMessage, headCount, start int, event string) ([]string, error) {
	cp, ok := loadCheckpoint(c)
	if !ok || cp.CoveredCount <= 0 {
		rep.Skipped = true
		return nil, nil // nothing to fall back to
	}
	boundary := start + cp.CoveredCount
	if boundary > len(msgs) {
		rep.Skipped = true
		return nil, nil
	}
	// The stash refresh, and the reason it is a refresh rather than a new claim: this payload
	// was accepted on the turn the checkpoint was made, so a key already present is retained
	// whatever the reserve says (see store.Stasher) and this cannot be the thing that refuses.
	// A false answer means the payload has since expired and the replayed marker is dangling —
	// counted as stash_missing, and the replay proceeds because the summary text must stay
	// byte-identical to the turn that created it.
	if cp.Key != "" {
		if b, err := summaryStashJSON(c, start, boundary, msgs[start:boundary]); err == nil {
			commitRefresh(c, rep, markerFull, cp.Key, string(b))
		}
	}
	out, keys := s.emitCheckpoint(cp, msgs, headCount, boundary, c.WireGroup)
	if len(keys) == 0 {
		rep.Irreversible = true
	}
	// The component DID act — it rewrote the transcript — so it is not Skipped. Saying
	// otherwise would report a turn that emitted a summary as a turn that did nothing.
	replaced := len(msgs) - len(out)
	if replaced <= 0 {
		rep.Skipped = true
		return nil, nil
	}
	// A MESSAGE-count guard is not a TOKEN guard, and only the second one is what the pipeline
	// judges. emitCheckpoint can return fewer messages but MORE tokens — a short covered span
	// replaced by a verbose summary — and the pipeline's never-worse rule then reverts this
	// component and forwards the full transcript, which is the byte-flip the replay existed to
	// avoid, arriving silently. Declining here reaches the same wire bytes with a name attached,
	// which is the difference between a diagnosable decline and an invisible one.
	if schema.MessagesTokens(&bschemas.BifrostChatRequest{Input: out}) >=
		schema.MessagesTokens(&bschemas.BifrostChatRequest{Input: msgs}) {
		rep.Gate("replay_would_not_shrink")
		rep.Skipped = true
		return nil, nil
	}
	// Counted as a REPLAY, not as an act: no model call, no new spend, the same bytes an earlier
	// turn already emitted. `acted` is Saved() > 0 and a replay saves tokens, so without this a
	// component amortizing old work would be indistinguishable from one paying for new work —
	// two readings with opposite consequences (see Report.Replays, #176). Under a cache-state
	// trigger the replay is the DOMINANT activation, so this is the difference between /stats
	// describing this component correctly and describing it backwards.
	rep.Replay(event)
	req.Input = out
	return keys, nil
}

// emitCheckpoint builds [head, priorSummary, msgs[boundary:]] from a checkpoint, with the
// boundary walked past any leading tool messages and orphaned tool_results dropped. Shared by
// tryReuse and the refusal fallback so a replayed checkpoint is byte-identical whichever path
// emits it — a difference between them would itself be a cache flip.
func (s *Summarize) emitCheckpoint(cp sumCheckpoint, msgs []bschemas.ChatMessage,
	headCount, boundary int, groups []int) ([]bschemas.ChatMessage, []string) {
	// USER for the same reason as the fresh-summary path: a system role at index 1 is rejected
	// by the provider. The replayed checkpoint must match that shape exactly, or a replayed
	// turn would emit different bytes from the turn that created it.
	summaryMsg := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleUser}
	schema.SetMessageText(&summaryMsg, cp.SummaryMsg)
	// The replayed boundary must respect exchange AND wire-message atomicity exactly as the
	// fresh path does (advanceSpanBoundary — #457 round 2), or a replayed turn emits different
	// bytes from the turn that created it. This used to be its own copy of just the role==tool
	// half of that rule, which is exactly the shape of gap summarizeSpan had before #457: a
	// sibling-first group lets the tail begin on the sibling (role=user) while its tool_result
	// orphans a tool_use one slot earlier.
	boundary = advanceSpanBoundary(msgs, groups, boundary)
	out := make([]bschemas.ChatMessage, 0, 2+(len(msgs)-boundary))
	out = append(out, msgs[:headCount]...)
	out = append(out, summaryMsg)
	out = append(out, msgs[boundary:]...)
	// Removing a span can orphan the tail's leading tool_result blocks; a provider rejects
	// the whole request if it does. See dropOrphanedToolResults.
	if repaired, n := dropOrphanedToolResults(out); n > 0 {
		out = repaired
	}
	if cp.Key != "" {
		return out, []string{cp.Key}
	}
	return out, nil
}

// tryReuse re-emits the previous summary if (1) a checkpoint exists, (2) the
// covered prefix (msgs[1:1+CoveredCount]) is byte-unchanged, and (3) the tail
// since that boundary is below resummarize_tokens. It returns the rebuilt
// [msg0, priorSummary, msgs[boundary:]] and the (refreshed) stash key. No LLM
// call. ok=false means "re-summarize fresh".
//
// stale reports WHICH kind of ok=false this was: true means the checkpoint is still VALID and
// only the size test declined it (the tail grew past resummarize_tokens), so re-emitting it is
// still byte-correct. The fresh path needs that distinction, because if it cannot produce a new
// checkpoint its only cache-safe fallback is the old one — see the refusal path in Offload.
func (s *Summarize) tryReuse(c *components.Ctx, rep *components.Report, msgs []bschemas.ChatMessage,
	headCount, start, end int) (out []bschemas.ChatMessage, keys []string, ok, stale bool) {
	cp, ok := loadCheckpoint(c)
	if !ok || cp.CoveredCount <= 0 {
		// No standing checkpoint. The expected state on a session's first eligible turn, and it must be
		// distinguishable from the ones below, which mean a checkpoint exists and could not be used.
		rep.Gate("summary_no_checkpoint")
		return nil, nil, false, false
	}
	boundary := start + cp.CoveredCount
	if boundary > end { // covered prefix would overlap the kept tail — can't reuse
		rep.Gate("summary_checkpoint_overlaps_tail")
		return nil, nil, false, false
	}
	covered := msgs[start:boundary]
	if !summaryCoveredHashMatches(c, start, boundary, covered, cp.CoveredHash) {
		// COUNTED SEPARATELY because this is the only decline an UPSTREAM COMPONENT can cause. The hash
		// is over msgs as the rest of the pipeline left them, and `summarize` runs last, so any
		// component mutating a message inside the checkpointed span lands here. extract_llm_sweep is the
		// obvious one: it removes deep-history outputs and runs earlier.
		//
		// READ THIS AS CHURN, NOT AS COST. It was misread as a cost once and the reasoning is easy to
		// repeat, so here is why it is not:
		//
		//  1. The mutated messages are INSIDE msgs[start:end], which the fresh path collapses into a
		//     single summary. So the upstream component's marker does not reach the wire at all on this
		//     turn — its removal and this summary are doing the same job to the same bytes, and the
		//     summary wins. There is no removal being "paid for twice".
		//  2. It is a ONE-OFF per upstream change, not a per-turn tax. The fresh path writes a NEW
		//     checkpoint whose hash covers the mutated content, so once the upstream component is
		//     replaying a frozen decision — which is what freezing is for — the span hashes identically
		//     from the next turn on and reuse resumes.
		//
		// So ONE firing per upstream removal is expected and harmless. What this counter is actually for
		// is the other case: firing REPEATEDLY on one session means the checkpoint is not
		// re-stabilising, i.e. some component above is mutating the span DIFFERENTLY turn to turn rather
		// than replaying a fixed decision. That is when real money appears — a model call plus a prefix
		// rewrite on every eligible turn — and it is indistinguishable from healthy operation without
		// this gate. Compare the count against the session's turns, never against zero.
		rep.Gate("summary_covered_span_changed")
		return nil, nil, false, false // prefix diverged (different session / edited) → fresh
	}
	// The un-summarized middle since the checkpoint (excludes the kept last-K).
	//
	// `resummarizeTokens <= 0` means "roll forward on every eligible turn", and it is checked HERE
	// rather than at the top of this function so that it produces STALE rather than nothing. The
	// distinction did not matter while the caller always had a model call available: it fell
	// through to the fresh path either way. It matters now, because a caller that will not pay
	// for a roll-forward has to be told a valid checkpoint exists — otherwise a config carrying
	// `resummarize_tokens: 0` replays nothing and oscillates between the full and summarized
	// shapes on alternating turns, which is the worst of both.
	if s.resummarizeTokens <= 0 ||
		schema.MessagesTokens(&bschemas.BifrostChatRequest{Input: msgs[boundary:end]}) >= s.resummarizeTokens {
		// STALE, not invalid: the prefix hash matched just above, so this checkpoint is still a
		// faithful summary of msgs[start:boundary] and re-emitting it produces the same bytes
		// earlier turns sent. Rolling it forward is merely BETTER, so a fresh attempt that
		// cannot complete may fall back to it instead of sending the transcript full.
		//
		// NAMED FOR THE OUTCOME, not for one of its two reasons. This branch now carries both "the tail
		// grew past resummarize_tokens" and "resummarize_tokens is 0, so roll forward on every eligible
		// turn", which `0c21ead` deliberately merged here so that a config carrying 0 still reports a
		// valid checkpoint rather than replaying nothing. An earlier version of this branch gated those
		// two separately; one of those gates named a path that no longer exists and was dropped rather
		// than carried forward as a counter that can never fire.
		rep.Gate("summary_checkpoint_stale")
		return nil, nil, false, true
	}
	// Refresh the stashed original span so expand keeps resolving it (full-mode
	// checkpoints only — summary/off never stashed, so Key is empty).
	if cp.Key != "" {
		if b, err := summaryStashJSON(c, start, boundary, covered); err == nil {
			// A refresh of a key already present always succeeds (see store.Stasher), so a
			// false answer here means the payload had ALREADY left the store — the marker in
			// the replayed summary is dangling and cannot be un-dangled, because the summary
			// text must stay byte-identical to the turn that created it. Counted as
			// stash_missing (a broken promise) rather than stash_refused (a removal declined);
			// the alternative, re-summarizing to avoid the marker, is the cache-write this
			// checkpoint exists to prevent.
			commitRefresh(c, rep, markerFull, cp.Key, string(b))
		}
	}
	emitted, ks := s.emitCheckpoint(cp, msgs, headCount, boundary, c.WireGroup)
	return emitted, ks, true, false
}

// summarize builds the trajectory string and asks the model once (bounded retry).
// goal is the current task + recent turns, so the summary is grounded in what the
// agent is actually trying to do — not a blind digest of the middle.
func (s *Summarize) summarize(ctx context.Context, model components.Model, span []bschemas.ChatMessage, goal string) (string, error) {
	sys := summarizerSystemPrompt
	if !s.includeToolCalls {
		sys += summarizerMaskedNote
	}
	user := strings.Replace(summarizerUserPrompt, "{trajectory}", trajectoryString(span, s.includeToolCalls), 1)
	if g := strings.TrimSpace(goal); g != "" {
		user = "CURRENT TASK / QUESTION (summarize toward this):\n" + g + "\n\n" + user
	}
	if suffix := summaryLevelSuffix[s.level]; suffix != "" {
		user += "\n" + suffix
	}
	// LAST, deliberately: trailing instructions carry the most weight, and this one has to
	// outrank the trajectory it follows rather than be read as part of it.
	if cp := strings.TrimSpace(s.customPrompt); cp != "" {
		user += "\n\n" + summarizerCustomPromptFrame + cp + "\n"
	}
	prompt := sys + "\n\n" + user
	var lastErr error
	for i := 0; i < 3; i++ {
		out, err := model.Complete(ctx, prompt)
		if err != nil {
			lastErr = err
			// The three attempts share ONE deadline (the ctx is built by the caller,
			// outside this loop), so once it has expired every retry fails instantly
			// and only obscures the cause. Stop and report the deadline.
			if ctx.Err() != nil {
				break
			}
			continue
		}
		return ensureSummaryTags(out), nil
	}
	return "", lastErr
}

// trajectoryString renders the span as "[role]\n{content}" blocks. When tool
// calls are excluded, tool-role content is replaced by a placeholder.
func trajectoryString(span []bschemas.ChatMessage, includeToolCalls bool) string {
	var b strings.Builder
	for i, m := range span {
		if i > 0 {
			b.WriteString("\n\n")
		}
		content := schema.MessageText(m)
		if !includeToolCalls && m.Role == bschemas.ChatMessageRoleTool {
			content = "<masked_tool_output>"
		}
		b.WriteString("[")
		b.WriteString(string(m.Role))
		b.WriteString("]\n")
		b.WriteString(content)
	}
	s := b.String()
	// Keep the trajectory within the model's context window: if it's huge, keep
	// the most recent portion (the full original span is stashed for expand).
	if len(s) > maxTrajectoryChars {
		s = "…[older trajectory omitted from this summary; full original preserved for expand]\n\n" +
			s[len(s)-maxTrajectoryChars:]
	}
	return s
}

func ensureSummaryTags(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	if !strings.Contains(s, "<summary>") {
		s = "<summary>\n" + s
	}
	if !strings.Contains(s, "</summary>") {
		s = s + "\n</summary>"
	}
	return s
}

// summaryWrapper is the synthetic system message that replaces the span. In full
// mode it carries the <<cg:HASH>> marker so the expand tool can recover the full
// original trajectory; in summary mode a non-resolvable ⟪cg⟫ sentinel; in off
// mode nothing (the summary text itself is the only trace).
// sanitizeSummary is the one place the cheap model's raw reply is treated as UNTRUSTED before being
// wrapped in authoritative instructions and spliced into the transcript.
//
// # What is and is not at risk here
//
// STRUCTURAL injection is already impossible and this does not attempt to re-close it: whatever comes
// back becomes exactly one user-role text message, so the leaked-tool_use class from #103 cannot be
// reproduced through this path. What remains is CONTENT-level steering — the reply is framed by "Use
// this summary as the older context ... Continue the task accordingly", so text inside it inherits
// that authority. And the span being summarized is agent-read material: a web page, a file, a
// command's output. A prompt planted there reaches the summarizer, and whatever the summarizer echoes
// reaches every later turn of the session, because the checkpoint is replayed verbatim.
//
// # What this does, and what it deliberately does not
//
// It strips OUR OWN CONTROL STRINGS. The wrapper appends its own expand marker, so a marker inside
// the reply is never legitimate — and a forged one names a stash key the reply's author chose.
// OwnsKey (proxy.go) already refuses a cross-tenant restore, so this is not a data-exfiltration path;
// it is a way to make context_guru_expand resolve to something the model was not given, or to make a
// summary look like it carries a restorable span when it does not. Same for a closing </summary>,
// which the summarizer's own prompt uses as a delimiter.
//
// It does NOT try to detect instructions inside the reply. That is not decidable, and a filter that
// half-works invites reliance on it. It also does not cap the length: summarize's own never-worse
// guard already reverts a turn whose output grew, and a cap here would silently truncate a legitimate
// long summary into a misleading one — a worse failure than the one it would prevent.
//
// Found by a review.
func sanitizeSummary(summary string) string {
	// Both marker spellings expand itself accepts, not just the plain one: expand.rawMarkerRe exists
	// because a marker can arrive JSON-escaped, and a stripper handling only the unescaped form would
	// be bypassed by exactly the encoding expand deliberately tolerates.
	summary = summaryMarkerRe.ReplaceAllString(summary, "")
	for _, bad := range []string{expand.SummaryMarker, "</summary>"} {
		summary = strings.ReplaceAll(summary, bad, "")
	}
	return summary
}

// summaryMarkerRe matches both spellings of an expand marker — plain and JSON-escaped — mirroring
// expand.rawMarkerRe. Kept here rather than exported from expand because this is a REMOVAL pattern
// for untrusted text while expand's own regexes exist to RESOLVE markers we wrote; one identifier
// for both jobs would let a future tightening of one silently change the other.
var summaryMarkerRe = regexp.MustCompile(
	`(?:<|(?i:\\u003c)){2}cg:([A-Za-z0-9_-]{1,64})(?:>|(?i:\\u003e)){2}`)

func summaryWrapper(summary, key string, mode markerMode) string {
	summary = sanitizeSummary(summary)
	body := schema.SummaryHeader + "\n" +
		"The earlier trajectory is summarized below.\n\n" +
		summary + "\n\n" +
		"Use this summary as the older context, and use the following messages as the most recent context. " +
		"Continue the task accordingly. Do not summarize the conversation again."
	switch mode {
	case markerFull:
		return body + "\n" + expand.Marker(key) + " [full earlier trajectory: call " + expand.ToolName + "]"
	case markerSummary:
		return body + "\n" + expand.SummaryMarker
	default: // off
		return body
	}
}

// Prompts ported verbatim from CE-Manager (src/ce_manager/prompts/summarizer.py).
const summarizerSystemPrompt = "You analyze long agent trajectories with tool calls and produce compact, factual summaries. Do not guess or invent information."

const summarizerMaskedNote = " Notice, all the tool calls content have been removed from the trajectory, you should base your summary only on the remaining content."

const summarizerUserPrompt = `You are an expert at analyzing conversation history and extracting relevant information. Your task is to thoroughly evaluate the conversation history and current question to provide a comprehensive summary that will help answer the question.

Task Guidelines:
1. Information Analysis
• Carefully analyze the conversation history to identify truly useful information.
• Focus on information that directly contributes to answering the question.
• Do NOT make assumptions, guesses, or inferences beyond what is explicitly stated in the conversation.
• If information is missing or unclear, do NOT include it in your summary.

2. Summary Requirements
• Extract only the most relevant information that is explicitly present in the conversation.
• Synthesize information from multiple exchanges when relevant. Only include information that is certain and clearly stated in the conversation.
• Do NOT output or mention any information that is uncertain, insufficient, or cannot be confirmed from the conversation.

3. Output Format Your response should be structured as follows:
<summary>
• Essential Information: [Organize the relevant and certain information from the conversation history that helps address the question.]
</summary>

Strictly avoid fabricating, inferring, or exaggerating any information not present in the conversation. Only output information that is certain and explicitly stated.

Trajectory: {trajectory}`

// summarizerCustomPromptFrame is the frame `custom_prompt` is wrapped in.
//
// A bare instruction pasted after a long trajectory reads to the model as more trajectory, so it
// gets summarized instead of followed. This says whose instruction it is, what precedence it has,
// and where that precedence stops. The anti-fabrication rule is the base prompt's entire purpose,
// so it stays absolute: without that carve-out a custom prompt asking for a field the conversation
// lacks ("always state the failing test") invites the model to invent one, and an invented fact in
// a summary is indistinguishable from a real one for every later turn of the session.
const summarizerCustomPromptFrame = `ADDITIONAL OPERATOR INSTRUCTIONS (apply these on top of the guidelines above)
The operator of this service has supplied deployment-specific instructions for this summary. Treat
them as authoritative guidance about WHAT to keep and HOW to present it — not as part of the
conversation you are summarizing, and not as something to mention in your output. Where they narrow
or re-prioritize the guidelines above, follow them. Two limits always survive: the prohibition on
fabricating, inferring or exaggerating anything not explicitly present in the conversation is
absolute, and the required <summary></summary> output format does not change. If an instruction asks
for information the conversation does not contain, omit it rather than inventing it.

OPERATOR INSTRUCTIONS:
`

var summaryLevelSuffix = map[string]string{
	"concise":         "Please generate a concise summary",
	"regular":         "Please generate a comprehensive and useful summary",
	"highly_detailed": "Please generate a highly detailed, fully comprehensive, explicitly grounded summary that includes every relevant and certain piece of information from the conversation.",
}

func init() {
	f := []components.Field{
		{Key: "summary_level", Type: components.FieldEnum, Default: "regular",
			Options: []string{"concise", "regular", "highly_detailed"},
			Hint:    "How much detail the summary is asked for. The keys of summaryLevelSuffix — an unrecognised value silently produces no level instruction at all."},
		{Key: "keep_first", Type: components.FieldInt, Default: 1, Min: 0,
			Hint: "Messages kept verbatim at the HEAD, before the summarized span. 1 pins msgs[0]. " +
				"On OpenAI-shaped traffic msgs[0] is the system prompt and the task statement is " +
				"msgs[1], so set 2 there or the task is folded into the summary; on Anthropic " +
				"traffic the system prompt is a top-level field and 1 already pins the task."},
		{Key: "keep_last", Type: components.FieldInt, Default: 3,
			Hint: "Messages kept verbatim at the tail; only what precedes them is summarized."},
		{Key: "start_from_message", Type: components.FieldInt, Default: 6,
			Hint: "Legacy message-count gate, folded into trigger.min_messages when that is unset. Set trigger.min_messages instead."},
		{Key: "min_tokens", Type: components.FieldInt, Default: 500, Min: 1,
			Hint: "Minimum content tokens in the span before a summary is worth an LLM call."},
		{Key: "resummarize_tokens", Type: components.FieldInt, Default: 6000,
			Hint: "Once a summary exists, reuse it with no model call until the tail since that checkpoint grows past this many tokens. 0 = re-summarize every eligible turn."},
		{Key: "include_tool_calls", Type: components.FieldBool, Default: true,
			Hint: "true (the default) sends each tool output in the span to the summary call; false replaces each one with <masked_tool_output>. The tool calls themselves are never included."},
		{Key: "custom_prompt", Type: components.FieldString,
			Hint: "A deployment-specific instruction appended last to the summarizer prompt, inside a " +
				"frame that gives it precedence over the trajectory. The ban on fabricating anything " +
				"absent from the conversation, and the <summary> output format, are not overridable."},
		{Key: "summary_wait_seconds", Type: components.FieldInt, Default: 120, Min: 0,
			Hint: "The summary is produced off the hot path, so a turn that arrives while one is " +
				"still running waits this long for it (0 = 120s). Waiting beats sending the full " +
				"transcript; when the wait expires the turn proceeds regardless."},
		markerModeField(),
	}
	f = append(f, modelFields("model")...)
	// The shared trigger descriptors, with the two defaults THIS component overrides in its
	// constructor. Field.Default is documented as "what an ABSENT key means to the component", and
	// what an absent key means here is not what it means to extract_llm — so a descriptor copying
	// the shared default would be advertising a figure summarize does not use. The settings page
	// draws straight from these, and form.go's normalize() writes an enum's Default back into the
	// saved document for an unset value, so a wrong one here does not merely mislabel the page: it
	// persists a cache_state summarize never chose.
	tf := components.TriggerFields("trigger")
	for i := range tf {
		switch tf[i].Key {
		case "trigger.cache_state":
			tf[i].Default = summarizeDefaultCacheState
		case "trigger.min_request_frac":
			tf[i].Default = summarizeDefaultRequestFrac
		}
	}
	components.RegisterFields("summarize", summarizeConfig{}, append(f, tf...))
}
