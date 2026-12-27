package eventfacts

import (
	"regexp"
	"sync"
	"time"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/schema"
	"github.com/tidwall/gjson"
)

// This file builds §6.5.1 Trigger (docs/events/events.md): what made the client send this request.
// Every field is H: the host derives trigger.kind from the structure of the client body and the
// previous request of the thread, and reads no text itself (the two marker checks it does make --
// a teammate's message, a background task's own finish signal -- are pure structural/text matches,
// TeammateMarker/BackgroundFinishMarker below). trigger.tool_results_by/.tool_errors/
// .tool_result_bytes/.parallel need a tool KEY (events.md §6.5.2: the allowlisted name, else
// id_hash of the full declaration), which needs tools.decl -- a later sub-plan (C6d) fills those
// four fields; this one fills only trigger.kind and trigger.basis.
//
// This file lives in eventfacts, not accrec (accountant#85/#150's shared-implementation move,
// the same one BuildMessageShape made before it, eventshape.go/shape.go): so a host other than
// this one's own proxy -- Cortex, today -- can call the same real trigger-classification code
// without importing accrec's Recorder-coupled stuff, which eventfacts' own boundary test
// (imports_test.go) forbids. TeammateMarker/BackgroundFinishMarker below are their own, pure-text
// copies of waitcause's identically-named exported functions, not a call into that package:
// waitcause itself imports apply for other, unrelated reasons, and importing it here -- even for
// just these two functions -- would drag apply behind them and break that same boundary test. Both
// copies read the same three literal patterns; see those two functions' own doc comment.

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
// read by the caller, via BuildTriggerInput's own TeammateMarker/BackgroundFinishMarker calls,
// over whatever text its own last-entry read finds).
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
	// ToolResultsBy/ToolErrors/ToolResultBytes/Parallel are §6.5.2's tool-keyed trigger fields
	// (Sub-plan C6d), read off the WHOLE transcript (not just the last entry): ToolResultsBy
	// counts the trailing RUN of result entries ending at the last one (one entry on Anthropic,
	// which puts every result of a turn in one message; several consecutive entries on Chat/
	// Responses, one per call_id) by the raw tool NAME each result's call_id resolves to (the
	// events module's own toolKeyMap, given tools.decl, turns that into the real tool key -- this
	// package never does). ToolErrors/ToolResultBytes stay nil unless at least one result in the
	// run resolves to a name. Parallel is never nil once this method runs, but true only when BOTH
	// halves of events.md §6.5.1's rule hold: the assistant turn before the run asked for more
	// than one tool call, AND this request resolves more than one result together in the run.
	ToolResultsBy   map[string]int
	ToolErrors      *int
	ToolResultBytes *int
	Parallel        *bool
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

	var kind, basis string
	switch {
	case retry:
		kind, basis = "retry", "structure"
		if in.RetryCount > 0 {
			basis = "header"
		}
	case in.Compaction:
		// "as the host knows it" (events.md's own Basis column for this row): not a body read of
		// any kind, so none of structure/header/heuristic fit; the module's own allowlist leaves
		// "other" as the closest encode of that.
		kind, basis = "compaction", "other"
	case in.HasParent:
		kind, basis = "subagent_start", "structure"
	case !in.HasTools && in.MsgCount <= 2 && hadTools:
		kind, basis = "side_call", "heuristic"
	case in.BackgroundFinished:
		kind, basis = "background", "structure"
	case in.Teammate:
		kind, basis = "teammate", "structure"
	case in.AllToolResult:
		kind, basis = "tool_result", "structure"
	case in.AnyTextOrMedia && !in.AnyToolResult:
		kind, basis = "user_prompt", "structure"
	case in.AnyToolResult && in.AnyTextOrMedia:
		kind, basis = "mixed", "structure"
	case in.LastEntryIsAssistant, prevStopReason == "pause_turn", prevStopReason == "max_tokens":
		kind, basis = "continuation", "structure"
	default:
		kind, basis = "other", "other"
	}
	return events.TriggerFacts{
		Kind: kind, Basis: basis,
		ToolResultsBy: in.ToolResultsBy, ToolErrors: in.ToolErrors,
		ToolResultBytes: in.ToolResultBytes, Parallel: in.Parallel,
	}
}

