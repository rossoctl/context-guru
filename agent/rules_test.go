package agent

import (
	"net/http"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/agent/claudecode"
)

func TestBuiltinToolsIncludeToolSearch(t *testing.T) {
	c := Client{}
	for _, name := range append([]string{"ToolSearch"}, claudecode.BuiltinTools...) {
		if !c.IsBuiltinTool(name) {
			t.Errorf("IsBuiltinTool(%q) = false", name)
		}
	}
	// A name that only looks built-in stays off the list (see claudecode.BuiltinTools).
	for _, name := range []string{"Workflow", "ScheduleWakeup", "mcp__x__Read", ""} {
		if c.IsBuiltinTool(name) {
			t.Errorf("IsBuiltinTool(%q) = true", name)
		}
	}
}

func TestSubagentRules(t *testing.T) {
	c := Client{}
	if !c.IsSubagentTool("Agent") || !c.IsSubagentTool("Task") || c.IsSubagentTool("Bash") {
		t.Error("subagent tools are Agent and Task")
	}
	if c.SubagentTypeField() != "subagent_type" {
		t.Errorf("SubagentTypeField = %q", c.SubagentTypeField())
	}
	if !c.IsBuiltinSubagentType("Explore") || c.IsBuiltinSubagentType("my-reviewer") {
		t.Error("builtin subagent types: Explore yes, a user's own no")
	}
}

// The ask-human tools are per client. A request with no named client takes both lists, as the
// code did before the lists moved.
func TestAsksHumanIsPerClient(t *testing.T) {
	claude := IdentifyUserAgent("claude-cli/2.1.319 (external, cli)")
	codex := IdentifyUserAgent("codex_cli_rs/0.160.0")
	for _, tc := range []struct {
		name string
		c    Client
		tool string
		want bool
	}{
		{"claude asks", claude, "AskUserQuestion", true},
		{"claude plan", claude, "ExitPlanMode", true},
		{"claude does not read the codex name", claude, "request_user_input", false},
		{"codex asks", codex, "request_user_input", true},
		{"codex does not read the claude name", codex, "AskUserQuestion", false},
		{"no client: claude name", Client{}, "AskUserQuestion", true},
		{"no client: codex name", Client{}, "request_user_input", true},
		{"unknown client: both", IdentifyUserAgent("curl/8"), "request_user_input", true},
		{"no ask tool", claude, "Bash", false},
	} {
		if got := tc.c.AsksHuman(tc.tool); got != tc.want {
			t.Errorf("%s: AsksHuman(%q) = %v, want %v", tc.name, tc.tool, got, tc.want)
		}
	}
	if !(Client{}).IsQuestionTool("request_user_input") || (Client{}).IsQuestionTool("ExitPlanMode") {
		t.Error("question tools: request_user_input yes, ExitPlanMode no")
	}
}

// Every client without its own rule gets Claude Code's injected text, so a request the code read
// as injected before the lists moved reads the same.
func TestInjectedTextFallsBackToClaudeCodes(t *testing.T) {
	for _, c := range []Client{{}, IdentifyUserAgent("claude-cli/2.1.319"), IdentifyUserAgent("codex_cli_rs/0.160.0"), IdentifyUserAgent("curl/8")} {
		inj := c.Injected()
		for _, in := range []string{
			"[Request interrupted by user]",
			"This session is being continued from a previous conversation that ran out of context.",
			"[SYSTEM NOTIFICATION - NOT USER INPUT] a task finished",
			"Continue from where you left off.",
			"The coordinator sent a message while you were working: hi",
			"Skill /fetch is already loaded above; instructions unchanged.",
		} {
			if !inj.HasPrefix(in) {
				t.Errorf("%q (client %q): HasPrefix = false", in, c.Label)
			}
		}
		for _, in := range []string{"<system-reminder>x", "a <local-command-caveat>y", "<command-name>/x"} {
			if !inj.HasTag(in) {
				t.Errorf("%q (client %q): HasTag = false", in, c.Label)
			}
		}
		for _, in := range []string{"please fix the bug", "Skill /a b is already loaded above; instructions unchanged"} {
			if inj.HasPrefix(in) {
				t.Errorf("%q read as injected", in)
			}
			if inj.HasTag(in) {
				t.Errorf("%q has a tag", in)
			}
		}
	}
}

