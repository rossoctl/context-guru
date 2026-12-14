package accrec

import (
	"sync"
	"time"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/waitcause"
	"github.com/tidwall/gjson"
)

// This file builds §6.5.1 Trigger (docs/events/events.md): what made the client send this request.
// Every field is H: the host derives trigger.kind from the structure of the client body and the
// previous request of the thread, and reads no text itself (the two marker checks it does make --
// a teammate's message, a background task's own finish signal -- are pure structural/text matches
// waitcause already owns; this file calls waitcause.TeammateMarker/BackgroundFinishMarker rather
// than duplicate their regexes). trigger.tool_results_by/.tool_errors/.tool_result_bytes/.parallel
// need a tool KEY (events.md §6.5.2: the allowlisted name, else id_hash of the full declaration),
// which needs tools.decl -- a later sub-plan (C6d) fills those four fields; this one fills only
// trigger.kind and trigger.basis.

const (
	triggerMaxThreads = 20000
	triggerStaleAfter = 2 * time.Hour
)

// TriggerState holds the small amount of per-thread history trigger.kind's own ordered rule table
// needs and a single request's body cannot supply alone: the previous request's own client-body
// hash (the retry rule's first clause), whether the thread has ever carried a tool declaration (the
// side_call rule's historical qualifier), and the previous response's stop_reason (the
// continuation rule's second clause). Safe for concurrent use. The zero value is not usable; call
// NewTriggerState. Same prune policy as waitcause.Tracker (package-level maxThreads/staleAfter
// there): a host that never restarts still bounds its memory.
type TriggerState struct {
	mu      sync.Mutex
	threads map[string]*triggerThread
}

type triggerThread struct {
	bodyHash       uint64
	hasBodyHash    bool
	hadTools       bool
	lastStopReason string
	last           time.Time
}

// NewTriggerState returns a usable, empty TriggerState.
func NewTriggerState() *TriggerState {
	return &TriggerState{threads: map[string]*triggerThread{}}
}

func (t *TriggerState) threadLocked(key string, now time.Time) *triggerThread {
	ts, ok := t.threads[key]
	if ok {
		return ts
	}
	if len(t.threads) >= triggerMaxThreads {
		t.pruneLocked(now)
	}
	ts = &triggerThread{}
	t.threads[key] = ts
	return ts
}

// pruneLocked drops threads silent longer than triggerStaleAfter, the same policy
// waitcause.Tracker.pruneLocked uses. Caller holds t.mu.
func (t *TriggerState) pruneLocked(now time.Time) {
	for k, ts := range t.threads {
		if now.Sub(ts.last) > triggerStaleAfter {
			delete(t.threads, k)
		}
	}
	if len(t.threads) >= triggerMaxThreads {
		t.threads = map[string]*triggerThread{}
	}
}

