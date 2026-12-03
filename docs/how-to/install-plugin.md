# Install as a Claude Code plugin

No toolchain, reversible, and the routing decision is per repo.

```
/plugin marketplace add rossoctl/context-guru
/plugin install context-guru@context-guru
/reload-plugins
/context-guru:install
```

The first two are once per machine. The last is once per repo, and it is the one that decides which
sessions get routed. `/reload-plugins` is not optional — until you run it, this session has no
`/context-guru:*` skills, so `/context-guru:install` answers `Unknown command`. Starting a fresh
session works too; reloading is just quicker.

**Requirement: Python 3.9 or later.** The plugin's scripts need it (`install.sh` calls
`settings.py`; the `/context-guru:*` commands call `cg.py`). The install and management scripts
carry a version guard and stop with a clear message on an older Python: `settings.py`,
`bob_plugin.py`, `codex_plugin.py`, `pi_plugin.py`, `install_opencode.py` and `install_pi.py`.
`cg.py` has no guard and needs none; it uses no 3.9-only feature. macOS ships Python 3; check with
`python3 --version`.

### Recommended first: grant the plugin's scripts once

**Do this first if sessions run under auto mode or a restrictive permission policy.**
`/context-guru:install` opens by running `install.sh --route --plan` in a `` !`` `` block. If that
command is denied, the skill's instructions never reach the model at all, and it may improvise a
wrong suggestion instead of asking for approval.

