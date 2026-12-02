# What each harness supports

A harness is the agent client that talks to the model: Claude Code, Codex, OpenCode, Pi or IBM Bob.
This page lists what context-guru supports for each one.

- Clients with agent rules: Claude Code, Codex, OpenCode, Pi and Bob. The proxy finds them with
  `agent.Identify`.
- Clients with a label only (for example cursor, cline, aider, gemini-cli): the dashboard shows
  the name. They get the generic result. The last column covers them.
- Other pages: [Client coverage](../client-coverage.md) (how the proxy finds each client),
  [Plugins, providers and settings](plugins-matrix.md) (strategies and presets per plugin),
  [Pi package and Claude Code plugin compared](pi-vs-claude-code.md).

How to read a cell:

- ✅ supported
- 🟡 partial. The cell says why.
- ❌ not supported
- n/a does not apply
- **not checked**: no code or page confirms the answer yet

## Setup and control

| Feature | Claude Code | Codex | OpenCode | Pi | Bob | Other clients (generic) |
|---|---|---|---|---|---|---|
| Install path | ✅ plugin | ✅ plugin and launcher [1] | ✅ plugin, or installer script | ✅ package, or installer script | 🟡 copy a folder, then a skill [2] | 🟡 manual: point the client at the proxy |
| Route through the proxy | ✅ `/anthropic/v1/messages` | ✅ `/openai/v1/responses` | ✅ `/anthropic/v1` and `/openai/v1` | ✅ `/anthropic` and `/openai/v1` | ✅ `/inference/v1/chat/completions` | ✅ the same routes, by hand |
| Scope | per project, or whole machine | whole machine, only through the launcher | per project | whole machine | whole machine | n/a |
| Presets | ✅ all six | ✅ all six, default `off` | ✅ all six, default `off` | ✅ all six, default `off` | 🟡 three Bob presets [3] | 🟡 proxy config only |
| Cache strategies | ✅ 7 | 🟡 `none`, `30-min-ping` | ✅ by routed provider | 🟡 `none`, `auto`, `1-ping`, `2-ping` | 🟡 `none` only | 🟡 proxy default, by config |
| Manual ping | ✅ plugin sets the header [4] | ❌ plugin sets no header | ❌ not ported | ❌ not ported | ❌ plugin sets no header | 🟡 works if the client sends the header [4] |
| Bypass header | ✅ [5] | ✅ [5] | ✅ [5] | ✅ [5] | ✅ [5] | ✅ [5] |
| Status line | ✅ | ❌ no plugin surface | ❌ not ported | ❌ | 🟡 status bar item, needs a build [6] | n/a |
| Dashboard | ✅ [7] | ✅ [7] | ✅ [7] | ✅ [7] | ✅ [7] | ✅ [7] |
| Insights, save-more and remove-mcp-and-skills | ✅ | ✅ | ❌ not ported | ❌ gap | ❌ no such skill | n/a |
| Cache campaign | ✅ | ✅ | ❌ not ported | ❌ | ❌ | n/a |
| Doctor | ✅ | ✅ | ❌ not ported | ❌ | ✅ | n/a |
| Commands | `/context-guru:*` skills | `$context-guru-*` skills | `/context-guru-*`, six commands | `/context-guru <name>` | skills, by name | n/a |
| Update | ✅ | 🟡 plans only [8] | ✅ | ✅ | ✅ | n/a |
| Uninstall | ✅ | 🟡 plans only [8] | ✅ | ✅ | ✅ | n/a |

## What the proxy reads from each client

