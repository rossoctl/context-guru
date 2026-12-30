// Package cheapmodel provides a minimal Anthropic Messages client used as the
// engine's injected extraction model. It implements engine.Model. (An OpenAI variant
// is a straightforward follow-up; the canonical model is Anthropic-shaped, so the
// Anthropic client is the natural first.)
package cheapmodel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/rossoctl/context-guru/adjudicate"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/internal/logging"
	"github.com/rossoctl/context-guru/schema"
)

// Anthropic calls a small Anthropic model with a single user prompt and returns the text of the
// first content block. The destination and the credential are the host's: D and Ref name which
// one, resolved by the host's Dispatcher at send time. Anthropic itself never sees either.
type Anthropic struct {
	D         dispatch.Dispatcher
	Ref       dispatch.Ref
	Model     string // e.g. claude-haiku-4-5
	MaxTokens int    // default DefaultMaxTokens (4096)
}

// AsModel is components.Remodeler: same endpoint, same credential, different model.
func (a Anthropic) AsModel(id string) components.Model { a.Model = id; return a }

// WithMaxTokens is components.Budgeter: same call, larger reply budget. See the interface for why a
// caller asking a long question has to be able to raise this.
func (a Anthropic) WithMaxTokens(n int) components.Model { a.MaxTokens = n; return a }

func (a Anthropic) Complete(ctx context.Context, prompt string) (string, error) {
	return a.CompleteSystem(ctx, "", prompt)
}

// CompleteSystem sends the invariant instructions as a stable `system` block carrying
// a `cache_control` breakpoint, and the per-call variable part as the user message. On
// a repeated call the preamble bills at the cache-READ rate instead of fresh input.
//
// MEASURED CAVEAT (this is why the caller must not assume a win): a breakpoint below
// the model's MINIMUM CACHEABLE PREFIX is silently ignored — no error, no cache entry,
// `cache_creation_input_tokens: 0`. That minimum is 4096 PROVIDER tokens on claude-haiku-4-5 and
// 1024 on claude-sonnet-5, while the extractor's invariant preamble is 1,893 o200k tokens. So on
// the CHEAP model (haiku) the preamble ALONE still caches nothing, and on the agent model
// (model.source: incoming, the default) it does. Split anyway — it is free, correct, and wins on
// the source that can win.
//
// The preamble PLUS the conversation context (extract.Cfg.CacheContext, on a multi-candidate
// request) does clear the floor and does cache on haiku, and that only started working once the
// comparison was fixed to convert units — see minCacheableO200k. Verified against the gateway:
// haiku 1.5k => write=0 read=0; haiku 3,673 o200k => write=4,217 then read=4,217; sonnet 1.5k =>
// write then read.
func (a Anthropic) CompleteSystem(ctx context.Context, system, prompt string) (string, error) {
	if system == "" {
		return a.CompleteBlocks(ctx, nil, prompt)
	}
	return a.CompleteBlocks(ctx, []string{system}, prompt)
}

