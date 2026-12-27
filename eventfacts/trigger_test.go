package eventfacts

import (
	"testing"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/schema"
)

func TestClassifyRetryByBodyHash(t *testing.T) {
	ts := NewTriggerState()
	key := "t1\x00s1\x00main"
	ts.Classify(key, TriggerInput{BodyHash: 42, HasBodyHash: true})
	got := ts.Classify(key, TriggerInput{BodyHash: 42, HasBodyHash: true, AnyTextOrMedia: true})
	if got.Kind != "retry" || got.Basis != "structure" {
		t.Errorf("Classify = %+v, want retry/structure", got)
	}
}

func TestClassifyRetryByHeaderBeatsStructure(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("t1\x00s1\x00main", TriggerInput{RetryCount: 1})
	if got.Kind != "retry" || got.Basis != "header" {
		t.Errorf("Classify = %+v, want retry/header", got)
	}
}

func TestClassifyNoRetryOnDifferentBodyHash(t *testing.T) {
	ts := NewTriggerState()
	key := "t1\x00s1\x00main"
	ts.Classify(key, TriggerInput{BodyHash: 1, HasBodyHash: true})
	got := ts.Classify(key, TriggerInput{BodyHash: 2, HasBodyHash: true, AnyTextOrMedia: true})
	if got.Kind != "user_prompt" {
		t.Errorf("Classify = %+v, want user_prompt (different body hash is not a retry)", got)
	}
}

func TestClassifyCompaction(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("k", TriggerInput{Compaction: true})
	if got.Kind != "compaction" || got.Basis != "other" {
		t.Errorf("Classify = %+v, want compaction/other", got)
	}
}

func TestClassifySubagentStart(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("k", TriggerInput{HasParent: true})
	if got.Kind != "subagent_start" || got.Basis != "structure" {
		t.Errorf("Classify = %+v, want subagent_start/structure", got)
	}
}

func TestClassifySideCallNeedsAThreadThatHadTools(t *testing.T) {
	ts := NewTriggerState()
	key := "k"
	// First request: has tools, 3 messages -- sets hadTools, matches no earlier rule (falls to other).
	first := ts.Classify(key, TriggerInput{HasTools: true, MsgCount: 3})
	if first.Kind != "other" {
		t.Fatalf("first Classify = %+v, want other", first)
	}
	// Second request: no tools, <=2 messages, same thread that had tools -- side_call.
	got := ts.Classify(key, TriggerInput{HasTools: false, MsgCount: 2})
	if got.Kind != "side_call" || got.Basis != "heuristic" {
		t.Errorf("Classify = %+v, want side_call/heuristic", got)
	}
}

func TestClassifyNoSideCallWithoutPriorTools(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("k", TriggerInput{HasTools: false, MsgCount: 1})
	if got.Kind == "side_call" {
		t.Errorf("Classify = %+v, want not side_call: this thread never had tools", got)
	}
}

func TestClassifyBackgroundBeatsTeammate(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("k", TriggerInput{BackgroundFinished: true, Teammate: true})
	if got.Kind != "background" {
		t.Errorf("Classify = %+v, want background (checked before teammate)", got)
	}
}

func TestClassifyTeammate(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("k", TriggerInput{Teammate: true})
	if got.Kind != "teammate" || got.Basis != "structure" {
		t.Errorf("Classify = %+v, want teammate/structure", got)
	}
}

func TestClassifyToolResult(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("k", TriggerInput{AnyToolResult: true, AllToolResult: true})
	if got.Kind != "tool_result" {
		t.Errorf("Classify = %+v, want tool_result", got)
	}
}

func TestClassifyUserPrompt(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("k", TriggerInput{AnyTextOrMedia: true})
	if got.Kind != "user_prompt" {
		t.Errorf("Classify = %+v, want user_prompt", got)
	}
}

func TestClassifyMixed(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("k", TriggerInput{AnyToolResult: true, AnyTextOrMedia: true, AllToolResult: false})
	if got.Kind != "mixed" {
		t.Errorf("Classify = %+v, want mixed", got)
	}
}

func TestClassifyContinuationByPrefill(t *testing.T) {
	ts := NewTriggerState()
	got := ts.Classify("k", TriggerInput{LastEntryIsAssistant: true})
	if got.Kind != "continuation" {
		t.Errorf("Classify = %+v, want continuation", got)
	}
}

func TestClassifyContinuationByPreviousStopReason(t *testing.T) {
	ts := NewTriggerState()
	key := "k"
	ts.RecordStopReason(key, "max_tokens")
	got := ts.Classify(key, TriggerInput{})
	if got.Kind != "continuation" {
		t.Errorf("Classify = %+v, want continuation (previous response stopped on max_tokens)", got)
	}
}