// RecordStopReason stores this response's own stop_reason for the NEXT request of the thread's
// continuation check (the rule's second clause: "the previous response stopped with pause_turn or
// max_tokens"). Call it once the response is known, after Classify ran for the request that
// produced it. A no-op on a nil receiver or an empty key.
func (t *TriggerState) RecordStopReason(key, stopReason string) {
	if t == nil || key == "" {
		return
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	ts := t.threadLocked(key, now)
	ts.last = now
	ts.lastStopReason = stopReason
}

// TriggerInput is what Classify needs from one request to classify it, beyond the thread's own
// stored history. All of it is pure structure: no text is read here (the two marker fields are
// read by the caller, via waitcause's own exported marker functions, over whatever text
// BuildTriggerInput's own last-entry read finds).
type TriggerInput struct {
	// HasParent is proxy's own c.hasInherit: thread.Result.Inherits's signal that this is the
	// first request of a thread whose message content is mostly an existing thread's.
	HasParent bool
	// Compaction is true when the host set RequestMeta.Compaction on this request.
	Compaction bool
	// RetryCount is the client's own stated retry count, when the client sends one; 0 when none
	// does (context-guru reads no such header today, so this is always 0 in practice -- the
	// retry rule's OR clause still holds structurally, via BodyHash).
	RetryCount int
	// HasTools is true when the client body's own top-level tool-declaration list is non-empty.
	// Not resolved to tool keys -- that needs tools.decl (C6d) -- only "any declared at all",
	// which the side_call rule's "no tools" clause needs and nothing finer.
	HasTools bool
	// MsgCount is the number of entries in the client body's own transcript.
	MsgCount int
	// BodyHash/HasBodyHash are this request's own client-body hash: accountant.Body.Pos's own
	// last cumulative hash (NewBody already computes it to price the request; this reads it,
	// it does not hash anything new). HasBodyHash is false when the capture never built one yet.
	BodyHash    uint64
	HasBodyHash bool
	// LastEntryIsAssistant is true when the transcript's own last entry is an assistant message
	// (a prefill): the continuation rule's first clause.
	LastEntryIsAssistant bool
	// AnyToolResult / AllToolResult / AnyTextOrMedia describe the last entry's own blocks, read
	// only when LastEntryIsAssistant is false (the zero value otherwise, and Classify does not
	// use them in that case).
	AnyToolResult, AllToolResult, AnyTextOrMedia bool
	// Teammate / BackgroundFinished are the last entry's own two textual markers.
	Teammate, BackgroundFinished bool
}

// Classify applies trigger.kind's ordered rule table (events.md §6.5.1, first match wins) to one
// request, reading and updating key's stored thread history as it goes: the retry rule's body-hash
// clause consumes and replaces the thread's previous hash; the side_call rule's "a thread that had
// tools" clause consumes and (if in.HasTools) sets the thread's hadTools flag; the continuation
// rule's stop_reason clause reads what RecordStopReason last stored for this key (set from the
// PREVIOUS request's own response, never this one -- this one's stop_reason is not known yet).
//
// A nil receiver or an empty key still classifies correctly from in alone; it just does not
// remember anything for the next call (every per-thread rule falls through as if this were the
// thread's first request).
func (t *TriggerState) Classify(key string, in TriggerInput) events.TriggerFacts {
	var retry, hadTools bool
	var prevStopReason string
	if t != nil && key != "" {
		now := time.Now()
		t.mu.Lock()
		ts := t.threadLocked(key, now)
		ts.last = now
		retry = ts.hasBodyHash && in.HasBodyHash && ts.bodyHash == in.BodyHash
		hadTools = ts.hadTools
		prevStopReason = ts.lastStopReason
		if in.HasBodyHash {
			ts.bodyHash, ts.hasBodyHash = in.BodyHash, true
		}
		if in.HasTools {
			ts.hadTools = true
		}
		t.mu.Unlock()
	}
	retry = retry || in.RetryCount > 0

	switch {
	case retry:
		basis := "structure"
		if in.RetryCount > 0 {
			basis = "header"
		}
		return events.TriggerFacts{Kind: "retry", Basis: basis}
	case in.Compaction:
		// "as the host knows it" (events.md's own Basis column for this row): not a body read of
		// any kind, so none of structure/header/heuristic fit; the module's own allowlist leaves
		// "other" as the closest encode of that.
		return events.TriggerFacts{Kind: "compaction", Basis: "other"}
	case in.HasParent:
		return events.TriggerFacts{Kind: "subagent_start", Basis: "structure"}
	case !in.HasTools && in.MsgCount <= 2 && hadTools:
		return events.TriggerFacts{Kind: "side_call", Basis: "heuristic"}
	case in.BackgroundFinished:
		return events.TriggerFacts{Kind: "background", Basis: "structure"}
	case in.Teammate:
		return events.TriggerFacts{Kind: "teammate", Basis: "structure"}
	case in.AllToolResult:
		return events.TriggerFacts{Kind: "tool_result", Basis: "structure"}
	case in.AnyTextOrMedia && !in.AnyToolResult:
		return events.TriggerFacts{Kind: "user_prompt", Basis: "structure"}
	case in.AnyToolResult && in.AnyTextOrMedia:
		return events.TriggerFacts{Kind: "mixed", Basis: "structure"}
	case in.LastEntryIsAssistant, prevStopReason == "pause_turn", prevStopReason == "max_tokens":
		return events.TriggerFacts{Kind: "continuation", Basis: "structure"}
	default:
		return events.TriggerFacts{Kind: "other", Basis: "other"}
	}
}

// BuildTriggerInput derives everything Classify needs from one request's own client body, plus the
// few facts the host already tracks elsewhere and hands in directly (hasParent, compaction,
// retryCount, bodyHash). It reads no text beyond the last transcript entry's own text blocks, and
// only to run waitcause's two marker checks over them -- the same structural reads classifyWake
// itself makes, exported for exactly this (waitcause.TeammateMarker/BackgroundFinishMarker).
//
// raw with no transcript array gives MsgCount 0 and every other field its zero value: Classify's
// own rule table still runs (retry/compaction/subagent_start/side_call can all still match on
// thread history or host-known facts alone), falling through to "other" only when none of those
// do either -- never a guess at a last message this function could not find.
func BuildTriggerInput(wire string, raw []byte, hasParent, compaction bool, retryCount int, bodyHash uint64, hasBodyHash bool, cl agent.Client) TriggerInput {
	in := TriggerInput{
		HasParent: hasParent, Compaction: compaction, RetryCount: retryCount,
		BodyHash: bodyHash, HasBodyHash: hasBodyHash,
	}
	if tools := gjson.GetBytes(raw, "tools"); tools.IsArray() {
		in.HasTools = len(tools.Array()) > 0
	}
	transcript := gjson.GetBytes(raw, schema.TranscriptField(wire))
	arr := transcript.Array()
	in.MsgCount = len(arr)
	if in.MsgCount == 0 {
		return in
	}
	last := arr[in.MsgCount-1]
	var texts []string
	in.LastEntryIsAssistant, in.AnyToolResult, in.AllToolResult, in.AnyTextOrMedia, texts = lastEntryShape(wire, last)
	for _, text := range texts {
		if waitcause.TeammateMarker(cl, text) {
			in.Teammate = true
		}
		if waitcause.BackgroundFinishMarker(text) {
			in.BackgroundFinished = true
		}
	}
	return in
}

// lastEntryShape classifies ONE transcript entry -- the literal last one, not "last substantive":
// trigger.kind's own wording wants the last message, and classifyWake's noise-skipping is a
// different package's different purpose. It reuses eventshape.go's own per-dialect block
// functions (shapeAnthropicBlock, shapeChatPart, shapeResponsesPart) against a throwaway
// events.MessageShape, so one entry's block types are read the same way BuildMessageShape reads
// every entry's -- no second block vocabulary for this file to drift from that one.
func lastEntryShape(wire string, last gjson.Result) (isAssistant, anyToolResult, allToolResult, anyTextOrMedia bool, texts []string) {
	role := last.Get("role")
	switch {
	case wire == schema.WireOpenAI:
		if role.Str == "assistant" {
			return true, false, false, false, nil
		}
		if role.Str == "tool" {
			return false, true, true, false, nil
		}
	case schema.IsResponses(wire):
		if role.Exists() {
			if role.Str == "assistant" {
				return true, false, false, false, nil
			}
		} else {
			switch last.Get("type").Str {
			case "function_call", "custom_tool_call", "reasoning":
				return true, false, false, false, nil
			case "function_call_output", "custom_tool_call_output":
				return false, true, true, false, nil
			}
		}
	default: // Anthropic, and Bedrock/Vertex/gateway/other, which relay an Anthropic-shaped body
		if role.Str == "assistant" {
			return true, false, false, false, nil
		}
	}

	var s events.MessageShape
	content := last.Get("content")
	if content.Type == gjson.String {
		if content.Str != "" {
			texts = append(texts, content.Str)
			anyTextOrMedia = true
		}
		return false, false, false, anyTextOrMedia, texts
	}
	switch {
	case wire == schema.WireOpenAI:
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").Str == "text" {
				texts = append(texts, part.Get("text").Str)
			}
			shapeChatPart(&s, part)
			return true
		})
		anyTextOrMedia = s.TextBlocks+s.ImageBase64+s.ImageURL+s.DocumentBase64+s.DocumentFile > 0
	case schema.IsResponses(wire):
		content.ForEach(func(_, part gjson.Result) bool {
			switch part.Get("type").Str {
			case "input_text", "output_text":
				texts = append(texts, part.Get("text").Str)
			}
			shapeResponsesPart(&s, part)
			return true
		})
		anyTextOrMedia = s.TextBlocks+s.ImageBase64+s.ImageURL+s.ImageFile+s.DocumentBase64+s.DocumentURL+s.DocumentFile > 0
	default:
		content.ForEach(func(_, b gjson.Result) bool {
			if b.Get("type").Str == "text" {
				texts = append(texts, b.Get("text").Str)
			}
			shapeAnthropicBlock(&s, b)
			return true
		})
		anyTextOrMedia = s.TextBlocks+s.ThinkingBlocks+s.ImageBase64+s.ImageURL+s.ImageFile+s.DocumentBase64+s.DocumentURL+s.DocumentFile+s.DocumentText > 0
	}
	anyToolResult = s.ToolResultBlocks > 0
	allToolResult = anyToolResult && !anyTextOrMedia
	return false, anyToolResult, allToolResult, anyTextOrMedia, texts
}

// ThreadTriggerKey is the thread key TriggerState keys its state by. It is exactly
// waitcause.Key's own tenant+session+thread triple -- the two packages' per-thread state are
// unrelated to each other, but there is no reason for this one to format a key differently, and
// this file already imports waitcause for its two marker functions.
func ThreadTriggerKey(tenant, session, threadID string) string {
	return waitcause.Key(tenant, session, threadID)
}
