# Client coverage

This page says, for each client and each client-specific feature, what the code does today.
`CLAUDE.md`, *Client-specific code*, says when to update it.

- **covered:** the code uses the client's own signal.
- **fallback:** the code uses the generic result. A note says what it is.
- **n/a:** the feature does not apply to this client.

For what each harness supports in total, see [What each harness supports](reference/harness-support.md).

Checked against main on 2026-11-25. The release check keeps this table current.

## By client

| Client | Subagent thread | Wait cause | Session key | Lifecycle signals | Compaction detection | Label | Our tools: inject and in-band answer |
|---|---|---|---|---|---|---|---|
| Claude Code | covered | covered | covered | covered | covered | covered | not checked |
| Codex | covered: `thread-id` with `x-codex-parent-thread-id` (`agent.Client.SubagentID`) | covered: `request_user_input` and the terminal markers (Codex client only). An end turn with nothing open reads `unknown` | covered: `session-id` header | covered (no notification) | covered: `request_kind` in the client metadata | covered | fallback: continuations go over WebSocket; the proxy answers 426 and the client falls back to full-history HTTP. A fail-open in a stream hands back the raw call; the client returns an error to the model and continues (see notes) |
| OpenCode | covered: `x-opencode-parent-session-id`; the thread id is `x-opencode-session-id` | fallback: an end turn with nothing open reads `unknown` (auto) | covered: `x-opencode-session-id` | covered | covered: plugin header `x-context-guru-request-kind` | covered: first User-Agent token (`opencode/<version>`) | fallback: same as Codex (WebSocket 426, then full-history HTTP; raw call on a fail-open, error to the model) |
| Pi | fallback: prefix match | fallback: an end turn with nothing open reads `unknown` (auto) | covered: plugin header | covered | covered: plugin header `x-context-guru-request-kind` | covered: `x-context-guru-client` | fallback: raw call on a fail-open; the client returns an error to the model and continues (from the report, not verified here). WebSocket: not checked |
| Bob | fallback | fallback: reads `human` | covered | fallback: start and compact only | covered | covered | not checked |

Notes:

- **Subagent thread** and **Wait cause** for Claude Code read `x-claude-code-agent-id` and the
  Claude Code markers. Codex and OpenCode name a subagent with their own headers (above).
  Codex adds its question tool and terminal markers. For a client that is not Claude Code or Bob,
  an end turn with nothing open reads `unknown`, not `human`. Pi and OpenCode have no wait-cause
  signal of their own yet.
- **Pi and OpenCode** send the session key in `x-context-guru-session`. The plugin sets it.
- **Bob** is on hold. Its fallbacks stay as they are.
- **One `agent.Identify` per request.** The host calls it once. Library code takes the `agent.Client`
  value and reads no header again.
- **Our tools** means the injected `context_guru_expand` tool and the in-band answer to its call.
  - Codex and OpenCode send continuations over WebSocket. The proxy answers the upgrade with 426
    (`proxy/proxy.go`, the WebSocket upgrade handler). Both clients then send the full history over
    HTTP on every turn, so the in-band answer works.
  - On a fail-open in the middle of a stream, the client gets the raw `context_guru_expand` call.
    Each client returns an "unknown tool" error to the model and continues the turn. The cost is
    one wasted turn per leaked call. Sources:
    Codex `codex-rs/core/src/tools/registry.rs:838-858` (f64f003);
    OpenCode `packages/ai/src/tool-runtime.ts:23-31` (2.4.1);
    Pi `dist/agent-loop.js:488-493` (from the report, not verified here).

## Rules that name one client's text, tools or fields

Each rule below lives in `agent/claudecode` (or `agent/codex`) and is read through `agent.Client`
(`agent/rules.go`). **fallback** for every rule here: a client with no rule of its own gets Claude
Code's rule, as the code did before the rules moved. The exception is the tools that wait on a
person (`AsksHuman`, `IsQuestionTool`): the fallback is the union of Claude Code's and Codex's lists. A zero `Client` (a stored row, an offline
transcript, a host that passes none) gets the same. No source shows that another client sends
different text, so only Claude Code has rules for these, and Codex has its own question tool.
One exception: the effort guide block. Its fallback is no block, because its text names Claude Code's Agent tool.