// CompleteBlocks sends the invariant instructions as ORDERED system blocks and the
// per-call part as the user message. It exists so a caller whose preamble has a
// deployment-wide half and a per-configuration half can keep them as separate blocks
// rather than one joined string (see extract.SystemBlocksModel).
//
// THE BREAKPOINT IS CONDITIONAL, and that is the point. A cache_control below the model's
// minimum cacheable prefix is not an error and not a no-op you can see — the response
// simply reports cache_creation_input_tokens: 0. Measured against the gateway: a
// ~1.5k-token prefix on claude-haiku-4-5 gives write=0 read=0, while the same prefix on
// claude-sonnet-5 caches. Asking for a cache we cannot get is a request field with no
// effect at best; asking for one we get but never read is a 1.25x write we pay for once
// and waste. So place the mark only when the blocks actually clear the floor.
//
// One breakpoint, on the last block, not one per block: nested marks on a two-block
// prefix would create a second cache entry whose only benefit is being shared between
// configurations that differ in the second block, and it is paid for with another write.
// Revisit if two levels are ever measured to be in flight at once often enough to matter.
func (a Anthropic) CompleteBlocks(ctx context.Context, system []string, prompt string) (string, error) {
	maxTok := a.MaxTokens
	if maxTok == 0 {
		maxTok = DefaultMaxTokens
	}
	payload := map[string]any{
		"model":      a.Model,
		"max_tokens": maxTok,
		"messages":   []any{map[string]any{"role": "user", "content": prompt}},
	}
	blocks, releasePrefix := systemBlocks(system, a.Model)
	// Released here so every exit path (transport error, non-200, decode failure) frees the
	// write slot; the success path calls it again with the real outcome and wins, because
	// release is idempotent and first-call-wins.
	defer releasePrefix(false, false)
	if len(blocks) > 0 {
		payload["system"] = blocks
	}
	reqBody, _ := json.Marshal(payload)
	respBody, err := send(ctx, a.D, a.Ref, bschemas.Anthropic, "/v1/messages", "", anthropicHeaders(), reqBody)
	if err != nil {
		return "", err
	}
	// Usage is read BEFORE the content decode. The provider bills on `usage` alone, so a reply
	// whose content fails to decode (e.g. "content":[{"text":42}]) still cost real tokens, and
	// losing them here means they are lost entirely (#1880): cortex no longer records
	// cheap-model usage itself for this purpose. See usageFromBody.
	tiers, usable := usageFromBody(respBody)
	var out struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	decodeErr := json.Unmarshal(respBody, &out)
	if decodeErr == nil || usable {
		// track CG component LLM cost, split by cache tier so /stats can show whether the
		// preamble breakpoint actually caches (read>0) or is silently ignored (read==0).
		recordUsageCacheWithTTL(ctx, a.Model, int(tiers.FreshInput), int(tiers.Output),
			int(tiers.CacheWrite), int(tiers.CacheRead), int(tiers.CacheWrite1h))
		// Tell the prefix bookkeeping what actually happened, so the next call knows whether a
		// breakpoint would be a read (worth it) or another write (not). On the content-decode-
		// failure path this overrides the deferred releasePrefix(false, false) above with the
		// real outcome; release is idempotent and first-call-wins, so this call wins here.
		releasePrefix(tiers.CacheWrite > 0, tiers.CacheRead > 0)
	}
	if decodeErr != nil {
		return "", decodeErr
	}
	// Return the first content block that carries text. A leading non-text block
	// (e.g. "thinking") has an empty Text, so we skip it rather than returning "".
	for _, c := range out.Content {
		if c.Text != "" {
			return c.Text, nil
		}
	}
	return "", nil
}