func TestUserIDIsClaudeCodesBodyField(t *testing.T) {
	body := []byte(`{"metadata":{"user_id":"{\"session_id\":\"s1\"}"}}`)
	if got := (Client{}).UserID(body); got != `{"session_id":"s1"}` {
		t.Errorf("UserID = %q", got)
	}
	if got := (Client{}).UserID([]byte(`{"metadata":{"taskId":"x"}}`)); got != "" {
		t.Errorf("a body with no user_id gave %q", got)
	}
}

// TestSkillLoadRule: every client reads Claude Code's rule (the fallback), and the body marker is the one the
// injected-text list already holds, so a transcript reader drops the body and the cg-skills reader sizes it.
func TestSkillLoadRule(t *testing.T) {
	for _, c := range []Client{{}, {Name: ClientClaude}, {Name: ClientCodex}} {
		r := c.SkillLoad()
		call := gjson.Parse(`{"type":"tool_use","name":"Skill","input":{"skill":"cg-skills:effort-offer"}}`)
		if r.Tool != "Skill" || r.CallName(call) != "cg-skills:effort-offer" || r.BodyPrefix != "Base directory for this skill:" {
			t.Errorf("%q: SkillLoad = %+v", c.Name, r)
		}
		if !c.Injected().HasPrefix(r.BodyPrefix + " /x") {
			t.Errorf("%q: the body marker is not in the injected-text list", c.Name)
		}
	}
}

// The effort guide goes to the main session of Claude Code only. Every other case is the fallback: no block.
func TestWantsEffortGuide(t *testing.T) {
	cc := "claude-cli/2.1.300 (external, cli)"
	for _, tc := range []struct {
		name string
		h    http.Header
		want bool
	}{
		{"claude code main", http.Header{"User-Agent": {cc}}, true},
		{"claude code subagent", http.Header{"User-Agent": {cc}, "X-Claude-Code-Agent-Id": {"sub1"}}, false},
		{"claude code, an unusable agent header counts as main", http.Header{"User-Agent": {cc}, "X-Claude-Code-Agent-Id": {"bad id!"}}, true},
		{"no headers", nil, false},
		{"codex", http.Header{"User-Agent": {"codex_cli_rs/0.1"}, "Session-Id": {"s"}}, false},
		{"opencode", http.Header{"User-Agent": {"opencode/2.4.1"}}, false},
		{"unknown client", http.Header{"User-Agent": {"curl/8"}}, false},
	} {
		if got := Identify(tc.h).WantsEffortGuide(); got != tc.want {
			t.Errorf("%s: WantsEffortGuide = %v, want %v", tc.name, got, tc.want)
		}
	}
	if (Client{}).WantsEffortGuide() {
		t.Error("the zero Client gets the guide")
	}
}

// Claude Code marks every subagent request with an agent id, so a request with none is the main agent
// (thread.ClientFacts). Every other case is the fallback: false.
func TestMarksSubagents(t *testing.T) {
	cc := "claude-cli/2.1.300 (external, cli)"
	for _, tc := range []struct {
		name string
		h    http.Header
		want bool
	}{
		{"claude code main", http.Header{"User-Agent": {cc}}, true},
		{"claude code subagent", http.Header{"User-Agent": {cc}, "X-Claude-Code-Agent-Id": {"sub1"}}, true},
		{"no headers", nil, false},
		{"codex", http.Header{"User-Agent": {"codex_cli_rs/0.1"}, "Session-Id": {"s"}}, false},
		{"codex subagent", http.Header{"User-Agent": {"codex_cli_rs/0.1"}, "Thread-Id": {"t9"}, "X-Codex-Parent-Thread-Id": {"t0"}}, false},
		{"opencode", http.Header{"User-Agent": {"opencode/2.4.1"}}, false},
		{"pi", http.Header{"X-Context-Guru-Client": {"pi"}}, false},
		{"bob", http.Header{"User-Agent": {"BobShell/1.0"}}, false},
		{"unknown client", http.Header{"User-Agent": {"curl/8"}}, false},
	} {
		if got := Identify(tc.h).MarksSubagents(); got != tc.want {
			t.Errorf("%s: MarksSubagents = %v, want %v", tc.name, got, tc.want)
		}
	}
	if (Client{}).MarksSubagents() {
		t.Error("the zero Client marks its subagents")
	}
}