func TestClassifyOtherStopReasonIsNotContinuation(t *testing.T) {
	ts := NewTriggerState()
	key := "k"
	ts.RecordStopReason(key, "end_turn")
	got := ts.Classify(key, TriggerInput{})
	if got.Kind != "other" {
		t.Errorf("Classify = %+v, want other", got)
	}
}

func TestClassifyNilStateStillClassifiesWithoutHistory(t *testing.T) {
	var ts *TriggerState
	got := ts.Classify("k", TriggerInput{AnyTextOrMedia: true})
	if got.Kind != "user_prompt" {
		t.Errorf("Classify on nil state = %+v, want user_prompt", got)
	}
	ts.RecordStopReason("k", "max_tokens") // must not panic
}

func TestBuildTriggerInputAnthropicUserPrompt(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"please fix the failing test"}]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if in.MsgCount != 1 || !in.AnyTextOrMedia || in.AnyToolResult {
		t.Errorf("in = %+v, want MsgCount=1 AnyTextOrMedia=true AnyToolResult=false", in)
	}
	if in.LastEntryIsAssistant {
		t.Errorf("in = %+v, want LastEntryIsAssistant=false", in)
	}
}

func TestBuildTriggerInputAnthropicToolResultOnly(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"ok"}]}
	]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if !in.AnyToolResult || !in.AllToolResult || in.AnyTextOrMedia {
		t.Errorf("in = %+v, want AnyToolResult=true AllToolResult=true AnyTextOrMedia=false", in)
	}
}

// context-guru#1833: a trailing bare role:"system" entry (the Claude Agent SDK's own
// remaining-budget reminder, appended after every turn) must not make a real tool_result read as
// a user_prompt.
func TestBuildTriggerInputSkipsTrailingSystemNoiseEntry(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"ok"}]},
		{"role":"system","content":"<system-reminder><total_tokens>9000 tokens left</total_tokens></system-reminder>"}
	]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if !in.AnyToolResult || !in.AllToolResult || in.AnyTextOrMedia {
		t.Errorf("in = %+v, want AnyToolResult=true AllToolResult=true AnyTextOrMedia=false", in)
	}
	if in.MsgCount != 3 {
		t.Errorf("MsgCount = %d, want 3 (the noise entry still counts)", in.MsgCount)
	}
}

// Every entry is noise: BuildTriggerInput must not guess a shape from the system entry itself.
func TestBuildTriggerInputAllSystemNoiseGivesZeroShape(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"system","content":"<system-reminder><total_tokens>9000 tokens left</total_tokens></system-reminder>"}
	]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if in.AnyToolResult || in.AnyTextOrMedia || in.LastEntryIsAssistant {
		t.Errorf("in = %+v, want every shape field false", in)
	}
}

func TestBuildTriggerInputAnthropicMixed(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"tu_1","content":"ok"},
			{"type":"text","text":"also please check the other file"}
		]}
	]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if !in.AnyToolResult || in.AllToolResult || !in.AnyTextOrMedia {
		t.Errorf("in = %+v, want AnyToolResult=true AllToolResult=false AnyTextOrMedia=true", in)
	}
}

func TestBuildTriggerInputAnthropicPrefillContinuation(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":"please write a haiku"},
		{"role":"assistant","content":"Autumn leaves falling"}
	]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if !in.LastEntryIsAssistant {
		t.Errorf("in = %+v, want LastEntryIsAssistant=true", in)
	}
}

func TestBuildTriggerInputChatCompletionsToolMessage(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}
	]}`)
	in := BuildTriggerInput(schema.WireOpenAI, body, false, false, 0, 0, false, agent.Client{})
	if !in.AnyToolResult || !in.AllToolResult {
		t.Errorf("in = %+v, want a pure tool_result last message", in)
	}
}

// context-guru#1833: the same trailing-noise skip on the Chat Completions wire, where each
// tool result is its own entry (unlike Anthropic's one shared message).
func TestBuildTriggerInputChatCompletionsSkipsTrailingSystemNoiseEntry(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"},
		{"role":"system","content":"<system-reminder><total_tokens>9000 tokens left</total_tokens></system-reminder>"}
	]}`)
	in := BuildTriggerInput(schema.WireOpenAI, body, false, false, 0, 0, false, agent.Client{})
	if !in.AnyToolResult || !in.AllToolResult {
		t.Errorf("in = %+v, want a pure tool_result last substantive message", in)
	}
}

func TestBuildTriggerInputResponsesFunctionCallOutput(t *testing.T) {
	body := []byte(`{"input":[
		{"type":"function_call","call_id":"c1","name":"bash","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"ok"}
	]}`)
	in := BuildTriggerInput(schema.WireResponses, body, false, false, 0, 0, false, agent.Client{})
	if !in.AnyToolResult || !in.AllToolResult {
		t.Errorf("in = %+v, want a pure tool_result last item", in)
	}
}

