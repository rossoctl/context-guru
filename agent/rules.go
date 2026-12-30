package agent

import (
	"strings"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/agent/claudecode"
	"github.com/rossoctl/context-guru/agent/codex"
)

// The rules below name tools and injected text that one client sends. They sit here, and in the
// client's own package, so library code asks the Client and names no client itself.
//
// Fallback, for every rule here: a client with no rule of its own gets Claude Code's rule, except
// AsksHuman and IsQuestionTool, where it gets the union of Claude Code's and Codex's lists. This is
// what the code did before the rules moved. It is also what a zero Client gets, which is what a
// reader with no request at hand (a stored row, an offline transcript) passes. No source shows
// that Codex, OpenCode, Pi or Bob send different text or tool names, so none has its own rule yet.
// A client gets its own rule only when a source and version support it (CLAUDE.md, Client-specific code).

var (
	claudeSubagentTools = set(claudecode.SubagentTools)
	claudeBuiltinTools  = set(claudecode.BuiltinTools)
	claudeBuiltinTypes  = set(claudecode.BuiltinSubagentTypes)
	claudeAsk           = set(claudecode.AskHumanTools)
	codexAsk            = set(codex.AskHumanTools)
	claudeQuestion      = set(claudecode.QuestionTools)
	codexQuestion       = set(codex.QuestionTools)
	// unknownAsk is for a request whose client is not named: a tool of either client that waits on a
	// person reads as a wait on a person, as it did before the rules moved.
	unknownAsk = set(append(append([]string(nil), claudecode.AskHumanTools...), codex.AskHumanTools...))
)