| Rule | Claude Code | Codex | OpenCode | Pi | Bob |
|---|---|---|---|---|---|
| Client label on a ping row and a trace span (`Client.Label`; no client gives `unknown`) | covered | covered | covered: first User-Agent token | covered: `pi` | covered |
| Injected text: prefixes and wrapper tags (`Client.Injected`; wake cause and transcript reconstruction) | covered | fallback: Claude Code's | fallback: Claude Code's | fallback: Claude Code's | fallback: Claude Code's |
| A user text block that is only client packaging, beside the person's reply (`Client.IsInjectedOnlyBlock`: Claude Code's `<system-reminder>` block; the effort offer ignores it when it reads a short reply) | covered (2.1.241 and 2.1.290 to 2.1.299, as `apply/reminder.go` cites) | fallback: none, so an extra block is more than a short reply | fallback | fallback | fallback |
| Subagent tool names and the subagent type field (`IsSubagentTool`) | covered: `Agent`, `Task` | fallback | fallback | fallback | fallback |
| Built-in subagent types (`IsBuiltinSubagentType`) | covered | fallback | fallback | fallback | fallback |
| Built-in tool list, with `ToolSearch` (`IsBuiltinTool`; also `tools.decl[].kind="builtin"` on the events stream, accrec.BuildToolDecls) | covered | fallback | fallback | fallback | fallback |
| Client-side tool search (`IsToolSearch`; `tools.decl[].search` on the events stream, accrec.BuildToolDecls) | covered: `ToolSearch` | fallback: Claude Code's | fallback | fallback | fallback |
| Tools that wait on a person (`AsksHuman`, `IsQuestionTool`) | covered: `AskUserQuestion`, `ExitPlanMode` | covered: `request_user_input` | fallback: both lists | fallback: both lists | fallback: both lists |
| Per-person id in the body (`Client.UserID`: `metadata.user_id`) | covered | fallback: the field is absent, so `""` | fallback | fallback | fallback |
| Client version (`Client.Version`), from the User-Agent `claude-cli/<version> (...)` (Claude Code 2.1.334 bundle). The learned compaction point expires when it changes (#1629) | covered | fallback: `""`, nothing learned | fallback | fallback | fallback |
| Learned compaction point (`compactionpoint.LearnKeyFor`): the billed input before the client's own compaction, kept for each client, model and route | covered | fallback: the table | fallback | fallback | fallback |
| Skill load (`Client.SkillLoad`): the Skill tool, its `skill` argument and the text that starts "Base directory for this skill:". The `cg-skills` reader sizes the loaded body from it (`apply/cgskills.go`) | covered | fallback: Claude Code's rule. A client with no Skill tool never matches, so no loaded body is found and none is sized | fallback | fallback | fallback |
| Effort guide block (`Client.WantsEffortGuide`; `effortoffer.AddGuide`): added to the `system` field of a main-session request only when the effort experiment is on | covered: the client name `claude` and no `x-claude-code-agent-id` header (the header is a subagent's; seen on the wire with Claude Code 2.1.294, `agent/claudecode/claudecode.go`). The text names the Agent tool and its `effort` setting: that comes from the subagent-effort guidance of Context Guru and is not checked against a Claude Code source | fallback: no block. The text names Claude Code's Agent tool, so it is wrong for another client | fallback: no block | fallback: no block | fallback: no block |
| Main agent takes thread `""` back after a re-key (`Client.MarksSubagents`; `thread.ClientFacts`, #1906) | covered: the client name `claude`. `x-claude-code-agent-id` is on every subagent request and absent on the main thread (seen on the wire with Claude Code 2.1.294, `agent/claudecode/claudecode.go`) | fallback: no hand-over, a header-less request with tools that matches no thread gets a `p:` id. Codex names a subagent only when it has a parent, so a fork cannot be told from the main agent | fallback: same | fallback: same | fallback: same |

- **Sources:** the injected prefixes and tags were read off real Claude Code transcripts (the
  corpus the comments in `agent/claudecode/inject.go` cite). The source file and version were not
  recorded when they were written. The Codex question tool is `openai/codex` f64f003,
  `codex-rs/core/src/tools/handlers/request_user_input_spec.rs`.
- **The two readers of injected text match on purpose in different ways.** The wake cause labels a
  whole block, so one tag anywhere or a prefix at the start makes it `system`. The transcript
  reconstruction keeps the real text next to a tag, so it strips tags and drops a message that
  starts with a prefix.
- **Compaction settings** (`compactionpoint`) stay where they are. The settings types of each
  client (`ClaudeCode`, `Bob`, `Codex`), their `Resolve` methods and `Settings.Pick` form one unit.
  `Resolve` returns `compactionpoint.Point`, and `Settings` holds the types. Moving the types into
  the agent packages makes those packages import `compactionpoint`, and `compactionpoint` import
  them: a cycle. Moving only the file readers would split the env names and file keys from the
  types they fill.
- **Claude Code assumed compaction point** (`compactionpoint`, `hint.go`, `assumed.go`).
  Source: Claude Code 2.1.334 bundle. A native 1M window is capped at N. N is the server flag
  `tengu_glimmering_blanket` (cached in `~/.claude.json`, `cachedGrowthBookFeatures`, valid 300,000
  to 1,000,000) or 400,000 when an env var stops server flags (`CLAUDE_CODE_USE_BEDROCK`, `_VERTEX`,
  `_FOUNDRY`, `_ANTHROPIC_AWS`, `_ANTHROPIC_GOOGLE_CLOUD`, `_MANTLE`, `_GATEWAY`,
  `CLAUDE_CODE_DISABLE_FEATURE_FLAGS`, `DISABLE_GROWTHBOOK`) or the flag gives nothing. The proxy reads
  its own env, not the env of the Claude Code process. Coverage: Claude Code covered; Codex, OpenCode,
  Pi and Bob fallback (no assumption, the old table); a 200k Claude model fallback; a local host with
  no reader and the off switch fallback. A hosted proxy assumes 400,000 with no flag and no env. An
  operator stated `compaction_point` wins over the assumption in both. The fallback is the old table.
  Known blind spot: if Claude Code moves its default back up (400k to 1M), the assumed point stays
  and the client never compacts, so nothing corrects it. A user fixes it with `autoCompactWindow`.
- **Context Guru's own skills (`cg-skills`).** The skills listing is Claude Code's: the header "The following
  skills are available for use with the Skill tool:" (`internal/skills`) lists a plugin's skill as
  `plugin:skill`. A cg-skill is a listed name that starts with `cg-skills:`. That name is ours, so the
  rule that picks it is not a client rule. The lines are removed from the chat wire only. The Responses
  wire (Codex) is fallback: nothing is removed and nothing is sized. A client that sends no such listing
  is fallback too. Source of the Skill tool's `skill` input field and of the body marker: real Claude Code
  session logs, as for the injected prefixes. The Skill call with `input.skill` was seen in sessions of
  Claude Code 2.1.291 to 2.1.337. The marker "Base directory for this skill:" was seen in 2.1.316 to
  2.1.337. No Claude Code source file is public, so none is cited.
- **Callers with no request** (`dash` declaration rows, `record` reconstruction) pass the zero
  `Client`. They get the fallback. `respfacts.Spawns` also passes it, but its caller does have the
  request's `Client`: the stream readers belong to another change, which threads it through.

## By host

A host without a client signal gives the generic result.

| Host | Subagent thread | Wait cause | Session key | Lifecycle signals | Compaction detection | Label | Our tools: inject and in-band answer |
|---|---|---|---|---|---|---|---|
| proxy | per client, as above | per client, as above | per client, as above | per client, as above | per client, as above | per client, as above | per client, as above |
| bifrost adapter | fallback: no headers | fallback: no headers | covered: host sets the session from `x-context-guru-session` | fallback: no `/signal` route | fallback: no headers | n/a | not checked |
| Cortex | covered: a thread tracker (`resolveThread`, `threadOfFor` as `Opts.ThreadOf`) | covered: the keep-alive keeper reads `agent.Identify(pctx.Headers)` and `waitcause` | fallback: Cortex has its own `sessionID()`, see below; a request with no session is skipped | n/a: no `/signal` route in the plugin | fallback | n/a | not checked |

- **Cortex** source: `core/plugins/contextguru/` in `rossoctl/cortex`.
  - **Thread tracking:** `thread.go` has `resolveThread` and `threadOfFor`. The plugin passes
    `threadOfFor` as `apply.Opts.ThreadOf` (`plugin.go`), so a subagent request gets its own thread.
  - **Keep-alive:** `plugin.go` builds the keeper when the cache strategy asks for it
    (`pol.KeepAlive`). `keepalive.go` calls `agent.Identify(pctx.Headers)` and `waitcause`. This
    is the only place where Cortex calls `agent.Identify`.
  - **Session id:** `sessionID()` in `plugin.go` uses `pctx.SessionID`. Cortex fills it from its
    `session.id_headers` config. If that is empty, it uses the identity subject. Cortex does not
    use context-guru's order (`x-context-guru-session`, then body ids, then the client header).
    A request with no id is skipped.
  - **`x-context-guru-*` headers:** `headers.go` (`stripOwnHeaders`) removes every one before the
    request goes upstream. Cortex acts only on `x-context-guru-client` and
    `x-context-guru-request-kind`. It ignores the others.
  - **Bypass:** `x-context-guru-bypass` is not honored in Cortex. See rossoctl/cortex#2240.
  - **Manual ping:** `x-context-guru-ping` is not supported in Cortex. This is by design.
- **bifrost adapter:** `resolveSession` sees only a session id from the host context. It never sees
  request headers, so `agent.Identify` needs the transport to pass them.
- **Cortex gap:** the session id does not follow context-guru's order, and bypass is not honored
  (rossoctl/cortex#2240). Owner: Cortex repo.

## Prediction model agent value

The live value is `Client.ModelAgent(provider)`. It equals what training reads from the stored row.

| Client | Value the model gets |
|---|---|
| Claude Code (CLI) | `claude-cli` |
| Codex | `codex` |
| OpenCode | `opencode` |
| Pi | the provider token: `anthropic` or `openai` |
| Bob | `bob` |

Only `claude-cli`, `openai` and `asyncopenai` have a one-hot in the model. Any other value reads as unseen.