func TestBuildTriggerInputHasToolsFromTopLevelArray(t *testing.T) {
	body := []byte(`{"tools":[{"name":"Bash"}],"messages":[{"role":"user","content":"hi"}]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if !in.HasTools {
		t.Errorf("in.HasTools = false, want true")
	}
}

func TestBuildTriggerInputNoTranscriptIsZeroMsgCount(t *testing.T) {
	in := BuildTriggerInput(schema.WireAnthropic, []byte(`not json`), false, false, 0, 0, false, agent.Client{})
	if in.MsgCount != 0 || in.AnyToolResult || in.AnyTextOrMedia || in.LastEntryIsAssistant {
		t.Errorf("in = %+v, want the zero value", in)
	}
}

func TestBuildTriggerInputBackgroundMarker(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"<task-notification>done</task-notification>"}]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if !in.BackgroundFinished {
		t.Errorf("in.BackgroundFinished = false, want true")
	}
}

func TestBuildTriggerInputTeammateMarker(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"<teammate-message from=\"peer\">hi</teammate-message>"}]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if !in.Teammate {
		t.Errorf("in.Teammate = false, want true")
	}
}

func TestBuildTriggerInputToolResultsByName(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","content":[
			{"type":"tool_use","id":"tu_1","name":"Read","input":{}},
			{"type":"tool_use","id":"tu_2","name":"Bash","input":{}}
		]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"tu_1","content":"short"},
			{"type":"tool_result","tool_use_id":"tu_2","content":"a longer result","is_error":true}
		]}
	]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if in.ToolResultsBy["Read"] != 1 || in.ToolResultsBy["Bash"] != 1 {
		t.Errorf("in.ToolResultsBy = %+v, want Read=1 Bash=1", in.ToolResultsBy)
	}
	if in.ToolErrors == nil || *in.ToolErrors != 1 {
		t.Errorf("in.ToolErrors = %v, want 1", in.ToolErrors)
	}
	want := len("short") + len("a longer result")
	if in.ToolResultBytes == nil || *in.ToolResultBytes != want {
		t.Errorf("in.ToolResultBytes = %v, want %d", in.ToolResultBytes, want)
	}
	if in.Parallel == nil || !*in.Parallel {
		t.Errorf("in.Parallel = %v, want true (two calls returned together)", in.Parallel)
	}
}

func TestBuildTriggerInputSingleToolResultIsNotParallel(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"ok"}]}
	]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if in.Parallel == nil || *in.Parallel {
		t.Errorf("in.Parallel = %v, want false", in.Parallel)
	}
}

func TestBuildTriggerInputToolErrorsAbsentOnChatCompletions(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"Bash","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}
	]}`)
	in := BuildTriggerInput(schema.WireOpenAI, body, false, false, 0, 0, false, agent.Client{})
	if in.ToolErrors != nil {
		t.Errorf("in.ToolErrors = %v, want nil (Chat Completions has no is_error signal)", in.ToolErrors)
	}
	if in.ToolResultsBy["Bash"] != 1 {
		t.Errorf("in.ToolResultsBy = %+v, want Bash=1", in.ToolResultsBy)
	}
}

func TestBuildTriggerInputOrphanedResultIsLeftOut(t *testing.T) {
	// A tool_result whose call this body no longer carries (compacted away): left out of the
	// map rather than keyed by a guess.
	body := []byte(`{"messages":[
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_missing","content":"ok"}]}
	]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if len(in.ToolResultsBy) != 0 {
		t.Errorf("in.ToolResultsBy = %+v, want empty", in.ToolResultsBy)
	}
	if in.ToolResultBytes != nil || in.ToolErrors != nil {
		t.Errorf("ToolResultBytes/ToolErrors = %v/%v, want nil/nil: no resolvable result", in.ToolResultBytes, in.ToolErrors)
	}
}

func TestBuildTriggerInputNoToolResultLeavesTriggerFieldsNil(t *testing.T) {
	in := BuildTriggerInput(schema.WireAnthropic, []byte(`{"messages":[{"role":"user","content":"hi"}]}`), false, false, 0, 0, false, agent.Client{})
	if in.ToolResultsBy != nil || in.ToolErrors != nil || in.ToolResultBytes != nil || in.Parallel != nil {
		t.Errorf("in = %+v, want all four tool-keyed fields nil/empty", in)
	}
}

// TestBuildTriggerInputChatCompletionsParallelBothReturned pins round-1 review's fix (both
// reviewers): Chat Completions puts one result per role:"tool" message, so a parallel pair's
// results span two trailing indices, not one. Both results must be counted and Parallel must be
// true.
func TestBuildTriggerInputChatCompletionsParallelBothReturned(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"Read","arguments":"{}"}},
			{"id":"c2","type":"function","function":{"name":"Bash","arguments":"{}"}}
		]},
		{"role":"tool","tool_call_id":"c1","content":"short"},
		{"role":"tool","tool_call_id":"c2","content":"a longer result"}
	]}`)
	in := BuildTriggerInput(schema.WireOpenAI, body, false, false, 0, 0, false, agent.Client{})
	if in.ToolResultsBy["Read"] != 1 || in.ToolResultsBy["Bash"] != 1 {
		t.Errorf("in.ToolResultsBy = %+v, want Read=1 Bash=1", in.ToolResultsBy)
	}
	want := len("short") + len("a longer result")
	if in.ToolResultBytes == nil || *in.ToolResultBytes != want {
		t.Errorf("in.ToolResultBytes = %v, want %d", in.ToolResultBytes, want)
	}
	if in.Parallel == nil || !*in.Parallel {
		t.Errorf("in.Parallel = %v, want true (two calls returned together)", in.Parallel)
	}
}