// anthropicHeaders is the non-secret headers every Anthropic call needs. The credential is the
// host's: it adds the one it holds for the Ref, in whatever form it holds it (x-api-key or a
// bearer token) — this client never names a scheme.
func anthropicHeaders() http.Header {
	return http.Header{"Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
}

const errBodyCap = 512

// PrefixUsage is what one CompletePrefixed call cost, straight from the provider's usage block.
// Returned rather than only recorded because the CALLER has to gate on it: a prefix ask whose whole
// justification is the cache read must be able to see that the read happened.
type PrefixUsage struct {
	CacheRead  int
	CacheWrite int
	// CacheWrite1h is the SUBSET of CacheWrite billed at the one-hour write premium rather than
	// the default five-minute rate — never an addition to CacheWrite. See
	// components.PrefixUsage.CacheWrite1h, which this converts to directly (components/
	// prefixask.go), so the two types must keep identical field names, types and order.
	CacheWrite1h int
	Fresh        int
	Output       int
	// ViaTool: the answer came back as a tool_use for adjudicate.ToolName, not as reply text. See
	// components.PrefixUsage.ViaTool -- the field exists so the caller can COUNT which shape it got,
	// because the text parser accepts both and therefore hides the difference.
	ViaTool bool
	// OtherTool is the name of the first tool call in the reply that is NOT adjudicate.ToolName, or
	// "" when there was none. See components.PrefixUsage.OtherTool -- it exists so a caller whose
	// reply reads as empty or as throwaway text can tell "the model called somebody else's tool"
	// from "a genuine thinking-only reply with no text and no tool call" (context-guru#164). Both
	// shapes land on the SAME counter today (sweep_unparseable) even though they need different
	// fixes.
	OtherTool string
	// Blocks is the reply's content block types, each qualified by name for a tool call (for example
	// "thinking,text,tool_use:Bash"). It exists so an operator reading cg.sweep.unusable_reply can
	// see the reply's SHAPE without a reply body ever being logged (context-guru#164). On this
	// (Anthropic) and the Responses path the blocks are in WIRE order; the Chat path's equivalent
	// field is not (see cheapmodel.OpenAI.CompletePrefixedChat). Bounded to maxPrefixUsageBlocks
	// entries, with a trailing "…" marker when the list was cut, so the log line stays small and a
	// cut list is visible as cut.
	Blocks string
}

// maxPrefixUsageBlocks bounds how many entries CompletePrefixed* records in PrefixUsage.Blocks, so a
// pathological reply with hundreds of content blocks cannot blow up a log line.
const maxPrefixUsageBlocks = 8

// CompletePrefixed sends `ask` as a trailing user message appended to prefixBody — an ENTIRE
// previously-sent Anthropic request — so the provider reads the prompt cache that body populated
// instead of being charged fresh for the transcript again.
//
// NOTE WHAT THE CACHED REGION IS HERE, because it is not what the rest of this file deals with.
// systemBlocks places OUR OWN cache_control on a system prefix we built, and is therefore subject to
// the provider's minimum cacheable size (4,096 provider tokens on haiku-class). This method places no
// breakpoint at all: the marks are the ones the AGENT's own request already carried, and the region
// they cover is the transcript. That clears any minimum by orders of magnitude — the measurement
// below read 19,595 tokens — so the size floor that governs systemBlocks does not apply, and neither
// does its model-family asymmetry.
//
// Measured against the live gateway (docs/experiments/loca/iter019/results.md §2):
//
//   - appending a trailing user message to a byte-identical prefix reads the whole prefix from
//     cache and writes nothing: 19,595 read / 0 created.
//
//   - NO `tool_choice` IS SET, and a structured-answer tool IS declared. Those two halves are ONE
//     change: the earlier comment here claimed forcing "none" was free and necessary "because the
//     model will otherwise answer with a tool_use instead of the verdicts", and it was RIGHT about
//     the mechanism and WRONG about the remedy. Three arms over the same transcript and ask model,
//     three benchmark passes each, run sequentially:
//
//     tool_choice       tool declared   asks replied   unusable        answered via tool_use
//     {"type":"none"}   no              20             6  (30.0%)      0
//     (omitted)         NO              24             14 (58.3%)      0
//     (omitted)         yes             77             7  (9.1%)       43 (55.8%)
//
//     Fisher two-tailed: row 1 vs row 3 p = 0.0245, row 2 vs row 3 p = 0.0000.
//
//     THE MIDDLE ROW IS THE POINT, and it is the arm that had never been run before: dropping the
//     suppression WITHOUT declaring an answer tool is worse than leaving it in. Freed to call
//     something and offered only the agent's tools plus context_guru_expand, the model calls one of
//     those — observed directly by logging every reply's content blocks, as
//     `thinking,tool_use:context_guru_expand` with NO text block, which this function's text
//     extraction reads as "" and the caller files as unusable. That arm also lost 5 asks to the 90 s
//     llmCallTimeout, against 0 and 1 in the others. So `none` was suppressing a real failure mode;
//     declaring a tool worth calling is what removes the mode instead of trading it for prose.
//
//     Forcing a NAMED tool is separately not free: it wrote a second cache entry (8,378 against the
//     8,268 already cached), so tool_choice DOES participate in the key when it names a tool even
//     though "none" does not. Omitting it entirely reads the prefix for free.
//
//   - `tools` ARE part of the key. They are therefore left exactly as the prefix had them; dropping
//     them read a different, smaller entry (19,129) i.e. a separate cache line and a fresh write.
//
//   - this route REJECTS assistant prefill ("the conversation must end with a user message"), which
//     the ask satisfies by construction: it is always the LAST message insertAskMessage appends,
//     even on the trailing-system-message shape below, which inserts one more message BEFORE it
//     but never after.
//
//   - THE ASK IS NOT ALWAYS THE ONLY THING APPENDED. See insertAskMessage: when prefixBody's own
//     last message is a `role: system` mid-conversation reminder — which Claude Code sends on
//     effectively every turn — appending the ask directly after it is a guaranteed 400 ("role
//     'system' must precede an 'assistant' message or end the array"). insertAskMessage leaves
//     that system message where it is and appends a short synthetic assistant turn plus the ask
//     after it. It changes no existing byte: it copies the last message's breakpoint onto the
//     appended bridge (#721), and only while the request stays at or under the provider's
//     4-breakpoint cap (#776).
//
// Everything else about the body is preserved untouched, because every byte before the appended
// message is prefix and any edit to it costs the cache read this method exists for. `stream` is the
// one exception: the caller wants a single JSON answer, and a streamed response is not that.
func (a Anthropic) CompletePrefixed(ctx context.Context, prefixBody []byte, ask string) (string, PrefixUsage, error) {
	var u PrefixUsage
	if !gjson.GetBytes(prefixBody, "messages").IsArray() {
		return "", u, fmt.Errorf("cheapmodel: prefix body has no messages array")
	}
	body, err := insertAskMessage(prefixBody, ask)
	if err != nil {
		return "", u, err
	}
	maxTok := a.MaxTokens
	if maxTok == 0 {
		maxTok = PrefixAskMaxTokens
	}
	var capped bool
	maxTok, capped = thinkingAdjustedMaxTokens(body, maxTok)
	if capped {
		// Signal only -- never a failure path. See thinkingAdjustedMaxTokens's doc comment for
		// the trade-off this branch accepts (a smaller reply allowance than usual).
		logging.From(ctx).Debug("cg.cheapmodel.prefixed_ceiling_applied", "model", a.Model, "max_tokens", maxTok)
	}
	if body, err = sjson.SetBytes(body, "max_tokens", maxTok); err != nil {
		return "", u, err
	}
	body, _ = sjson.DeleteBytes(body, "stream")

	// The caller's own credential, exactly as Complete sends it — the prefix belongs to this
	// caller's cache namespace, so presenting a different credential would read nothing. a.Ref
	// names it; the host attaches it.
	respBody, err := send(ctx, a.D, a.Ref, bschemas.Anthropic, "/v1/messages", "prefixed ", anthropicHeaders(), body)
	if err != nil {
		return "", u, err
	}
	// Usage is read and filled into u BEFORE the content decode, and returned with any decode
	// error below, so a caller that gates on the cache read (the whole point of a prefix ask)
	// still sees it on a billed-but-undecodable reply (#1880).
	tiers, usable := usageFromBody(respBody)
	u = PrefixUsage{CacheRead: int(tiers.CacheRead), CacheWrite: int(tiers.CacheWrite),
		CacheWrite1h: int(tiers.CacheWrite1h),
		Fresh:        int(tiers.FreshInput), Output: int(tiers.Output)}
	var out struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	}
	decodeErr := json.Unmarshal(respBody, &out)
	if decodeErr == nil || usable {
		recordUsageCacheWithTTL(ctx, a.Model, u.Fresh, u.Output, u.CacheWrite, u.CacheRead, u.CacheWrite1h)
	}
	if decodeErr != nil {
		return "", u, decodeErr
	}
	// A cut-off reply (stop_reason: "max_tokens") is returned as text, not as an error. The sweep
	// detects it and declines at no cost (sweep_reply_truncated); an error here would start a
	// full-price fallback.
	// OUR TOOL'S INPUT BEATS TEXT. When the prefix advertises the structured-answer tool the model uses
	// it of its own accord, and the input arrives already schema-shaped — which removes three failure
	// modes the text path had: prose instead of JSON, verdicts for only part of the batch, and an array
	// cut off by the output budget mid-flight. The raw input is returned as-is, because its field names
	// are the caller's own JSON tags and its `verdicts` array is what the existing parser scans for; the
	// text path below is unchanged and still handles a model that answered in prose anyway.
	//
	// Only OUR tool, by name: the prefix carries the AGENT's tools too, and returning a `Read` call's
	// input would replace a usable prose answer with an argument list that cannot parse.
	//
	// u.Blocks and u.OtherTool are filled BEFORE either return below, so they are set on every reply
	// shape -- including a reply this method accepts and returns normally -- not only on the
	// unusable ones the caller files under a gate (context-guru#164).
	descs := make([]string, 0, len(out.Content))
	for _, c := range out.Content {
		if c.Type == "tool_use" {
			descs = append(descs, "tool_use:"+c.Name)
		} else {
			descs = append(descs, c.Type)
		}
	}
	u.Blocks, u.OtherTool = prefixReplyShape(descs)
	for _, c := range out.Content {
		if c.Type == "tool_use" && c.Name == adjudicate.ToolName && len(c.Input) > 0 {
			u.ViaTool = true
			return string(c.Input), u, nil
		}
	}
	for _, c := range out.Content {
		if c.Text != "" {
			return c.Text, u, nil
		}
	}
	return "", u, nil
}

