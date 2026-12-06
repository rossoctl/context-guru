# context-guru for Codex

This is the Codex plugin bundle for context-guru. It routes Codex sessions that you
start with its launcher through a loopback proxy, exposes health, doctor and insights skills, and
can remove only the state it owns. It never changes Codex's default provider, so a stopped proxy
cannot stop plain `codex` from starting. Requires Codex 0.134 or newer (profile files), and Python
3.9 or later: `codex_plugin.py` stops with a clear message on an older Python.

Register the GitHub marketplace and install the plugin:

```sh
codex plugin marketplace add rossoctl/context-guru --sparse .agents --sparse codex-marketplace
codex plugin add context-guru@context-guru
```

The sparse paths keep Codex from cloning the monorepo's unrelated source and history. Without them,
the marketplace clone can exceed Codex's 30-second timeout. Let the first command finish before
running the second command.

Run marketplace registration from an ordinary shell. You can install the plugin afterward either
with the second command above or from `/plugins` inside Codex. Asking an existing Codex session to
run the shell commands is possible, but provides no advantage: Codex only loads newly installed
plugin skills in a new session, so you must restart Codex either way.

Start Codex and invoke the setup skill:

```text
$context-guru-setup
```

Setup asks before routing model traffic and preserves the currently selected provider as the
proxy's upstream. It writes a `context-guru` profile file (`~/.codex/context-guru.config.toml`) and
leaves `config.toml` alone. Start routed sessions with the launcher it prints:

```sh
~/.local/state/context-guru-codex/context-guru-codex        # same arguments as codex
alias codex-cg=~/.local/state/context-guru-codex/context-guru-codex
```

The launcher checks the proxy, restarts its user service if it is down, and runs
`codex --profile context-guru`. If the proxy cannot be brought up it prints a warning and starts
plain `codex` instead, so you are never locked out. Plain `codex` is never routed. The first run
also asks you to trust the plugin's `SessionStart` hook (`/hooks`); the hook only prints a
warning when the launcher did not start the session. It does not check the proxy: run
`$context-guru-doctor` for proxy health. The hook cannot change transport.

`$context-guru-onboarding` walks a new user through this, and `$context-guru-doctor` checks each
link (Codex on PATH, profile, default provider untouched, binary, launcher, proxy health, whether
this session is routed) and prints the exact fix for each failure.

It also warns (`auto_review_model=WARN`) when `approvals_reviewer = "auto_review"` is set and the
current model has no `auto_review_model_override`. That means its entry in the `model_catalog_json` file has none, or no catalog is configured, or the file has no entry for it. `approvals_reviewer = "guardian_subagent"` counts as `auto_review`. Codex
then asks the gateway for the model `codex-auto-review` (or `gpt-5.6-luna` with API-key auth). A custom gateway that does not serve it
answers HTTP 403, and Codex denies the command. The fix: set `auto_review_model_override` on that
entry to a model your gateway serves, or set `approvals_reviewer = "user"`. The doctor edits no
file and uses no network for this check.

If the proxy dies in the middle of a session, that session's requests fail (Codex fixed its
transport at start). Exit and start `context-guru-codex` again, or plain `codex`.

An install from before this change rewrote the default provider. Running setup again migrates it
back automatically.

The proxy runs as a user service—`systemd --user` on Linux or a LaunchAgent on macOS—rather than as
a child of a Codex command. This lets it survive command-sandbox teardown and restart independently
after a failure or login. Proxy lifecycle does not depend on a `SessionStart` hook because Codex
hooks cannot request the permissions needed to escape their command sandbox.

The plugin's only hooks are `SessionEnd` and `SessionStart` (`compact`, `resume`, `clear`): each posts a
content-free event (session id, event name, reason) to the local proxy so the cache keep-alive stops
pinging a session you have closed or compacted. They need loopback access only, which Codex's command
sandbox allows, and they run once you trust them in `/hooks`; until then the keep-alive behaves as it
does without them.

Codex uses OpenAI's Responses API. Content reduction defaults to `off`, so requests are forwarded
without trimming. Cache keep-alive is enabled by default: eligible OpenAI Responses sessions are
refreshed shortly before their 30-minute cache lifetime ends. You can opt into content reduction
separately after verifying the routed setup.

Use `$context-guru-preset-picker` to inspect or change the reduction level, and
`$context-guru-cache-strategy-picker` to inspect or change OpenAI cache keep-alive. Both preserve
the other setting and restart the owned proxy. `$context-guru-insights` shows savings, cache and tools
(what you carry and never use) one after another, from measured proxy data; ask for `savings`, `cache` or
`tools` for one.

`$context-guru-save-more` replays your own history under every shipped config and keep-alive strategy and
applies the recommended change only after you answer yes; `$context-guru-remove-mcp-and-skills` does the same for
MCP servers and skills you never use. See [docs/plugin/save-more.md](../../../docs/plugin/save-more.md).