// TestBuildTriggerInputChatCompletionsParallelOneOfTwoReturned pins the second half of the rule:
// a parallel call pair with only one result back so far is NOT "returned together".
func TestBuildTriggerInputChatCompletionsParallelOneOfTwoReturned(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"Read","arguments":"{}"}},
			{"id":"c2","type":"function","function":{"name":"Bash","arguments":"{}"}}
		]},
		{"role":"tool","tool_call_id":"c1","content":"short"}
	]}`)
	in := BuildTriggerInput(schema.WireOpenAI, body, false, false, 0, 0, false, agent.Client{})
	if in.Parallel == nil || *in.Parallel {
		t.Errorf("in.Parallel = %v, want false: only one of the two results is back", in.Parallel)
	}
}

// TestBuildTriggerInputResponsesParallelBothReturned mirrors the Chat case on the Responses wire,
// where each function_call_output is also its own input item.
func TestBuildTriggerInputResponsesParallelBothReturned(t *testing.T) {
	body := []byte(`{"input":[
		{"type":"function_call","call_id":"c1","name":"Read","arguments":"{}"},
		{"type":"function_call","call_id":"c2","name":"Bash","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"short"},
		{"type":"function_call_output","call_id":"c2","output":"a longer result"}
	]}`)
	in := BuildTriggerInput(schema.WireResponses, body, false, false, 0, 0, false, agent.Client{})
	if in.ToolResultsBy["Read"] != 1 || in.ToolResultsBy["Bash"] != 1 {
		t.Errorf("in.ToolResultsBy = %+v, want Read=1 Bash=1", in.ToolResultsBy)
	}
	if in.Parallel == nil || !*in.Parallel {
		t.Errorf("in.Parallel = %v, want true (two calls returned together)", in.Parallel)
	}
}

// TestBuildTriggerInputAnthropicOneOfTwoReturnedIsNotParallel pins the second half of the rule on
// Anthropic too: a parallel call pair with only one tool_result block back is not "together".
func TestBuildTriggerInputAnthropicOneOfTwoReturnedIsNotParallel(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","content":[
			{"type":"tool_use","id":"tu_1","name":"Read","input":{}},
			{"type":"tool_use","id":"tu_2","name":"Bash","input":{}}
		]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"ok"}]}
	]}`)
	in := BuildTriggerInput(schema.WireAnthropic, body, false, false, 0, 0, false, agent.Client{})
	if in.Parallel == nil || *in.Parallel {
		t.Errorf("in.Parallel = %v, want false: only one of the two results is back", in.Parallel)
	}
}

func TestClassifyCarriesToolKeyedFieldsThrough(t *testing.T) {
	ts := NewTriggerState()
	by := map[string]int{"Bash": 1}
	errs, bytes := 1, 42
	parallel := true
	got := ts.Classify("k", TriggerInput{
		AnyToolResult: true, AllToolResult: true,
		ToolResultsBy: by, ToolErrors: &errs, ToolResultBytes: &bytes, Parallel: &parallel,
	})
	if got.Kind != "tool_result" {
		t.Fatalf("Kind = %q, want tool_result", got.Kind)
	}
	if got.ToolResultsBy["Bash"] != 1 || got.ToolErrors == nil || *got.ToolErrors != 1 ||
		got.ToolResultBytes == nil || *got.ToolResultBytes != 42 || got.Parallel == nil || !*got.Parallel {
		t.Errorf("Classify did not carry the tool-keyed fields through: %+v", got)
	}
}