1. Run `/permissions` → **add a new rule**.
2. Paste the rule below **alone** — not as a JSON object — with your own absolute path (the one
   `/context-guru:install` prints if you're unsure):

   ```
   Bash(/Users/{you}/.claude/plugins/cache/context-guru/**)
   ```

3. Save it to **Project settings (local)** (`.claude/settings.local.json`, gitignored).

Use an absolute path — `~` is not expanded in permission rules. One rule covers every command the
plugin runs, because starting the proxy and writing the routing key are the two steps that put your
model traffic through a locally installed binary, and Claude Code is right to ask about that
explicitly. See [If the install is blocked](#if-the-install-is-blocked) for the alternatives.

### Pick a plugin scope

`/plugin install` asks where **the plugin itself** goes:

| Option | Written to | Who gets it |
|---|---|---|
| Install for you (user scope) | `~/.claude/settings.json` | you, every project on this machine |
| Install for all collaborators (project scope) | `<repo>/.claude/settings.json` | everyone who clones the repo (committed) |
| Install for you, in this repo only (local scope) | `<repo>/.claude/settings.local.json` | you, this repo only (gitignored) |

**Local scope is the recommended pick, especially the first time** — nothing left behind if you
decide not to keep it. Move to user scope later by re-running `/plugin install` with a different
answer; there's no migration step.

This is a separate question from *routing scope*, which `/context-guru:install` asks next and which
decides which sessions' traffic actually goes through the proxy (table below).

The two meet in one place: a machine-wide routing install (`/context-guru:install --global`) also
enables the plugin for every project, by adding `enabledPlugins["context-guru@context-guru"]: true` to
`~/.claude/settings.json`. Without it, a plugin installed at local scope would route every project but
have its `/context-guru:*` commands in one project only. It is added only if the key is absent, never
over a `false` you set in `/plugin` (the install then says so, and names the command that changes it:
`claude plugin enable context-guru@context-guru --scope user`), and `/context-guru:uninstall` takes it
back only if the install was the one that added it. A project that switches the plugin off in its own
settings still wins there: the more specific scope always does.

### `/plugin configure` — seven options, all with working defaults

Open it, press **Save configuration**, and nothing changes. Only one of these usually needs
setting, and only in one situation. The Preset and Cache strategy rows have their own pickers —
`/context-guru:preset-picker` and `/context-guru:cache-strategy-picker` — since the raw configure
form has no explanation of what each choice does; use those for the two rows that need judgment.

| Option | Default | Change it when |
|---|---|---|
| **Proxy port** | *(allocated)* | almost never — leave it empty and the install picks a free port for **this project** and records it. Set it only to pin a specific one. One project per port is deliberate: two projects sharing a proxy meant each project's session start killed and restarted it, losing the other's warm cache every time. The scan starts at 8787 and skips anything already listening |
| **Preset** | `off` | you want context editing at all. `off` is passthrough: nothing dropped, no model called. `/context-guru:preset-picker` explains each one |
| **Cache strategy** | `auto` | you don't want keep-alive pings that spend a little of your own quota to keep the cache warm. `none` turns it off. `/context-guru:cache-strategy-picker` explains whether it's paying for itself on `keepalive_net_usd` |
| **Idle exit** | `24h` | rarely — floor is `max(2 × store.ttl_seconds, 1h)` |
| **Upstream base URL** | *(empty)* | something else is already the gateway (a corporate proxy, a hosted-agent pod) — set it to whatever `ANTHROPIC_BASE_URL` already contains so context-guru chains behind it instead of replacing it |
| **Client signals** | `auto` | you want to change who gets the exit and compact events that stop the keep-alive on a session's cache. `auto` sends only to a context-guru proxy. `on` sends to any base URL. `off` sends nothing. The proxy acts on them only when its keep-alive runs (`CONTEXT_GURU_CLIENT_SIGNALS=off` on the proxy turns that off); see [Client lifecycle signals](cache-keepalive.md#client-lifecycle-signals) |
| **Beep** | `on` | you do not want a sound. The plugin plays a short sound when Claude finishes a turn or waits for you. Set `off` to silence it. To silence one shell only, run `export CONTEXT_GURU_BEEP=off` before you start Claude Code. The value is not case-sensitive. The sound also plays in scripted `claude -p` runs. The sound is local: nothing is sent anywhere. It uses `afplay` on macOS, `paplay` or `aplay` on Linux, and a terminal bell if none is installed |

## You do not need an API key

Setting `ANTHROPIC_BASE_URL` **without** a credential variable leaves your claude.ai login alone: a
Pro or Max subscription keeps working, with your usage limits and billing unchanged. You can
evaluate context-guru on your own sessions with no API key at all.

One caveat: on subscription billing the saving lands in **usage limits**, not dollars — the cost
figures on `/context-guru:status` and the dashboard are list-price estimates. Do not let the
installer add `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN`; that's what would move you onto metered
billing, and it won't do it on its own.

Re-verifying this claim after a change needs an isolated subscription login, not the operator's
real one — see
[Test the proxy against a subscription, in an isolated sandbox](test-subscription-sandbox.md).

## What gets installed where

| Thing | Scope | How often |
|---|---|---|
| Plugin and its skills | your user settings | once per machine |
| Proxy binary | `~/.local/bin` | once per machine |
| **Routing — the `env` block** | **this project by default**, `--global` opt-in | **once per repo** |
| The proxy process | started on demand, exits when idle | automatic |

## Which file the routing goes in

| Write target | Reaches | If the proxy is down |
|---|---|---|
| `.claude/settings.local.json` | you, this repo, gitignored | one repo — **the default** |
| `.claude/settings.json` | everyone who clones the repo | one repo, whole team |
| `~/.claude/settings.json` (`--global`) | every project on the machine | every Claude Code session you have |

The default is project-local: a global base URL pointing at `localhost` means a dead proxy breaks
Claude Code everywhere. `env` blocks merge per key across scopes, so this is safe to combine with a
base URL you already set elsewhere.

## What it does to your requests

The default preset is `off` — nothing in the request body is touched. Under the default preset the
only thing the plugin does is keep-alive: the `auto` cache strategy pings just under the
provider's 5-minute cache TTL so an idle session's prompt cache doesn't expire between turns. That
spends your own quota; `/context-guru:cache-strategy-picker` names it or turns it off (`none`).

A fresh session has no idle gap to keep warm yet, so its first request reads zero savings — that's
expected, not broken.

**The proxy owns the cache strategies.** The plugin keeps no list. It runs
`context-guru-proxy strategies`, and it offers only the strategies that fit Anthropic. The file
`keepalive-<port>.yaml` holds the name (`cache.strategy: <name>`), and the proxy fills in the keys.
Files written by an older plugin hold the keys themselves. They keep working and stay as they are.
**The proxy must be v0.7.1 or later.** An older binary (v0.7.0 included) cannot list its strategies.
The plugin then says so and tells you to run `/context-guru:update`.
A strategy file in the new form needs proxy v0.7.1 or later. Do not downgrade the proxy after you
switch strategy. `CONTEXT_GURU_STRATEGIES_TIMEOUT` (seconds, default 5) is a test and debug setting.

Other presets (`conservative`, `medium`, `high`, `xhigh` — `/context-guru:preset-picker`'s
effort ladder) add components that edit the request body too — see
[docs/reference/presets.md](../reference/presets.md).

## Then

You type these commands yourself: Claude does not run them on its own. See
[Who runs a command](../plugin/commands.md#who-runs-a-command).

- `/context-guru:status` — is it routed, is it up, and what has it saved.
- Dashboard: `http://127.0.0.1:<port>/dashboard/` — `/context-guru:status` names the port, which is
  this project's own and usually not 8787.
- `/context-guru:uninstall` — removes the one settings key (with a backup) and stops the proxy.
- `/context-guru:statusline` — puts this session's running savings in your terminal status line.
  Two extra segments are off by default; turn either on with (`$FILE` is whatever
  `"${CLAUDE_PLUGIN_ROOT}/scripts/settings.py" resolve-scope` reports as `file=` — the file your
  status line already lives in, since it follows whatever scope routing itself used, not a fixed
  `~/.claude/settings.json`):
  ```bash
  "${CLAUDE_PLUGIN_ROOT}/scripts/settings.py" add --file "$FILE" \
    --statusline "python3 \"${CLAUDE_PLUGIN_ROOT}/scripts/statusline.py\" --cache"
  ```
  for a countdown to the prompt-cache going cold, or
  ```bash
  "${CLAUDE_PLUGIN_ROOT}/scripts/settings.py" add --file "$FILE" \
    --statusline "python3 \"${CLAUDE_PLUGIN_ROOT}/scripts/statusline.py\" --keepalive"
  ```
  for the net savings from idle keep-alive pings. Both flags can be passed together; drop the flag
  and re-run to turn an extra back off.

## If the install is blocked

Starting the proxy routes this session's API traffic through a locally-installed binary, so Claude
Code asks about it. Installing a plugin by name isn't the same as consenting to intercept your API
traffic, and under auto mode a classifier may deny it outright.

Three ways through:

1. **Approve it when asked.**
2. **Run the two commands yourself** with the `!` prefix — the skill prints them if it is blocked.
3. **Add the permission rule** from [above](#recommended-first-grant-the-plugins-scripts-once) if
   you'd rather not be asked each time.

Expect two separate gates without a rule in place: starting the proxy, and writing the routing key
(the sharper one — it's your credential passing through this binary going forward). On a chained
install this is required, since that's how the platform gateway keeps authenticating.

## Troubleshooting

**Every request fails or hangs, and `/context-guru:uninstall` cannot run.** Run the recovery script,
which needs no working Claude session:

```bash
~/.local/state/context-guru/context-guru-reset
```

It restores every settings file the plugin edited and reports anything it can't fix on its own (a
credential exported in your shell, for instance). Add `--dry-run` to see the plan first. It
restores from a `context-guru-settings-json/` folder beside each settings file — see
[plugin-recovery-files.md](plugin-recovery-files.md) for what's in it.

**"Nothing happened after `/context-guru:install`."** The setting applies to a **new** session; the
one you ran it in already has its environment. Start a new session.

**A prompt hangs with no output at all.** A dead proxy on a routed project. Start it by hand
(`context-guru-proxy --listen 127.0.0.1:8787 --preset conservative`) or remove `env.ANTHROPIC_BASE_URL`
from `.claude/settings.local.json` to get working immediately.

**Requests fail with a connection error.** The proxy isn't running and this project is routed.
`/context-guru:status` will say so; the log is
`${CONTEXT_GURU_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/context-guru}/proxy-<port>.log`
— by default `~/.local/state/context-guru/proxy-<port>.log`.

**"The proxy binary is not on PATH."** The installer puts it in `~/.local/bin`. Add that to your
`PATH`.

**The port is taken.** You should not see this: the install allocates a free port. It is reachable
only if you pinned one in `/plugin configure` — clear it to get one allocated, or pick a port nothing
else on the machine listens on.

**`port_owned_by_another_project`.** The port this project would use is already serving a different
project, named in the message. A proxy is never taken from the project that owns it, so the install
refuses instead of restarting it underneath them. Clear the pinned `port` option so one is allocated
for this project.

**Installing at user scope, and one project routes itself.** A project's own settings file is more
specific than `~/.claude/settings.json`, so it keeps overriding the machine-wide route — the install
lists those projects and asks. `leave` keeps their own port and config (safe, and right if it was
deliberate); `adopt` removes their routing and port option, with a backup of each file, so they fall
back to the machine-wide route.

**The status line is blank in a routed project.** Blank is normal before the first response of a
session. Check `/context-guru:status` for the same numbers to confirm it's not simply early.

**`--idle-exit` is refused at startup.** A threshold below roughly 5h34m (2× the store's default
entry lifetime) is rejected, because exiting clears in-memory cache state. Raise the threshold, or
raise `store.ttl_seconds` if the short lifetime is deliberate.

## Upgrading from project level to user level

You installed in one project, and now you want context-guru on every project on the machine. Run the
install again, from anywhere — including from inside that project:

```
/context-guru:install --global
```

It will notice the project install and ask the one question that matters: **keep this project on its
own settings and port, or fold it into the machine-wide one?**

| Answer | Result |
|---|---|
| Keep both (`--on-existing-projects leave`) | two installs, two ports, two proxies. The project keeps its own settings file, port and preset; every *other* project gets the machine-wide one. The project's own settings are more specific, so they keep winning there — that is what "keep" means. |
| Fold it in (`--on-existing-projects adopt`) | the project's routing and port option are removed (each file backed up first) and its proxy is stopped, so it falls back to the machine-wide route like everywhere else. |

The install also enables the plugin machine-wide (see [Pick a plugin scope](#pick-a-plugin-scope)), so
the `/context-guru:*` commands are there in every project (bar any that switched the plugin off itself),
not only in the one you ran it from. The
result reports it as `plugin_enabled=added`.

You do not have to be in a particular directory, and you never have to edit a settings file by hand.

### Resetting a project afterwards

If you kept both and later want that project to use the machine-wide install instead:

```
/context-guru:uninstall
```

Run it in that project. It removes that project's routing *and* its port option, stops its proxy and
releases its port — so the next session there resolves the machine-wide route. The machine-wide
install is untouched: it has its own record and its own port, and removing the settings file that
routes *every* project is refused unless you say that is what you mean. So "reset this project"
cannot turn into "uninstall context-guru everywhere" by accident, in this project or any other — and
when you do want the whole thing gone, say so and the uninstall will do it.

The change lands in your **next** session, in that project as everywhere else.

## Removing it: uninstall, or reset

There are two ways to stop context-guru routing your sessions, and they are **not** the same thing.
Pick by how much you want gone.

```
/context-guru:uninstall                        # one install
~/.local/state/context-guru/context-guru-reset # every install, no session needed
```

| | `/context-guru:uninstall` | `context-guru-reset` |
|---|---|---|
| Scope | **one install** — the one that routes the directory you run it in | **every settings file** the plugin ever edited, including `~/.claude/settings.json` |
| Needs a working session | yes (it is a skill) | no — plain `sh`, no Claude, no network, no proxy |
| Stops the proxy | yes, that install's proxy | no, it stops nothing |
| Releases the port record | yes | no |
| Other installs | left alone; removing the machine-wide route from a project's uninstall is refused unless you ask for it | also un-routed, whether you meant that or not |
| Offers to remove the binary, plugin, state dir | yes, asking first | no |

So: **uninstall is the undo for one install; reset is the recovery hatch for the machine.** Running
the reset from inside project A does not leave the machine-wide install routed — it restores that
file too. If both are installed and you only want project A back on the machine-wide route, use
`/context-guru:uninstall` in A (see [Resetting a project
afterwards](#resetting-a-project-afterwards)); the reset would take both down.

Because the reset stops no proxy and releases no port record, the proxies keep running and their
ports stay reserved after it. That is deliberate — it is the tool for a session that cannot talk, so
it does the one thing that unblocks you and nothing that could fail. Once you are working again, run
`/context-guru:uninstall` in the projects concerned to stop the proxies and free the ports.

## Upgrading

**The plugin** (skills, hooks, scripts) updates the way any Claude Code marketplace plugin does —
Claude Code prompts you to `/reload-plugins`, or check on demand:

```
/plugin marketplace update rossoctl/context-guru
/reload-plugins
```

**The proxy binary is released separately, and updating the plugin does not update it.** A routed
session checks for a newer release at most once every 5 minutes and, the first time it finds one,
tells you once — it does not keep asking on every later session. You get three choices:

| Answer | What happens |
|---|---|
| Update now | run `/context-guru:update`, or the command the notice prints |
| Always update automatically | the SessionStart hook downloads and installs new releases itself, from then on. It stages the binary in the background and never restarts the proxy mid-session — the new binary takes effect at your *next* session, not the one that downloaded it |
| Do nothing | that release is muted for good, but a *later* release still asks — declining v0.3.0 never hides a v0.4.0 that ships a real fix |

Check or act on it any time with `/context-guru:update`, without waiting for the next notice. Under
the hood this is still `install.sh` with `CONTEXT_GURU_UPGRADE=1` (or `CONTEXT_GURU_VERSION=vX.Y.Z`
to pin a version) — the notice and the skill just save you from remembering that flag exists.

### Install a beta

A beta is a pre-release (`vX.Y.Z-beta.N`). `/context-guru:update` and the plain install never pick one.
Run `/context-guru:install-beta` (or `install-beta.sh [<tag>]` from the plugin's `scripts` folder). With no tag it
takes the newest pre-release. It:

- downloads the beta with the **beta tag's own** `install.sh`, and checks the checksum (a bad one stops it);
- sets the update answer to `never` when it was `always`, because of #1254: auto-update would install the older
  stable release over the beta. To turn it back on: `settings.py update-check answer --answer always`;
- says when the installed plugin is older than the beta, and how to update it;
- restarts the proxy **only** with `--restart` (the skill asks first). A restart cuts every session routed through
  that port. It stops the proxy by its pidfile, keeps the preset, and waits for `/healthz`.

Until a restart, a running proxy keeps its old binary. To go back, install the previous tag with
`CONTEXT_GURU_VERSION=<tag>` and `install.sh`.
