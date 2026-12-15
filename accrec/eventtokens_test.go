package accrec

import (
	"testing"

	"github.com/rossoctl/context-guru/internal/tokens"
)

func TestBuildTokenCountsAbsentWhenNoConversation(t *testing.T) {
	for _, raw := range [][]byte{nil, []byte(``), []byte(`not json`), []byte(`{}`), []byte(`{"messages":"nope"}`)} {
		tl, sy, ms, basis := BuildTokenCounts(raw)
		if tl != nil || sy != nil || ms != nil || basis != "" {
			t.Errorf("raw=%q: got (%v,%v,%v,%q), want all absent", raw, tl, sy, ms, basis)
		}
	}
}

func TestBuildTokenCountsAnthropicSystemString(t *testing.T) {
	body := []byte(`{
		"tools":[{"name":"Bash","input_schema":{"type":"object"}}],
		"system":"be helpful",
		"messages":[{"role":"user","content":"hi"}]
	}`)
	tl, sy, ms, basis := BuildTokenCounts(body)
	if basis != "estimate" {
		t.Fatalf("basis = %q, want estimate", basis)
	}
	if tl == nil || *tl != tokens.Count(`{"name":"Bash","input_schema":{"type":"object"}}`) {
		t.Errorf("tools tokens = %v, want the one declaration's own count", tl)
	}
	if sy == nil || *sy != tokens.Count(`"be helpful"`) {
		t.Errorf("system tokens = %v, want the system string's own count", sy)
	}
	if ms == nil || *ms != tokens.Count(`{"role":"user","content":"hi"}`) {
		t.Errorf("messages tokens = %v, want the one message's own count", ms)
	}
}

func TestBuildTokenCountsAnthropicSystemArray(t *testing.T) {
	body := []byte(`{
		"system":[{"type":"text","text":"a"},{"type":"text","text":"b"}],
		"messages":[{"role":"user","content":"hi"}]
	}`)
	_, sy, _, _ := BuildTokenCounts(body)
	want := tokens.Count(`{"type":"text","text":"a"}`) + tokens.Count(`{"type":"text","text":"b"}`)
	if sy == nil || *sy != want {
		t.Errorf("system tokens = %v, want %d (sum of both blocks)", sy, want)
	}
}

func TestBuildTokenCountsNoSystemIsRealZeroNotAbsent(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
	tl, sy, ms, basis := BuildTokenCounts(body)
	if basis != "estimate" {
		t.Fatalf("basis = %q, want estimate", basis)
	}
	if tl == nil || *tl != 0 {
		t.Errorf("tools tokens = %v, want a real 0 (no tools declared, not absent)", tl)
	}
	if sy == nil || *sy != 0 {
		t.Errorf("system tokens = %v, want a real 0 (no system prompt, not absent)", sy)
	}
	if ms == nil {
		t.Error("messages tokens = nil, want a real count")
	}
}

func TestBuildTokenCountsChatCompletionsHasNoSystemSection(t *testing.T) {
	// Chat Completions has no top-level "system": a system-role message is counted as part of
	// "messages" (accwire's own scan finds no "system" key on this wire), so system tokens read a
	// real 0, the same way body.*.system.count does on this wire (Sub-plan C6a's own A-sourced
	// facts).
	body := []byte(`{
		"tools":[{"type":"function","function":{"name":"Bash","parameters":{}}}],
		"messages":[
			{"role":"system","content":"be helpful"},
			{"role":"user","content":"hi"}
		]
	}`)
	tl, sy, ms, basis := BuildTokenCounts(body)
	if basis != "estimate" {
		t.Fatalf("basis = %q, want estimate", basis)
	}
	if sy == nil || *sy != 0 {
		t.Errorf("system tokens = %v, want 0 (Chat has no system section)", sy)
	}
	wantMs := tokens.Count(`{"role":"system","content":"be helpful"}`) + tokens.Count(`{"role":"user","content":"hi"}`)
	if ms == nil || *ms != wantMs {
		t.Errorf("messages tokens = %v, want %d (the system-role message counts as a message)", ms, wantMs)
	}
	if tl == nil || *tl != tokens.Count(`{"type":"function","function":{"name":"Bash","parameters":{}}}`) {
		t.Errorf("tools tokens = %v, want the one declaration's own count", tl)
	}
}

func TestBuildTokenCountsResponsesInstructionsAndInput(t *testing.T) {
	body := []byte(`{
		"instructions":"be helpful",
		"input":[{"type":"message","role":"user","content":"hi"}]
	}`)
	_, sy, ms, basis := BuildTokenCounts(body)
	if basis != "estimate" {
		t.Fatalf("basis = %q, want estimate", basis)
	}
	if sy == nil || *sy != tokens.Count(`"be helpful"`) {
		t.Errorf("system tokens = %v, want the instructions string's own count", sy)
	}
	wantMs := tokens.Count(`{"type":"message","role":"user","content":"hi"}`)
	if ms == nil || *ms != wantMs {
		t.Errorf("messages tokens = %v, want %d", ms, wantMs)
	}
}

func TestBuildTokenCountsResponsesStringInput(t *testing.T) {
	body := []byte(`{"input":"hi there"}`)
	_, _, ms, basis := BuildTokenCounts(body)
	if basis != "estimate" {
		t.Fatalf("basis = %q, want estimate", basis)
	}
	if ms == nil || *ms != tokens.Count(`"hi there"`) {
		t.Errorf("messages tokens = %v, want the whole string input's own count", ms)
	}
}