// thinkingAdjustedMaxTokens returns the max_tokens CompletePrefixed must send so the Messages
// API's own invariant holds -- "max_tokens must be greater than thinking.budget_tokens" -- WITHOUT
// touching the thinking block itself.
//
// The thinking block is off limits. Anthropic's prompt-caching docs list the thinking parameters
// (and, in extended mode, the budget) as cache-key material: "Changing thinking parameters
// (switching modes, or changing the budget) invalidates cached message blocks."
// (https://platform.claude.com/docs/en/build-with-claude/prompt-caching, "What invalidates the
// cache"). proxy/keepalive.go:665-669 already leans on the same fact to justify refusing a
// thinking-enabled ping rather than editing the block. CompletePrefixed's entire point is reading
// the AGENT's own cache entry over the transcript it already paid to write, so stripping or
// resizing thinking to dodge the max_tokens error would defeat that -- it would read raw a
// trailing user message against a byte-DIFFERENT prefix and pay fresh for the whole thing, the
// exact cost this method exists to avoid.
//
// So the budget is read, never written: with `thinking.type: "enabled"`, the first candidate is
// budget_tokens + reply, strictly above the budget for any reply > 0 and leaving room for the
// actual answer on top of the thinking spend. `reply` is billed as additional OUTPUT only if the
// model actually produces that many tokens -- same accounting PrefixAskMaxTokens's own doc comment
// already relies on -- so there is no cost to leaving it generous.
//
// THAT CANDIDATE HAS NO CEILING, and a large thinking budget pushes it past the model's own output
// cap -- measured live (PR #406 review): Claude Code with CLAUDE_CODE_MAX_OUTPUT_TOKENS=64000 and
// MAX_THINKING_TOKENS=63999 on claude-haiku-4-5 produced a want of 79999, which the provider
// rejected with "max_tokens: 79999 > 64000, which is the maximum allowed number of output tokens"
// -- the same class of failure this function exists to fix, just with a different message. The
// body's OWN max_tokens is the fallback: this exact 64000/63999 shape was measured live as OK
// (reply "YES", cache_read=16230, cache_write=0), so when budget_tokens is below it and the
// computed want is above it, prefer it over a number that may not clear the cap we cannot see.
//
// TRADE-OFF, stated rather than hidden: on that fallback branch the reply allowance shrinks to
// whatever thinking leaves of the agent's own max_tokens -- as little as ~1 token if the model
// spends the whole budget thinking -- against the generous PrefixAskMaxTokens headroom this
// function gives everywhere else. The alternative would be to learn the model's real output cap and
// use THAT as the ceiling instead of the body's max_tokens, but context-guru has no reachable
// source for it here: internal/modelinfo resolves the INPUT window (Window/Exact), never an output
// cap, and CompletePrefixed takes no components.Ctx to carry one even if modelinfo grew one.
// Plumbing that through is future work, not blocking this fix -- the fallback below is proven valid
// for the shape it was measured against.
//
// `adaptive` thinking carries no budget_tokens and is passed through unchanged, as is anything else
// (disabled, or no thinking block at all): only "enabled" ties max_tokens to a number this call does
// not otherwise know.
//
// `capped` reports whether the fallback branch fired, purely as a SIGNAL for the caller to log --
// it carries no failure of its own and must never be read as one. See the caller for why: the
// smaller reply allowance this branch accepts is already counted elsewhere (sweep_reply_truncated)
// when it actually costs something.
func thinkingAdjustedMaxTokens(body []byte, reply int) (want int, capped bool) {
	if gjson.GetBytes(body, "thinking.type").String() != "enabled" {
		return reply, false
	}
	budget := int(gjson.GetBytes(body, "thinking.budget_tokens").Int())
	want = budget + reply
	if orig := int(gjson.GetBytes(body, "max_tokens").Int()); orig > budget && orig < want {
		return orig, true
	}
	return want, false
}