| Feature | Claude Code | Codex | OpenCode | Pi | Bob | Other clients (generic) |
|---|---|---|---|---|---|---|
| Session id | ✅ body field | ✅ `session-id` header | ✅ `x-opencode-session-id` | ✅ plugin header | ✅ body field [9] | 🟡 `x-context-guru-session`, else body ids |
| Subagent thread id | ✅ `x-claude-code-agent-id` | ✅ `thread-id`, `x-codex-parent-thread-id` | ✅ `x-opencode-parent-session-id` | 🟡 prefix match | 🟡 fallback | 🟡 fallback |
| Wait cause: tool | ✅ | ✅ | 🟡 reads `unknown` [10] | 🟡 reads `unknown` [10] | 🟡 reads `human` [10] | 🟡 reads `unknown` [10] |
| Wait cause: person | ✅ | ✅ `request_user_input` | 🟡 reads `unknown` [10] | 🟡 reads `unknown` [10] | 🟡 reads `human` [10] | 🟡 reads `unknown` [10] |
| Wait cause: teammate, subagent | ✅ | not checked | not checked | not checked | not checked | not checked |
| Lifecycle signals | ✅ | ✅ session end, start, compact | ✅ [11] | 🟡 session end and compaction | 🟡 session start only | n/a |
| Compaction detection | ✅ | ✅ `request_kind` metadata | ✅ plugin header | ✅ plugin header | ✅ | 🟡 prompt match only [12] |
| Client compaction point read | ✅ settings and env | ✅ `model_auto_compact_token_limit` | ❌ table used | ❌ table used | ✅ `model.compressionThreshold` | ❌ table used |
| Client label on rows | ✅ | ✅ | ✅ first User-Agent token | ✅ `pi` | ✅ | 🟡 first User-Agent token |
| Expand tool and in-band answer | not checked | 🟡 fallback: WebSocket gets 426 [13] | 🟡 fallback, as Codex [13] | 🟡 fallback [13] | not checked | not checked |

## Footnotes

1. Codex: the plugin writes a profile file and a launcher. Plain `codex` is never routed. Needs Codex 0.134 or newer. Source: `codex-marketplace/plugins/context-guru/README.md`.
2. Bob: macOS only. Setup edits your shell startup file and `~/.bob/settings/settings.json` after a yes. Source: `bob-plugin/context-guru/README.md`.
3. Bob presets: `off`, `lossless` and `bob-ultrahigh` (the default). Source: the Bob plugin README, section Presets.
4. Manual ping: the proxy holds the request for the button when the request carries `x-context-guru-ping: 1`. The Claude Code plugin sets it. See [Dashboard](../dashboard.md). No other plugin sets it. A client that sends it by hand gets the same result.
5. Bypass: `x-context-guru-bypass: true` (or `1`) skips the pipeline for one request. The proxy reads it for every client (`apply.BypassHeader`). See [When your agent compacts](../how-to/agent-compaction.md). Cortex honors it too (rossoctl/cortex#2249).
6. Bob status bar: run `make bob-statusbar` before setup. Without the `.vsix` setup skips it.
7. The proxy serves the dashboard at `http://127.0.0.1:<port>/dashboard/`. See [Dashboard](../dashboard.md).
8. Codex: a routed session cannot update or remove its own proxy. The skill plans the step and points to a standalone command. Run it in an ordinary shell.
9. Bob: the session comes from `metadata.taskId`. Source: [When your agent compacts](../how-to/agent-compaction.md).
10. Only Claude Code and Codex have wait-cause rules for tools. An end turn with nothing open reads `unknown` for most clients and `human` for Bob. See [Client coverage](../client-coverage.md).
11. OpenCode signals: compaction, session deleted, permission asked, question asked. Source: `opencode-plugin/README.md`.
12. A client with no mark is found by the opening of its own summary prompt. Only the five clients with agent rules have such a match. See [When your agent compacts](../how-to/agent-compaction.md).
13. Codex, OpenCode and Pi: the proxy answers 426 to a WebSocket upgrade, so the client sends full history over HTTP. A leaked `context_guru_expand` call costs one wasted turn. See [Client coverage](../client-coverage.md).

## How to keep this page current

1. Add a harness or a feature: add a column or a row, and a footnote with the source.
2. Change a cell: cite the code or the page in a footnote.
3. Write **not checked** when you cannot confirm a cell. Do not guess.
