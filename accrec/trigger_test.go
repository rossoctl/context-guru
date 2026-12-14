package accrec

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