// insertAskMessage appends `ask` as a new user message to prefixBody's `messages` array. When the
// array's own last message is a `role: system` mid-conversation reminder, it first appends ONE
// short synthetic assistant turn ("Understood.") so the result stays a VALID Anthropic request.
// Nothing already in the array is reordered, removed or changed: every byte before the appended
// messages is untouched, the last message's breakpoint included (#776).
//
// THE LAST MESSAGE'S BREAKPOINT IS COPIED ONTO WHAT IS APPENDED (#721). Claude Code 2.1.310 puts its
// last cache_control on the trailing system reminder, and in -p/--resume mode that is the only
// breakpoint in `messages`. Left there, it stops the provider matching the turn's cache entry
// once the system message is no longer last: the question rewrote the whole conversation.
// Replayed against the gateway on one real body:
//
//	question as built before:                    read 13,446 (system + tools only), wrote 12,142
//	breakpoint moved onto "Understood.":         read 25,588 (the whole turn entry), wrote 6
//	breakpoint on the ask:                       read 25,588, wrote 20
//
// So the SAME cache_control object (ttl included) is put on the bridge. It sits on a text block, the
// form the API documents. A last message with no breakpoint gives the bridge none.
//
// THE LAST MESSAGE KEEPS ITS OWN BREAKPOINT TOO (#776). The question reads the turn's entry, but only
// the entry its own breakpoint names gets a new lifetime. The turn's entry ends at the last message,
// so with the breakpoint moved away it expired 5 minutes after the turn, and the plain keep-alive
// ping after the question (the turn's own body again) wrote the whole conversation again. Live, on
// one session that ends at a tool_result and a system reminder, the ping after the question:
//
//	breakpoint moved (as #721 built it):          Sonnet 5.5 read 13,487 write 18,053; Opus 5.5 read 13,371 write 18,214
//	kept on the last message and on the bridge:   Sonnet 5.5 read 31,550 write 0
//	kept on the last message only:                Sonnet 5.5 read 31,542 write 0; Opus 5.5 read 31,592 write 0
//
// The copy on the bridge ADDS a breakpoint, and the provider refuses more than schema.MaxBreakpoints (4). Claude
// Code already sends 4 on most turns, so the bridge gets its copy only when the request stays at or
// under the cap. Without it the question still reads the turn's entry and keeps it alive (the last
// row above). A ping after a turn that ends at a TEXT turn is not fixed by this: no later request
// reads an entry that ends there.
//
// THE BREAKPOINT NEVER GOES ON THE ASK (#725 review). The cache write covers everything up to the
// breakpoint, so a breakpoint on the ask writes the whole ask: about 1,000 to 1,400 tokens of
// adjudication contract and inventory, paid at the write rate on every question. On the short
// bridge the write is a few tokens and the ask stays fresh input. So a trailing USER message that
// carries a breakpoint also gets the bridge (user, assistant "Understood.", user is a legal
// sequence), and a copy of the breakpoint lands on it, below the cap only. At the cap the bridge is
// still sent, with no breakpoint. A trailing user message with no breakpoint gets no bridge, and a
// trailing assistant message keeps its breakpoint where it is.
//
// WHY A TRAILING SYSTEM MESSAGE CANNOT BE FOLLOWED BY THE ASK DIRECTLY. Anthropic's own rule —
// this codebase already enforces it offline, see schema.ValidateShapeFor's RuleSystemPosition and
// systemPositionOK — is that a system-role message away from index 0 must either be IMMEDIATELY
// followed by an assistant message, or END THE ARRAY. Claude Code sends a mid-conversation
// `role: system` reminder as the request's LAST message on effectively every turn
// (docs/components/caching.md: "Claude Code marks its own final message on 466 of 472 measured
// requests"), so appending the ask straight after it is a guaranteed 400 — the provider's own
// error confirms it character-for-character: "role 'system' must precede an 'assistant' message
// or end the array".
//
// WHY NOT INSERT THE ASK BEFORE THE SYSTEM MESSAGE INSTEAD (an earlier version of this fix did).
// That satisfies the position rule too, but it moves the system message's bytes relative to
// everything before it — anything inserted before a cache_control breakpoint changes the byte
// sequence the provider hashes UP TO that breakpoint, which is exactly where Claude Code's own
// entry is keyed (docs/components/caching.md's measurement: the breakpoint sits on the agent's
// own final message, i.e. on this trailing system reminder). Measured live (PR review): with the
// ask inserted before it, the prefix ask got read=0, write=21,652 — a full cache WRITE where the
// read this whole method exists for should have happened. Appending AFTER the system run instead
// changes nothing before or at the breakpoint, so the entry it covers is untouched; measured live
// with that version, read=21,644, write=0 — the full main-agent entry, read rather than rewritten.
//
// WHY A SYNTHETIC ASSISTANT TURN, NOT SOMETHING ELSE. Two consecutive messages of the same role
// are legal on Anthropic (`schema.ValidateShapeFor`, docs/components/summarize.md), so a second
// user message would clear the position rule just as well — but a system message followed by a
// USER message does not change anything about the rule above, which asks for an ASSISTANT message
// or the end of the array; the system message here is in neither position unless something
// assistant-shaped follows it. A short, fixed, content-free string avoids inventing an answer the
// model never gave; "Understood." was the reviewer's own live-tested text (2 of 2 runs: status
// 200, read=21,644, write=0).
//
// OPEN QUESTION FOR A THINKING-ENABLED SESSION, NOT YET VERIFIED LIVE. Anthropic's docs
// (https://platform.claude.com/docs/en/build-with-claude/thinking#thinking-with-tool-use): "In
// extended (manual) mode, the API additionally enforces that the final assistant turn of a
// thinking-enabled request begins with a thinking block. Adaptive mode relaxes this: no assistant
// turn needs to start with one." This synthetic assistant message carries no thinking block. On
// `thinking.type: "adaptive"` (or disabled, or absent) that rule does not apply, so the shape
// above is unaffected. On `thinking.type: "enabled"` (the manual mode PR #406's
// thinkingAdjustedMaxTokens exists for, which Claude Code uses on haiku) it is NOT YET KNOWN
// whether "the final assistant turn" means literally the last assistant message in the array
// regardless of what follows it (our synthetic one), or only an assistant turn an active
// tool-use loop is continuing through (which this one is not — it is followed by a fresh user
// message, not a tool_result). A fabricated thinking block is not an option regardless: the API
// verifies each thinking block's `signature` cryptographically
// (https://platform.claude.com/docs/en/build-with-claude/thinking#thinking-encryption), so one
// this code invents would be rejected, not silently accepted. This needs a live run with
// thinking.type: "enabled" before it can be called settled either way — see the PR for the
// current status of that measurement.
func insertAskMessage(prefixBody []byte, ask string) ([]byte, error) {
	msgs := gjson.GetBytes(prefixBody, "messages").Array()
	parts := make([]string, 0, len(msgs)+2)
	for _, m := range msgs {
		parts = append(parts, m.Raw)
	}
	lastRole := ""
	if n := len(msgs); n > 0 {
		lastRole = msgs[n-1].Get("role").String()
	}
	// Copy the last message's breakpoint (if it has one) onto the bridge, and leave it on the last
	// message as well (#776). Only a system or user last message gets a bridge: after an assistant
	// message the ask follows directly.
	var cc gjson.Result
	if lastRole == "system" || lastRole == "user" {
		cc = lastBreakpoint(parts[len(parts)-1])
	}
	bridgeCC := cc
	if cc.Exists() && schema.CountBreakpoints(prefixBody).Total() >= schema.MaxBreakpoints {
		bridgeCC = gjson.Result{}
	}
	if bridge := askBridgeFor(lastRole, cc.Exists()); bridge != "" {
		understoodJSON, err := marshalAppended("assistant", bridge, bridgeCC)
		if err != nil {
			return nil, err
		}
		parts = append(parts, understoodJSON)
	}
	askJSON, err := marshalAppended("user", ask, gjson.Result{})
	if err != nil {
		return nil, err
	}
	parts = append(parts, askJSON)
	return sjson.SetRawBytes(prefixBody, "messages", []byte("["+strings.Join(parts, ",")+"]"))
}