// BuildTriggerInput derives everything Classify needs from one request's own client body, plus the
// few facts the host already tracks elsewhere and hands in directly (hasParent, compaction,
// retryCount, bodyHash). It reads no text beyond the last transcript entry's own text blocks, and
// only to run this file's own two marker checks over them -- the same structural reads waitcause's
// classifyWake makes for its own, coarser purpose (see TeammateMarker/BackgroundFinishMarker).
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
		if TeammateMarker(cl, text) {
			in.Teammate = true
		}
		if BackgroundFinishMarker(text) {
			in.BackgroundFinished = true
		}
	}
	if in.AnyToolResult {
		buildToolResultTrigger(&in, wire, raw, in.MsgCount-1)
	}
	return in
}

// buildToolResultTrigger fills §6.5.2's tool-keyed trigger fields from the trailing RUN of
// result entries ending at lastIdx -- not lastIdx alone. On Anthropic every result of one turn
// shares a single message (one index: lastIdx), so the run is trivially that one entry, same as
// before. On Chat Completions and the Responses API each result is its OWN transcript entry (one
// `role:"tool"` message per call_id, one `function_call_output` item per call), so a parallel
// turn's results span several consecutive indices; stopping at lastIdx alone undercounted
// tool_results_by/.tool_result_bytes and always read prevCalls off a result entry, never the
// assistant turn that issued the calls (round-1 review, both reviewers).
//
// The run is the maximal suffix of indices, walking back from lastIdx, at which
// schema.EachRequestResult reports at least one result. The calls that asked for these results are
// found the same way, walking back from just before the run starts: on Anthropic and Chat
// Completions one assistant turn's whole call set shares one transcript index, so this is just
// that one entry (not lastIdx-1, which a run's own trailing entries all equal); on the Responses
// API each function_call is its own item, so a turn's calls can span several consecutive indices.
// Parallel is true only when both halves of events.md §6.5.1's rule hold: that run of calls holds
// more than one, AND this request resolves more than one result together in the result run.
//
// Every result whose call this body does not also carry is left out of the map and the byte/error
// counts (a call several turns back a compacted body no longer holds, or a genuinely orphaned
// result) rather than keyed by a guessed name. names comes from schema.EachRequestCall over the
// WHOLE body, not just the preceding turn: a dialect that resends the whole transcript keeps every
// earlier call available, and a call several turns back is still the real source of a result that
// answers it.
func buildToolResultTrigger(in *TriggerInput, wire string, raw []byte, lastIdx int) {
	names := make(map[string]string, 4) // call id -> name
	callsAt := map[int]int{}            // transcript index -> number of calls at it
	schema.EachRequestCall(wire, raw, func(c schema.RequestCall) {
		names[c.ID] = c.Name
		callsAt[c.At]++
	})

	resultsAt := map[int][]schema.RequestResult{}
	schema.EachRequestResult(wire, raw, func(r schema.RequestResult) {
		resultsAt[r.At] = append(resultsAt[r.At], r)
	})

	runStart := lastIdx
	for runStart > 0 && len(resultsAt[runStart-1]) > 0 {
		runStart--
	}

	by := map[string]int{}
	var errs, bytes, resolved int
	for idx := runStart; idx <= lastIdx; idx++ {
		for _, r := range resultsAt[idx] {
			name, ok := names[r.CallID]
			if !ok || name == "" {
				continue
			}
			resolved++
			by[name]++
			bytes += resultBytes(wire, r.Raw)
			if r.Raw.Get("is_error").Bool() {
				errs++
			}
		}
	}

	// The calls that asked for this run's results: on Anthropic and Chat Completions one assistant
	// turn's whole tool_calls/tool_use set shares one transcript index, so this loop runs once; on
	// the Responses API each function_call is its own item/index, so the calls of one turn can span
	// several consecutive indices just before the run starts.
	var prevCalls int
	for idx := runStart - 1; idx >= 0 && callsAt[idx] > 0; idx-- {
		prevCalls += callsAt[idx]
	}
	p := prevCalls > 1 && resolved > 1
	in.Parallel = &p

	if resolved == 0 {
		return
	}
	in.ToolResultsBy = by
	bytesCopy := bytes
	in.ToolResultBytes = &bytesCopy
	if wire != schema.WireOpenAI && !schema.IsResponses(wire) {
		// Anthropic's tool_result blocks are the only shape with an is_error field at all (§6.5.1's
		// own example). Chat Completions' tool messages and Responses' function_call_output items
		// have no error signal in the body, so ToolErrors would read as a false "zero errors"
		// rather than "unknown" -- left nil (E4) on those two wires.
		errsCopy := errs
		in.ToolErrors = &errsCopy
	}
}