The commands you run yourself (`status`, `session`, `timeline`, `watch`, `chart`, `heatmap`, `fill`, `doctor`,
`update`, `uninstall`) set `allow_implicit_invocation: false` in their `agents/openai.yaml`. Codex leaves them out
of the model's skills list, so the model does not run them on its own; you run them as `$context-guru-<name>`.

The older `$context-guru-savings`, `$context-guru-cache`, `$context-guru-waste` and
`$context-guru-insights-capabilities`/`-components`/`-idle` still work for one release and point to `$context-guru-insights`.

During setup, the plugin downloads the latest `context-guru-proxy` release for the current platform,
verifies it against the release's SHA-256 checksums, and installs it into its private state directory.
An existing `context-guru-proxy` on `PATH` is reused instead. Codex requires proxy release v0.4.0
or newer.

## Platform gaps compared with the Claude Code plugin

| Claude Code plugin | Codex | Substitute here |
|---|---|---|
| Status line (cost, savings, cache timer) | Plugins cannot add a status line; the only hook-adjacent surface is a hook's transient `statusMessage` | `$context-guru-status`, `$context-guru-insights` |
| Route by editing a settings env var | Codex picks its provider at process start; a hook runs after that | Profile file + launcher |
| Auto-start the proxy from a `SessionStart` hook | Hooks run in a command sandbox and cannot escape it | `systemd --user` / LaunchAgent, restarted by the launcher |
| Hooks work immediately | Each hook must be reviewed with `/hooks`; plugins with hooks are not eligible for the public directory | One advisory hook, nothing depends on it |
| Per-project install and ports | One machine-wide install | none |
| Project and MCP-server discovery from Claude settings | `/api/tools` reflects what the Codex traffic declared | `$context-guru-insights` |
| MCP server | none shipped | not implemented; the skills read the proxy's loopback API directly |

Setup copies a standalone recovery command to
`~/.local/state/context-guru-codex/context-guru-reset`. Use it from an ordinary, unrouted shell if
a legacy install left Codex unable to start. It removes the profile file, undoes an older install's
default-provider rewrite, removes only context-guru's owned user service, and deletes the proxy
binary downloaded into the plugin's private state directory. A proxy binary reused from `PATH` is
never removed. Older installations that predate user-service supervision retain the guarded
recorded-process cleanup as a fallback.

## Operations and troubleshooting

| Task | Command |
|---|---|
| Diagnose routing and proxy health | `$context-guru-doctor` |
| Check routing and proxy health | `$context-guru-status` |
| Save raw proxy statistics JSON to a file, print its path | `$context-guru-status --stats` |
| Check for a proxy update | `$context-guru-update` |
| Install a proxy update | `~/.local/state/context-guru-codex/context-guru-update` from an ordinary shell |
| Plan removal and show instructions | `$context-guru-uninstall` |
| Remove the profile and stop the proxy | `~/.local/state/context-guru-codex/context-guru-reset --yes` from an ordinary shell |

Proxy updates are not automatic on Codex. Run `$context-guru-update` periodically to check. When
an update is available, exit Codex and run the standalone updater shown above; then start a new
session. Updating the Codex plugin bundle is separate and uses the marketplace command below.

Codex may ask permission when these skills need to access the local proxy, write configuration or
state under your home directory, download an update, or restart the proxy. A sandboxed command can
be blocked from `127.0.0.1` even when the proxy is healthy; status and insights therefore retry
their read-only health checks with permission instead of reporting a false outage.

Do not perform proxy update or removal from a routed Codex session. Codex selects its transport
when the session starts, so lifecycle operations on that proxy belong in an ordinary shell.
`$context-guru-update` and `$context-guru-uninstall` therefore check or plan only and direct you to
the corresponding standalone command. Exit Codex, run it, then start a new session.

The uninstall skill and recovery script remove the profile file (and undo a legacy default-provider rewrite). They
do not remove the Codex plugin registration. To remove that too, from an ordinary shell:

```sh
codex plugin remove context-guru@context-guru
codex plugin marketplace remove context-guru
```

To refresh the plugin code without removing it:

```sh
codex plugin marketplace upgrade context-guru
```

Registrations created with the sparse install command retain those paths during upgrades. If an
older, non-sparse registration times out while upgrading, use the two removal commands above, then
repeat the sparse marketplace and plugin install commands at the top of this page. This changes the
plugin registration only; it does not remove the existing proxy routing or state.

Restart Codex after installing or refreshing plugin code. Routing or proxy changes made by setup
take effect for model traffic in the next Codex process.

See the [matrix of plugins, providers and settings](../../../docs/reference/plugins-matrix.md) for what each plugin offers per provider.