func set(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// IsSubagentTool reports whether a call to tool starts a subagent. Claude Code: Agent and Task.
func (c Client) IsSubagentTool(tool string) bool { return claudeSubagentTools[tool] }

// SubagentTypeField is the argument of a subagent call that names the subagent's type.
func (c Client) SubagentTypeField() string { return claudecode.SubagentTypeField }

// IsBuiltinSubagentType reports whether t is a subagent type that ships with the client.
func (c Client) IsBuiltinSubagentType(t string) bool { return claudeBuiltinTypes[t] }

// IsBuiltinTool reports whether tool is a tool the client ships, one a user cannot remove without
// breaking the agent. Claude Code's list includes its own ToolSearch.
func (c Client) IsBuiltinTool(tool string) bool { return claudeBuiltinTools[tool] }

// IsToolSearch reports whether tool is the client's own client-side tool search, the tool the
// client itself calls to load a declaration it deferred (Claude Code: ToolSearch). Same fallback
// as IsBuiltinTool: a client with no rule of its own gets Claude Code's name, not false, since no
// source shows another client needs a different one yet (CLAUDE.md, Client-specific code) -- so a
// non-Claude-Code client whose own tool happens to be named ToolSearch would also match.
func (c Client) IsToolSearch(tool string) bool { return tool == claudecode.ToolSearch }

// AsksHuman reports whether a call to tool waits on a person, not on the tool. Claude Code:
// AskUserQuestion and ExitPlanMode. Codex: request_user_input. A request whose client is not named
// (no User-Agent, a zero Client) takes both lists. The fallback for any other named client is the
// same union, so its behavior does not change.
func (c Client) AsksHuman(tool string) bool {
	switch c.Name {
	case ClientClaude:
		return claudeAsk[tool]
	case ClientCodex:
		return codexAsk[tool]
	}
	return unknownAsk[tool]
}

// IsQuestionTool reports whether a call to tool asks the person a question, not for an approval. It
// is one of the AsksHuman tools. The fallback is the same as AsksHuman's.
func (c Client) IsQuestionTool(tool string) bool {
	switch c.Name {
	case ClientClaude:
		return claudeQuestion[tool]
	case ClientCodex:
		return codexQuestion[tool]
	}
	return claudeQuestion[tool] || codexQuestion[tool]
}

// SkillLoad is how a client loads a skill into the transcript, so a reader can tell which skill a
// loaded body belongs to without reading the body.
type SkillLoad struct {
	// Tool is the tool the model calls to load a skill.
	Tool string
	// CallName reads the listed name of the skill off a call of that tool (a tool_use block).
	CallName func(call gjson.Result) string
	// BodyPrefix starts the role:user text part that carries the loaded body.
	BodyPrefix string
}

// SkillLoad is the client's skill-load rule. Claude Code: the Skill tool, the skill name in its input, and
// the text part that starts "Base directory for this skill:". Fallback for every other client: Claude Code's
// rule, as for the rules above. A client with no such tool never matches it, so no loaded body is found and
// nothing is sized.
func (c Client) SkillLoad() SkillLoad {
	return SkillLoad{Tool: claudecode.SkillTool, CallName: claudecode.SkillCallName, BodyPrefix: claudecode.SkillBodyPrefix}
}

// UserID is the per-person id the request body carries, or "". Only Claude Code sends it, in
// metadata.user_id. A body with none gives "": the same answer as the fallback for any client.
func (c Client) UserID(body []byte) string { return claudecode.UserID(body) }

// InjectedText is what a client injects into the transcript as if the user had typed it. The
// two lists differ in how they match, on purpose: a prefix marks a whole message as injected, and a
// tag encloses injected content inside a message that may also hold real user text.
type InjectedText struct {
	// Prefixes mark a message that starts with one of them as injected. Match after trimming
	// whitespace, ignoring case.
	Prefixes []string
	// Tags are element names (without the angle brackets) that enclose injected content.
	Tags []string
	// teammate are the prefixes that are another agent's message.
	teammate []string
	// whole matches a message that is injected by its exact shape, not by a prefix.
	whole func(normalized string) bool
}

// Injected is the client's injected-text rule. Claude Code: see claudecode.InjectedPrefixes and
// claudecode.WrapperTags.
func (c Client) Injected() InjectedText {
	return InjectedText{Prefixes: claudecode.InjectedPrefixes, Tags: claudecode.WrapperTags, teammate: claudecode.TeammatePrefixes, whole: claudecode.IsSkillReloadNotice}
}

// HasPrefix reports whether text starts, after trimming white space, with a prefix marker, or is
// injected by its exact shape.
func (t InjectedText) HasPrefix(text string) bool {
	n := strings.TrimSpace(text)
	for _, p := range t.Prefixes {
		if len(n) >= len(p) && strings.EqualFold(n[:len(p)], p) {
			return true
		}
	}
	return t.whole != nil && t.whole(n)
}

// HasExactPrefix is HasPrefix with the case kept. The wake check uses it: a person's prompt that
// starts with "api error" must not read as injected. The transcript reconstruction uses HasPrefix,
// which ignores case, because the list was built from its corpus that way. One list, two match modes.
func (t InjectedText) HasExactPrefix(text string) bool {
	n := strings.TrimSpace(text)
	for _, p := range t.Prefixes {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return t.whole != nil && t.whole(n)
}

// IsTeammate reports whether text starts with another agent's message (a coordinator, a teammate or
// another session), case kept.
func (t InjectedText) IsTeammate(text string) bool {
	n := strings.TrimSpace(text)
	for _, p := range t.teammate {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// HasTag reports whether text holds the opening of an enclosing tag anywhere, case-sensitive.
func (t InjectedText) HasTag(text string) bool {
	for _, tag := range t.Tags {
		if strings.Contains(text, "<"+tag) {
			return true
		}
	}
	return false
}

// IsInjectedOnlyBlock reports whether a user text block is only client-injected packaging that sits
// beside the person's own text, such as Claude Code's <system-reminder> block, so a reader that
// asks "is this message only a short reply?" may ignore it.
//
// Fallback: false for every client but Claude Code, and for a zero Client. The reader then treats
// any extra block as more than a short reply, which is the generic result and never wrong. This
// rule does not use the union of the other rules above, on purpose: no source shows another
// client adds such a block.
func (c Client) IsInjectedOnlyBlock(text string) bool {
	return c.Name == ClientClaude && claudecode.IsReminderBlock(text)
}

// MarksSubagents reports whether the client sends an agent id on every subagent request, so that a
// request with no agent id is the main agent. The thread tracker uses it to give the main agent
// back the thread id "" after a re-key (thread.ClientFacts, #1906).
//
// Claude Code: true. The header x-claude-code-agent-id (AgentHeader) is present on every subagent
// request and absent on the main thread. Source: seen on the wire with Claude Code 2.1.294
// (agent/claudecode/claudecode.go). The same fact backs WantsEffortGuide.
//
// Fallback, for every other client and for no signal (a zero Client, a host with no headers, the
// bifrost adapter): false. Codex, OpenCode, Pi and Bob send no such mark on every subagent request,
// so a request with tools and no agent id can be a fork. The thread rules then stay as they were.
func (c Client) MarksSubagents() bool {
	return c.Name == ClientClaude
}

// WantsEffortGuide reports whether this request is one that gets the effort guide (package
// effortoffer): a request of the MAIN session of a client whose model can start subagents with an
// `effort` setting and make effort offers.
//
// Claude Code: a request with the client name `claude` and no subagent id. A subagent request of
// Claude Code carries the header x-claude-code-agent-id (AgentHeader). The main thread carries none.
// Source for the header: seen on the wire with Claude Code 2.1.294 (agent/claudecode/claudecode.go).
// The guide text names the Agent tool and its `effort` setting. That comes from Context Guru's
// subagent-effort guidance and is not checked against a Claude Code source.
//
// Fallback, for every other client and for no signal (a zero Client, a host with no headers): false,
// so the request gets no block. The guide names Claude Code's Agent tool, so the text is wrong for
// another client. No block is also the safe side: it leaves the request as the client sent it.
// A subagent of Claude Code is the same as any other no-block case.
func (c Client) WantsEffortGuide() bool {
	return c.Name == ClientClaude && c.SubagentID() == ""
}
