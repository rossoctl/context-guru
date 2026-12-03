# context-guru for Pi

This Pi package routes [Pi](https://pi.dev)'s Anthropic and OpenAI models through a local context-guru proxy.
The proxy keeps the prompt cache warm while you are idle, and with a preset it carries less context.

Status: **first version.** It routes two of Pi's built-in providers:

| Pi provider | Wire API | Proxy URL | Forwards to |
|---|---|---|---|
| `anthropic` | Anthropic Messages | `http://127.0.0.1:<port>/anthropic` | `api.anthropic.com` |
| `openai` | OpenAI Responses | `http://127.0.0.1:<port>/openai/v1` | `api.openai.com` |

`openai-codex` (the legacy ChatGPT Plus/Pro login, which talks to `chatgpt.com/backend-api`) is not
routed: the proxy has no route for that backend. See [Limits](#limits).

## Install

**Requirement: Python 3.9 or later.** `install_pi.py`, `pi_plugin.py` and the test suite need it.
Each script stops with a clear message on an older Python.

The easy way, on macOS or Linux: run this in a terminal.

```sh
curl -fsSL https://github.com/rossoctl/context-guru/releases/latest/download/install-pi.sh | bash
```

It installs or updates Pi (after a yes), installs this package, sets up Pi's connection to Anthropic or your
gateway (the key goes into the Keychain or the secret store), and turns context-guru on after your yes. Add
`-s uninstall` after `bash` to remove everything it added. See
[docs/how-to/install-pi-package.md](../docs/how-to/install-pi-package.md).

By hand: Pi installs a package from a local path. Clone this repository, then:

```sh
pi install /path/to/context-guru/pi-package
```

Install from one clone only. A `pi install` from a second clone or worktree adds a second entry to
`packages` in `~/.pi/agent/settings.json`; it does not replace the first one. If two copies are
installed, only the first one runs, and Pi shows a warning that names both folders. To switch
clones, remove the old entry from `packages`.

Start Pi and run:

```text
/context-guru install
```

Setup shows one question and changes nothing until you answer yes. On yes it:

1. Downloads the latest `context-guru-proxy` release and checks it against the release's SHA-256
   list. Setup does not use a `context-guru-proxy` on `PATH`: another tool owns that one. To use
   your own binary, set `CONTEXT_GURU_BIN` to its path. `/context-guru update` cannot update a binary
   that you supplied.
2. Starts the proxy as a user service: a LaunchAgent on macOS, `systemd --user` on Linux. The
   service starts at login and restarts after a crash. Each Pi session start checks it once (see
   [Proxy check at session start](#proxy-check-at-session-start)).
3. Sets `providers.anthropic.baseUrl` and `providers.openai.baseUrl` in `~/.pi/agent/models.json`
   to the proxy URLs in the table above. Your models and login stay as they are. On Anthropic, an API
   key and a Claude Pro/Max login both work. On OpenAI, an API key works; for Sign in with ChatGPT
   see [Limits](#limits).
4. Copies a reset command out of the package, to `~/.local/state/context-guru-pi/context-guru-reset`.

The proxy starts first and the route is written second, so a failed start leaves Pi unrouted.

After setup, the Pi window where you ran it uses context-guru at once. Every other open Pi window
switches before its next message, and says so. A window that started before this package was
installed does not run it: type `/reload` in it, or restart it.

**An install from the Anthropic-only version.** Run `/context-guru install` again. It asks the same one
question, now naming both providers, and adds the OpenAI route. The Anthropic route and its record
stay as they are. Until you do, `/context-guru status` reports that a provider is not routed.

**A port someone else took.** If another program now holds the port the proxy used, setup picks a
free port and moves both routes to it. It does not refuse because of its own old URL.

## An existing baseUrl (a company gateway)

If `models.json` already sends `anthropic` or `openai` to another endpoint, setup asks one question
with three answers. After you pick Chain or Replace, it shows what that answer changes and asks for
your yes. Only a provider with its own `baseUrl` is affected. The other provider is routed
as usual.

| Answer | Route | Use it when |
|---|---|---|
| **Chain** (recommended) | Pi -> proxy -> your endpoint | Usually right. The endpoint still gets every request, with the same path, headers and key |
| **Replace** | Pi -> proxy -> the provider's public API | You want to stop using that endpoint. This usually breaks its auth |
| **Don't change anything** | As before | Nothing is written |

- Chain keeps the provider entry as it is (`headers`, `apiKey` and the rest). Only `baseUrl` changes.
- The proxy forwards the client's headers, so the endpoint's key and custom headers still arrive.
  The proxy removes its own `x-context-guru-*` headers, `Cookie`, `Accept-Encoding` and hop-by-hop
  headers.
- **Keep-alive pings and custom headers.** A ping carries only the standard auth headers
  (`Authorization`, `x-api-key`), not the `headers` from `models.json`. If the endpoint needs those
  headers, it refuses the pings, and keep-alive stops for that provider. Requests are not affected.
  Then run `/context-guru strategy none`. Setup says this in its question when a chained provider
  sets `headers`.
- Keep-alive pings go to the endpoint, so they spend quota there.
- The proxy appends `/v1/messages` (Anthropic) or `/v1/responses` (OpenAI) to its upstream. So an
  OpenAI `baseUrl` of `https://gw.example/openai/v1` becomes the upstream `https://gw.example/openai`.
- The upstream goes on the service command (`--anthropic-upstream`, `--openai-upstream`) and into the
  install record. `preset`, `strategy`, `update` and a new `install` keep it.
- `/context-guru status` shows each route, for example `anthropic -> proxy -> https://gw.example/anthropic`.
- **One answer for both providers.** If both providers have a `baseUrl` and one of them cannot be
  chained, setup does not offer chain. Replace then applies to both.
- **A chain stays until uninstall.** The install record keeps the upstream. If you later delete the
  `baseUrl` key from `models.json`, a new setup routes the provider to the proxy again, and the proxy
  still forwards to the recorded endpoint. Run `/context-guru uninstall` to remove the chain.
- Uninstall and the reset command put your old `baseUrl` back.

From a shell, `pi_plugin.py setup --plan` prints `consent_question_chain` with `confirm_command_chain`,
and `consent_question_replace` with `confirm_command_replace`. Setup with a conflict and no
`--on-conflict chain|replace` refuses and changes nothing.

### A gateway on Bedrock: `output_config` is refused

A LiteLLM gateway with a Bedrock model group can refuse Pi's newer built-in Claude models with HTTP 400:

```text
litellm.BadRequestError: BedrockException - {"message":"messages.2.output_config: Extra inputs are not permitted"}
```

- **Why.** Pi 1.5.2 sets `compat.supportsMidConvoEffort: true` on 6 built-in models: `claude-opus-5`,
  `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-fable-5-1` and
  `claude-fable-5-2`. With it, and with thinking on, Pi puts the effort setting (`output_config`) on
  messages inside `messages[]`. The Anthropic API accepts that. Bedrock does not. context-guru does
  not add the field; it forwards it unchanged.
- **Fix.** Turn the flag off for the models you use, in the `anthropic` entry of
  `~/.pi/agent/models.json`:

  ```json
  {
    "providers": {
      "anthropic": {
        "modelOverrides": {
          "claude-opus-5": { "compat": { "supportsMidConvoEffort": false } },
          "claude-opus-5-5": { "compat": { "supportsMidConvoEffort": false } },
          "claude-sonnet-5-5": { "compat": { "supportsMidConvoEffort": false } },
          "claude-haiku-5-5": { "compat": { "supportsMidConvoEffort": false } },
          "claude-fable-5-1": { "compat": { "supportsMidConvoEffort": false } },
          "claude-fable-5-2": { "compat": { "supportsMidConvoEffort": false } }
        }
      }
    }
  }
  ```

  Keep the other keys of that entry (`baseUrl`, `apiKey`, `headers`) as they are. Setup changes only
  `baseUrl`, and uninstall puts back only `baseUrl`, so the overrides stay.
- **The cost.** With the flag on, a change of the thinking level keeps the prompt cache. With it off,
  a change of the thinking level in a session rewrites the cache for that turn.
- **Then restart Pi.** In the test for #1147, a Pi that was already running kept failing after
  `/reload`.
- **Tested on Bedrock:** `claude-opus-5` only. The other 5 models use the same Pi code, so they are
  expected to fail the same way. Pi's other mid-conversation flags (`supportsMidConvoSystemMessages`,
  `supportsMidConvoToolChanges`) are not checked on Bedrock yet.

Setup does not write this override: it is a change to your own model settings, so you make it.

## Commands

The subcommands have the same names and descriptions as the OpenCode plugin's commands (there:
`/context-guru-install`, here: `/context-guru install`).

| Command | What it does |
|---|---|
| `/context-guru install` | Sets up the proxy and routes Pi through it, after a yes. Run it again to repair the setup |
| `/context-guru status` | Proxy up or down, the port, the preset, the cache strategy, the dashboard link |
| `/context-guru preset [name]` | `off`, `conservative`, `medium`, `high`, `xhigh`, `ultrahigh`. Restarts the proxy after a yes |
| `/context-guru strategy [name]` | Lists the strategies the proxy offers, then sets one. Restarts the proxy after a yes |
| `/context-guru update` | Checks for a newer proxy release and installs it after a yes |
| `/context-guru uninstall` | Restores `models.json`, stops and removes the service, deletes the binary that setup downloaded. A binary that you supplied stays, and uninstall names it |

**Without an install, Pi offers only `/context-guru install`.** This is also true at once after an
uninstall, in every Pi window. The other subcommands then say only that context-guru is not installed.

`/context-guru` alone runs `status`. Every command that writes or restarts asks for a yes first. In print
mode (`pi -p`) there is no dialog, so these commands change nothing.

The presets and the cache strategies are the same as in the Claude Code plugin. See
[docs/reference/presets.md](../docs/reference/presets.md).

The default preset is `off`: the proxy trims nothing. Setup asks for the cache strategy `auto`: the
proxy sends small keep-alive requests while you are idle, which uses some of your own quota. If the
proxy does not offer `auto` for Pi, setup uses `none` (no pings) and says so. Proxy v0.7.3 offers
only `none` for Pi, because its ping strategies serve Anthropic only. A strategy you name with
`--cache-strategy` is never replaced: setup refuses it if the proxy does not offer it.

One cache strategy drives both providers. The package keeps no list of strategies. It asks the proxy
(`context-guru-proxy strategies`) for the names and the texts, and offers the strategies that serve both
Anthropic and OpenAI. `/context-guru strategy` shows the names. The proxy's text for a strategy is in the `install` question and in `python3 scripts/pi_plugin.py configure --list`.

## The proxy config

The package writes the proxy config to `~/.local/state/context-guru-pi/proxy.yaml`. Its first line is
the package's marker. The second line names the cache strategy.

- **A proxy of v0.7.1 or later** gets the strategy by name (`cache:` / `strategy: auto`). The proxy
  fills the cache keys from its own table at each start. So a new proxy release brings new values.
- **An older proxy** cannot list or set a strategy other than `none`, and the package has no fallback
  table. `install`, `strategy` and `preset` with another name refuse, and say:
  "update the proxy to v0.7.1 or later". An existing config is left as it is on such a proxy.
- The package reads the version from `context-guru-proxy --version`. That command never starts a proxy.
  A release before v0.7.1 counts as old. The strategy list then comes from `context-guru-proxy strategies`,
  which runs with a 5-second limit, no config, no dashboard and no stored state, in a fresh temp directory.
- `none` writes no `cache:` block, on any proxy.
- **The config is written again before each start:** in `install`, `preset`, `strategy`,
  `update` (with the new binary) and the session-start `restart`. It comes from the install record:
  the preset, the cache strategy and any chained upstream. A proxy that already answers is not
  restarted for it. It reads the new file at its next start.
- **A hand edit inside a file with the marker does not stay.** The next `restart`, `update`,
  `preset` or `strategy` writes the file again. To keep your edits, remove the marker line.
- **A file without the marker is yours.** The package never writes it. `restart` and `update` report
  `config=not_owned` and start the proxy with your file. `install`, `preset` and `strategy` refuse.

A ping goes to the provider with your own credential, so it uses your API quota (or your
subscription's limits). The proxy pings only a session with a prefix of 80,000 tokens or more (20,000 while a tool runs, for background work or a teammate, and on a subagent), and
never a ping that would cost more than $0.50. It does not ping OpenAI models before GPT-5.6: their
cache has no lifetime the proxy can plan for.

## What the extension does in a session

The extension makes **no network call** when Pi sends a request. When a session starts, it makes one
call to the local proxy, described below.

- **Session id.** It adds the header `x-context-guru-session: <Pi session id>` to requests that go to
  the proxy, on both providers. The proxy then keeps one session across a compaction, instead of two.
- **One owner of cache pings.** While the cache strategy is not `none`, it stops Pi's own cache
  warming for routed models. The proxy's keep-alive does that work, so the cache is not pinged twice.
  With `none`, Pi's own warming runs as usual. Pi 1.5.0 warms no built-in OpenAI model, so on OpenAI
  the proxy's keep-alive is the only one.
- **Sign in with ChatGPT on `openai`.** Pi leaves out four request fields that ChatGPT tokens reject
  (`prompt_cache_retention`, `prompt_cache_options`, `max_output_tokens`, `temperature`). Pi does
  that only when the model's URL is `https://api.openai.com/v1`, which a routed model no longer has.
  So for a routed `openai` model with a stored ChatGPT login, the extension removes the same four
  fields. An API key request is not changed. A chained `openai` provider is not changed either: Pi
  sent those fields to that endpoint before setup.
- **Proxy check at session start.** See the next section.
- **Session signals.** When a session ends or compacts, it tells the proxy. It sends only the session
  id, the event and the reason. The proxy then stops pinging a cache that no later request will read.
  The signal is sent after the fact and never delays Pi.

## Proxy check at session start

When a Pi session starts, the extension checks that the proxy answers. It checks only when context-guru
is installed and at least one Pi model goes to the proxy (the session's model or any other).

1. It sends `GET http://127.0.0.1:<port>/healthz`, with a 5-second limit. This is a local call. It
   makes no model call and uses no tokens.
2. If the proxy does not answer, it restarts the service once: `launchctl kickstart -k` on macOS
   (or, if the LaunchAgent is not loaded, `launchctl bootstrap`, which starts it), `systemctl --user
   restart` on Linux. It restarts only a service that setup wrote. Before it restarts, it checks
   `/healthz` once more with the same 5-second limit, so a proxy that is slow but alive is not
   restarted.
3. It checks `/healthz` again, with the same 5-second limit.
4. If the proxy still does not answer, it shows one warning. The warning says the proxy is down and
   why: the restart did not help, the service file is missing, the service file is not ours, or the
   platform has no user service. It tells you to run `/context-guru status`. It names the reset
   command only when that file exists.

When a preset, cache strategy or update cannot start the proxy, the command shows an error. The error
says the proxy is off and names the log. The log has the error from `launchctl` or `systemctl`, also
for a failed restart at session start.

The check runs in the background. The session does not wait for it. It runs once per session start
and never loops. Only while the check restarts the proxy, each request to a routed model waits for
the restart, at most 10 s; Esc ends the wait. Without this wait, the first request fails while the
proxy starts, and Pi retries it. A proxy that answers adds no wait. When the session ends, Pi
stops that session's check, the restart included. So
`pi -p` exits as soon as it has the answer, and an ended session gets no warning.

One restart runs at a time. If two Pi sessions start together, the second one waits for the first
restart, checks `/healthz` again, and does not restart a proxy that now answers.

In print mode (`pi -p`) and JSON mode there is no UI, so the warning goes to stderr. stdout carries
the answer, and a script reads errors on stderr.

You can run the same restart from a shell:

```sh
python3 /path/to/context-guru/pi-package/scripts/pi_plugin.py restart
```

## Data

The package sends the proxy only metadata: the session id, and the session end and compaction
events. The session-start check sends a bare `GET /healthz` with no body. The proxy stores what its preset and storage level say. See
[docs/data-dependence.md](../docs/data-dependence.md).

## If Pi cannot talk

If every request fails, run the reset command from a normal shell:

```sh
~/.local/state/context-guru-pi/context-guru-reset
```

It removes the route from `models.json` first, so Pi works again at once. Then it stops the service.
It removes only what context-guru wrote: a `baseUrl` that you changed after setup stays as it is.

## Files

| Path | Owner |
|---|---|
| `~/.pi/agent/models.json` | Yours. Setup changes only `providers.anthropic.baseUrl` and `providers.openai.baseUrl`. Uninstall puts back each old value from that provider's own record |
| `~/.local/state/context-guru-pi/` | context-guru: install record, routing record, proxy config, log, dashboard database, binary. `models.json.before-context-guru` is a copy for you only; uninstall uses the routing record |
| `~/Library/LaunchAgents/io.rossoctl.context-guru-pi.plist` | context-guru (macOS) |
| `~/.config/systemd/user/context-guru-pi.service` | context-guru (Linux) |

`PI_CODING_AGENT_DIR` and `XDG_STATE_HOME` move these paths, as they do for Pi.

## Limits

- **Two providers:** `anthropic` and `openai`. Other providers go direct, as before.
- **`openai-codex` is not routed.** It sends a ChatGPT login to `chatgpt.com/backend-api` with
  Pi's `openai-codex-responses` API. The proxy has no route for that backend.
- **Sign in with ChatGPT on `openai` is not tested** against the real service. It needs the extension
  (see above). With extensions off (`pi --no-extensions`), use an API key, or run uninstall.
- **OpenAI classifier calls are not served.** Pi's `openai` provider also has a Decisions
  classifier (`/v1/decisions`). The proxy serves only `/v1/responses` and `/v1/chat/completions`, so a
  classifier call on a routed `openai` provider gets a 404.
- **One proxy for all Pi sessions on the machine,** because `models.json` is per user, not per project.
- **Chain needs a URL the proxy can reproduce.** An OpenAI `baseUrl` must end in `/v1`. A URL with a
  query, a user name or password, or one that is not `http(s)` cannot be chained. Setup then offers
  only replace or no change. See [An existing baseUrl](#an-existing-baseurl-a-company-gateway).
- **A `baseUrl` on one model** (`models.<id>.baseUrl` in `models.json`) wins over the provider's.
  Setup does not read or change it, so that model goes direct, as before.

## How the proxy knows a request is from Pi

Pi calls the model through a provider SDK, so the User-Agent says `anthropic` or `openai`, not Pi. The plugin marks each routed request instead.

- The plugin sends the header `x-context-guru-client: pi`.
- The proxy never forwards this header. It drops every `x-context-guru-*` header.
- The proxy reads it in `agent.Identify`. It gives two values:
  - `Label` is the harness: `pi`. The dashboard shows it.
  - `SDK` is the old User-Agent family: `anthropic` or `openai`.
- **A rule that depends on the provider reads the raw User-Agent, `SDK` or the provider field. It never reads `Label`.**
- A new reader of the label must pick one of the two. Then add a row to the
  [readers table](../docs/design.md#readers-of-the-client-label).

To turn the Pi label off, remove the line in `extensions/context-guru.ts` that sets `CLIENT_HEADER`. Pi rows then show the SDK name again.

## Development

```sh
python3 -m unittest discover -s scripts      # controller and models.json route
node --test tests/*.test.ts                   # extension helpers (Node 22.18+)
```

See the [matrix of plugins, providers and settings](../docs/reference/plugins-matrix.md) for what each plugin offers per provider.