// askBridgeFor is the bridge text for a last message of role lastRole, given whether that message
// carries a breakpoint. A trailing system message always needs one (the position rule). A trailing
// user message needs one only when it carries a breakpoint, so the copy lands on a short message and
// the ask stays fresh input; see insertAskMessage.
func askBridgeFor(lastRole string, hasBreakpoint bool) string {
	if b := AskBridge(lastRole); b != "" {
		return b
	}
	if lastRole == "user" && hasBreakpoint {
		return askBridgeText
	}
	return ""
}

// lastBreakpoint returns the cache_control object a message carries (verbatim, so a ttl survives):
// on the message itself (string content) or on the last content block that has one (array content).
// A message with none gives a result that does not Exist.
func lastBreakpoint(msg string) gjson.Result {
	if cc := gjson.Get(msg, "cache_control"); cc.Exists() {
		return cc
	}
	blocks := gjson.Get(msg, "content")
	if !blocks.IsArray() {
		return gjson.Result{}
	}
	arr := blocks.Array()
	for i := len(arr) - 1; i >= 0; i-- {
		if cc := arr[i].Get("cache_control"); cc.Exists() {
			return cc
		}
	}
	return gjson.Result{}
}

// marshalAppended renders one appended message. With a breakpoint to carry, the content becomes a
// single text block holding it; without one, the content stays a plain string.
func marshalAppended(role, text string, cc gjson.Result) (string, error) {
	if !cc.Exists() {
		b, err := json.Marshal(map[string]any{"role": role, "content": text})
		return string(b), err
	}
	blk, err := json.Marshal(map[string]any{"type": "text", "text": text})
	if err != nil {
		return "", err
	}
	blkWith, err := sjson.SetRawBytes(blk, "cache_control", []byte(cc.Raw))
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(map[string]any{"role": role, "content": []json.RawMessage{blkWith}})
	return string(b), err
}

const askBridgeText = "Understood."

// AskBridge returns the assistant text to insert between a last message of role lastRole and an
// appended user question, or "" when the question may follow directly. Only a trailing `system`
// message needs one; see insertAskMessage for why.
func AskBridge(lastRole string) string {
	if lastRole == "system" {
		return askBridgeText
	}
	return ""
}