// resultBytes is one tool result's own byte size, the same rule eventshape.go's
// countToolResultBytes uses (a string payload's own length, or the raw JSON of a structured one),
// read from whichever field holds a result's payload on each dialect: Anthropic/Chat's "content",
// Responses' "output".
func resultBytes(wire string, raw gjson.Result) int {
	field := "content"
	if schema.IsResponses(wire) {
		field = "output"
	}
	content := raw.Get(field)
	if content.Type == gjson.String {
		return len(content.Str)
	}
	return len(content.Raw)
}

// lastEntryShape classifies ONE transcript entry -- the literal last one, not "last substantive":
// trigger.kind's own wording wants the last message, and waitcause's own noise-skipping is a
// different package's different purpose. It reuses this package's own per-dialect block functions
// (ShapeAnthropicBlock, ShapeChatPart, ShapeResponsesPart) against a throwaway events.MessageShape,
// so one entry's block types are read the same way BuildMessageShape reads every entry's -- no
// second block vocabulary for this file to drift from that one.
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
			ShapeChatPart(&s, part)
			return true
		})
		anyTextOrMedia = s.TextBlocks+s.ImageBase64+s.ImageURL+s.DocumentBase64+s.DocumentFile > 0
	case schema.IsResponses(wire):
		content.ForEach(func(_, part gjson.Result) bool {
			switch part.Get("type").Str {
			case "input_text", "output_text":
				texts = append(texts, part.Get("text").Str)
			}
			ShapeResponsesPart(&s, part)
			return true
		})
		anyTextOrMedia = s.TextBlocks+s.ImageBase64+s.ImageURL+s.ImageFile+s.DocumentBase64+s.DocumentURL+s.DocumentFile > 0
	default:
		content.ForEach(func(_, b gjson.Result) bool {
			if b.Get("type").Str == "text" {
				texts = append(texts, b.Get("text").Str)
			}
			ShapeAnthropicBlock(&s, b)
			return true
		})
		anyTextOrMedia = s.TextBlocks+s.ThinkingBlocks+s.ImageBase64+s.ImageURL+s.ImageFile+s.DocumentBase64+s.DocumentURL+s.DocumentFile+s.DocumentText > 0
	}
	anyToolResult = s.ToolResultBlocks > 0
	allToolResult = anyToolResult && !anyTextOrMedia
	return false, anyToolResult, allToolResult, anyTextOrMedia, texts
}

// The three marker patterns TeammateMarker/BackgroundFinishMarker read. Copies of waitcause's own
// identically-named unexported vars (waitcause.go): this file's own doc comment explains why they
// are copies, not a shared var -- importing waitcause here for them would drag in its apply
// dependency, which eventfacts' own boundary test forbids. Keep the three patterns in sync with
// waitcause.go by hand if either ever changes; a test drifting one out of step from the other would
// show up as this package and waitcause disagreeing on the same real request, which is the
// standard this file already has to meet since it is Cortex's own classification of a request
// waitcause's keep-alive logic also sees.
var (
	eventTeammateMarkerRE   = regexp.MustCompile(`<teammate-message|<cross-session-message`)
	eventTaskNotifMarkerRE  = regexp.MustCompile(`<task-notification>`)
	eventAgentMessageFromRE = regexp.MustCompile(`<agent-message\s+from="([^"]+)"`)
)

// TeammateMarker and BackgroundFinishMarker are the two textual markers trigger.kind's own rule
// table needs off the last transcript entry's text (events.md §6.5.1: "a teammate's message", "a
// background task's own finish signal"). Both are pure text matches; no state, no lock. See this
// file's own doc comment for why they are copies of waitcause's identically-named functions rather
// than a call into that package.
func TeammateMarker(cl agent.Client, text string) bool {
	return eventTeammateMarkerRE.MatchString(text) || cl.Injected().IsTeammate(text)
}

func BackgroundFinishMarker(text string) bool {
	return eventTaskNotifMarkerRE.MatchString(text) || eventAgentMessageFromRE.MatchString(text)
}
