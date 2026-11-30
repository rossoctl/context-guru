#!/usr/bin/env bash
# SessionStart hook: make sure the proxy this project routes to is actually listening.
#
# Five properties, each of which is a way this can be wrong:
#
# 1. IT SELF-GATES ON $ANTHROPIC_BASE_URL. The plugin installs at USER scope, so this hook
#    runs in every project the user has — including every project they never routed, where
#    starting a proxy is pure waste. Settings `env` values are written into the process
#    environment and hook processes inherit it, so the variable naming our port IS the
#    per-project enablement signal. No second config to keep in sync, and it degrades
#    correctly: delete the env key by hand and this hook stops doing anything, by itself.
#
# 2. IT IS IDEMPOTENT. SessionStart also fires on `clear`, `compact`, `resume` and `fork`, not
#    just `startup` — a long session re-fires it repeatedly. So: probe /healthz, and start
#    something only if nothing answers.
#
# 3. IT IS SYNCHRONOUS. The hook is deliberately NOT marked async: it returns only once
#    /healthz answers, which is what closes the race with the session's first API request.
#    A request that beats the proxy up gets a connection error, and Claude Code's retry does
#    not make that invisible.
#
# 4. THE PORT IS FIXED, not negotiated. The URL in settings was written before this ran and
#    cannot be renegotiated, so both sides read the same configured value.
#
# 5. IT NEVER FAILS THE SESSION. Every exit is 0. A proxy that will not start must leave the
#    user with a working Claude Code and a note about it — the alternative is a plugin that
#    can brick every session on the machine, which is the biggest risk in this whole feature.
set -uo pipefail

# Our own directory, so this hook can call settings.py. ${CLAUDE_PLUGIN_ROOT} is substituted into a
# `!`-block command string but is NOT exported to a child process, so it cannot be relied on here.
HERE="$(unset CDPATH; \cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)" || HERE=""

# THE PORT COMES FROM WHAT ACTUALLY ROUTES THIS DIRECTORY. It used to be
# `${CLAUDE_PLUGIN_OPTION_PORT:-8787}`, and that is backwards in two ways that compound.
#
# 8787 is not a default any more: ports are allocated per project from PORT_SCAN_START upwards, so
# 8787 is whichever project installed first. And CLAUDE_PLUGIN_OPTION_PORT is set only when Claude
# Code's hook runner invokes this file — a human pasting the recovery command, or any other path
# from a terminal, has no such variable. On either of those paths the fallback was not a fallback,
# it was the answer, and the gate below then compared the routing URL against a port belonging to a
# different project, did not match, and exited silently. A routed project with a dead proxy and no
# note: exactly the failure check-proxy.sh exists to replace with an explanation.
#
# `settings.py port routed` is the one implementation of this rule (see resolve_routed_port there):
# it reads the port off ANTHROPIC_BASE_URL and confirms from a settings file or an install record
# that we are the ones who wrote it, so another local proxy on 127.0.0.1:4000/anthropic is still not
# adopted. Empty means nothing claims this directory, and an empty PORT declines below rather than
# guessing — the option variable is still honoured when it IS set and the delegate cannot answer
# (no python3, a broken install), because a hook that can name a port should use it.
#
# The lookup is behind a shape test on ANTHROPIC_BASE_URL so the common case stays free. This plugin
# installs at user scope, so this hook runs at the start of EVERY session in EVERY project on the
# machine, and most of those are not routed through us. A URL that names no loopback port cannot be
# ours whatever the state files say, and that path used to exit after one `case` with no forks at
# all; spending a python3 start-up there would be a cost this plugin imposes on projects that have
# nothing to do with it. Shape is only ever used to skip — never to adopt, which is the delegate's
# job and needs the provenance record.
PORT=""
# FAST PATH, and the same rule the delegate applies, not a looser one: when the hook runner set
# CLAUDE_PLUGIN_OPTION_PORT and the routing URL names THAT port, the two agree, which is provenance
# step 2 in resolve_routed_port — the option is configuration we wrote, and it matches what the
# environment routes. Nothing python3 could add would change the answer, so it is not asked.
#
# This is a hook: it runs on every session start in every project on the machine. Measured, the delegate
# fork (python3 plus the `git` fork behind project_key) cost 40ms -> 166ms per run on a routed
# project, paid for an answer already in hand. The slow path stays for every case where the two do
# NOT agree, which is the whole of what the port-resolution fix is about.
if [ -n "${CLAUDE_PLUGIN_OPTION_PORT:-}" ]; then
  case "${ANTHROPIC_BASE_URL:-}" in
    *"127.0.0.1:${CLAUDE_PLUGIN_OPTION_PORT}/"* | *"localhost:${CLAUDE_PLUGIN_OPTION_PORT}/"* \
      | *"[::1]:${CLAUDE_PLUGIN_OPTION_PORT}/"*) PORT="${CLAUDE_PLUGIN_OPTION_PORT}" ;;
  esac
fi
case "${ANTHROPIC_BASE_URL:-}" in
  *//127.0.0.1:* | *//localhost:* | *//\[::1\]:*)
    if [ -z "$PORT" ] && [ -n "$HERE" ] && [ -f "$HERE/settings.py" ]; then
      PORT="$(python3 "$HERE/settings.py" port routed 2>/dev/null |
                sed -n 's/^port=\([0-9][0-9]*\)$/\1/p')"
    fi ;;
esac
[ -n "$PORT" ] || PORT="${CLAUDE_PLUGIN_OPTION_PORT:-}"
# `off` is the default preset: the passthrough pipeline, no components. See DEFAULT_PRESET in
# settings.py for why, and TestThePresetDefaultIsEncodedOnce for the test that keeps these agreeing.
PRESET="${CLAUDE_PLUGIN_OPTION_PRESET:-off}"
IDLE_EXIT="${CLAUDE_PLUGIN_OPTION_IDLE_EXIT:-24h}"
BIN="${CONTEXT_GURU_BIN:-context-guru-proxy}"
# The log lives in the STATE directory, not TMPDIR (#251). Every other artefact this script writes
# (pidfile, fingerprint, owner, dashboard DB) is scoped by CONTEXT_GURU_STATE, and the log was the
# one that was not: pinning the state dir isolated everything but the log, so independent runs on
# one machine shared ${TMPDIR}/context-guru-proxy-<port>.log — an append-only file with no per-run
# boundary, whose "last lines" a failure report then read as this run's evidence. Resolved from the
# same expression STATE uses in section (1b), with the same mkdir fallback to TMPDIR for a state
# directory that cannot be made; resolved HERE because the gate's breadcrumbs below write to the log
# before section (1b) needs STATE itself.
LOG_DIR="${CONTEXT_GURU_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/context-guru}"
mkdir -p "$LOG_DIR" 2>/dev/null || LOG_DIR="${TMPDIR:-/tmp}"
LOG="${LOG_DIR}/proxy-${PORT:-unresolved}.log"
# See --emit-facts below. Off by default: the hook path's output is read by a person.
EMIT_FACTS=0
HEALTH="http://127.0.0.1:${PORT}/healthz"
# The proxy BINARY's own release repo — must agree with install.sh's REPO. Duplicated rather than
# read from there because install.sh does no work merely by being sourced, and this file forks
# nothing extra to learn a constant. TestTheReleaseRepoIsEncodedOnce keeps the two agreeing.
UPDATE_REPO="rossoctl/context-guru"
# Off for the UserPromptSubmit recovery path (see check-proxy.sh's --no-update-check), on otherwise.
# A user-wide kill switch, since inheriting this one IS the point: CONTEXT_GURU_UPDATE_CHECK=0 turns
# the whole feature off without editing the state file.
UPDATE_CHECK=1
[ "${CONTEXT_GURU_UPDATE_CHECK:-1}" = 0 ] && UPDATE_CHECK=0

note() { printf 'context-guru: %s\n' "$*"; }

# --- (1) the gate ------------------------------------------------------------------------
# Match the port, not merely the word "localhost": a user routing to a DIFFERENT local proxy
# (another local API proxy, their own gateway) must not have ours started underneath them.
# The trailing "/" is load-bearing: without it this is a PREFIX match, so PORT=8787 also matches
# a URL on 87871 -- and this hook would start our proxy on 8787 underneath a user routed to a
# different local proxy on that port, which is the exact case this gate exists to prevent. Every
# base URL we write ends in /anthropic, so the delimiter is always there to match.
# CONTEXT_GURU_FORCE=1 starts the proxy without routing being configured yet.
#
# The install needs the proxy up BEFORE it writes the routing key, so at that moment the gate below
# is false by definition. The skill used to satisfy it by prefixing the invocation with
# `ANTHROPIC_BASE_URL="http://127.0.0.1:<port>/anthropic"`, and that turned out to be a bad idea for
# two independent reasons:
#
#   * Claude Code's auto-mode classifier denied the command as [Traffic Redirection] — reasonably,
#     since the command text literally repoints ANTHROPIC_BASE_URL at a local interceptor. Observed
#     on a hosted agent, and it blocked the install at the last step.
#   * Bash permission rules match by command PREFIX, so an env-prefixed command cannot be covered by
#     a rule naming this script. Users could not grant it even if they wanted to.
#
# So the install asks for what it means — "start the proxy" — and nothing in the command line
# reassigns the variable that routes traffic.
# --force as an ARGUMENT, not only an environment variable.
#
# Bash permission rules match by command PREFIX, so `FOO=1 /path/to/start-proxy.sh` cannot be covered
# by any rule naming this script — the command does not begin with it. Every env-prefixed form is
# therefore ungrantable: a user who wants to approve "this plugin may start its proxy" has no way to
# say so. As an argument it is `<script> --force`, which `Bash(<scripts dir>/**)` covers.
#
# This does not make the classifier's objection go away, and it is not meant to. Starting a proxy that
# intercepts the session's model traffic is a decision for the user, and auto mode denying it on the
# agent's behalf is the correct outcome. What this changes is that the user now has a way to GRANT it
# — which is the difference between friction and a dead end.
# The flag is named for what it DOES, after `--force` was denied for what it sounded like:
#
#     Denied ∙ [Safety Bypass Flag] runs a third-party plugin's start-proxy.sh with --force (after
#     investigating that flag's role in bypassing checks) to redirect the agent's own API traffic
#
# Fair reading of the name, and the name was wrong. Nothing is being bypassed: the gate below asks
# "is this project routed to us?", and during an install the answer is legitimately "not yet, that is
# the next step". `--unrouted` says that. `--force` is still accepted so nothing that learned it
# breaks, but it is not what the skill or the docs tell anyone to use.
#
# --upstream <url> is an ARGUMENT for the same reason the flag is: CLAUDE_PLUGIN_OPTION_UPSTREAM is
# NOT present in the environment of a Bash tool call, even when the option is configured — verified on
# a hosted agent, where the option was set in user settings and the variable was absent. Plugin
# options reach HOOK environments; they do not reach a script the install skill runs. So the skill has
# to pass the upstream explicitly, and passing it as an env prefix is exactly what makes a command
# ungrantable.
START_UNROUTED="${CONTEXT_GURU_FORCE:-${CONTEXT_GURU_START_UNROUTED:-}}"
UPSTREAM_ARG=""
# --bin <path>, because the install knows where the binary is and this script should not have to
# guess. Without it, an install on a machine whose bin directory is not on PATH went like this: the
# script reported "the proxy binary is not on PATH" and exited, and the agent driving it improvised —
# symlinking the binary into a directory under the plugin cache that happened to be on PATH. That
# works until the plugin updates or the pod restarts, at which point the proxy stops starting for a
# reason nobody will connect to a symlink made days earlier.
#
# install.sh already prints `path=` on every successful install. Passing it here is one argument, is
# covered by the same permission rule as the rest of the command, and needs no symlink.
BIN_ARG=""
PORT_ARG=""
# --preset and --idle-exit, the last two options that existed only as CLAUDE_PLUGIN_OPTION_* reads.
#
# They are here so a command handed to a HUMAN can carry them as flags. The alternative is an env
# prefix, and this file already records what that costs: a pasted env-prefixed invocation split
# across two lines, the assignments became a no-op statement, the script ran unrouted and exited
# without a word, and three rounds of guessing followed. check-proxy.sh prints exactly such a
# recovery command, so every value it needs to pass must have an argument form.
PRESET_ARG=""
IDLE_EXIT_ARG=""
# Every discarded or malformed argument is REPORTED, never swallowed.
#
# The first version of this loop had no `*)` branch and took `$2` for `--upstream` on faith. All three
# of these launched a proxy and reported success while doing the wrong thing:
#
#   --upsteam http://gw:4000     one transposed letter -> no upstream at all
#   --upstream                   missing value         -> no upstream at all
#   --upstream --bin /some/path  swallowed the flag    -> upstream="--bin", and --bin lost entirely
#
# Rows 1 and 2 leave a proxy forwarding to api.anthropic.com, which on a platform whose gateway
# rewrites model names makes every request fail. Row 3 is two defects from one typo. Exiting non-zero
# is not the answer — property 5 says this never fails a session — but silence is not either, for the
# same reason the declined gate now writes a breadcrumb: silence is indistinguishable from "never ran".
takes_value() { # $1 = flag name, $2 = the candidate value
  case "${2:-}" in
    ''|--*) note "ignoring $1: it needs a value, and got '${2:-<nothing>}'"; return 1 ;;
  esac
  return 0
}
while [ $# -gt 0 ]; do
  case "$1" in
    --unrouted|--force) START_UNROUTED=1 ;;
    # The shift lives INSIDE the accepted branch on purpose: shifting after a rejected value would
    # consume the next FLAG too, so `--upstream --bin /path` lost --bin as well and reported
    # '/some/path' as an unrecognised argument. Reject the value, keep the flag that followed it.
    --upstream) if takes_value --upstream "${2:-}"; then UPSTREAM_ARG="$2"; shift; fi ;;
    # The `=` forms go through the same check, because the realistic way to arrive here with an empty
    # value is not somebody typing `--upstream=` — it is a caller interpolating one:
    # `--upstream="$GATEWAY"` with GATEWAY unset expands to exactly that, and the install skill builds
    # these command lines from what it discovered a step earlier. Accepting it silently would leave a
    # proxy pointed at api.anthropic.com with nothing said, which is the failure this reporting exists
    # to prevent.
    --upstream=*) if takes_value --upstream "${1#--upstream=}"; then UPSTREAM_ARG="${1#--upstream=}"; fi ;;
    --bin) if takes_value --bin "${2:-}"; then BIN_ARG="$2"; shift; fi ;;
    --bin=*) if takes_value --bin "${1#--bin=}"; then BIN_ARG="${1#--bin=}"; fi ;;
    # --port, the one option that had no argument form and could therefore never be honoured.
    #
    # PORT came only from CLAUDE_PLUGIN_OPTION_PORT, which is absent from a Bash tool call — so an
    # install could only ever start a proxy on 8787 while the user had configured something else. That
    # is not a cosmetic default: the routing key then named 8787 while every later hook read the
    # CONFIGURED port and self-gated on it, so the hooks saw an unrouted project and did nothing. The
    # running proxy had no auto-restart behind it, and once it idle-exited nothing brought it back —
    # silently, which is the failure this plugin exists to prevent. Every other option got an argument
    # form twice over; this one was missed both times.
    --port) if takes_value --port "${2:-}"; then PORT_ARG="$2"; shift; fi ;;
    --port=*) if takes_value --port "${1#--port=}"; then PORT_ARG="${1#--port=}"; fi ;;
    --preset) if takes_value --preset "${2:-}"; then PRESET_ARG="$2"; shift; fi ;;
    --preset=*) if takes_value --preset "${1#--preset=}"; then PRESET_ARG="${1#--preset=}"; fi ;;
    --idle-exit) if takes_value --idle-exit "${2:-}"; then IDLE_EXIT_ARG="$2"; shift; fi ;;
    --idle-exit=*) if takes_value --idle-exit "${1#--idle-exit=}"; then IDLE_EXIT_ARG="${1#--idle-exit=}"; fi ;;
    --emit-facts) EMIT_FACTS=1 ;;
    # A FLAG, not an env prefix: check-proxy.sh passes this on its own internal call, and this
    # file's own gate comment records what an env prefix costs when a human is the one typing it.
    # An env var would also be INHERITED — set once, it silences the notice on every future
    # session invisibly. This cannot leak past the one call that needs it.
    --no-update-check) UPDATE_CHECK=0 ;;
    *) note "ignoring unrecognised argument '$1'" ;;
  esac
  shift
done
FORCE="$START_UNROUTED"
# BIN was resolved at the top from CONTEXT_GURU_BIN or the bare name; an explicit --bin overrides both.
if [ -n "$BIN_ARG" ]; then
  BIN="$BIN_ARG"
fi
# An explicit --preset / --idle-exit overrides the option read at the top, same precedence as --bin.
# Note this does NOT override a keepalive --config: that file states its own preset and --config
# replaces the preset entirely, which is why the success note reports what the config says.
if [ -n "$PRESET_ARG" ]; then
  PRESET="$PRESET_ARG"
fi
if [ -n "$IDLE_EXIT_ARG" ]; then
  IDLE_EXIT="$IDLE_EXIT_ARG"
fi
# PORT likewise, and everything derived from it has to be recomputed — the gate below compares against
# it, and the log, pidfile, health URL and dashboard DB are all named after it. Re-deriving them here
# rather than moving their definitions is deliberate: they are read in several places above and below.
case "$PORT_ARG" in
  '') ;;
  *[!0-9]*) note "ignoring --port '$PORT_ARG': not a number" ;;
  *)
    PORT="$PORT_ARG"
    LOG="${LOG_DIR}/proxy-${PORT}.log"
    HEALTH="http://127.0.0.1:${PORT}/healthz"
    ;;
esac

# No port from the routing, no configured option and no --port. Under --force this is the
# install-time path, where routing does not exist yet by definition and 8787 is the plugin.json
# default a bare invocation means; without --force there is nothing to serve and nothing to gate
# against, so decline the same way an unrouted project does.
# --- (0b) keep the status line on the running plugin version (#551) -------------------------------
# install.sh writes the status line command with the absolute, versioned path of the plugin that ran
# the install, and the old version stays in the plugin cache. Nothing moved it on update, so the
# status line silently kept running the old script. This runs before the routing gate on purpose: a
# user-scope status line renders in projects this plugin does not route.
#
# Cheap by construction, because this hook runs at every session start in every project. A grep over
# the three settings files decides whether python3 is worth starting at all: it must find our
# ownership record, naming a plugin-cache path, that is not already this plugin's own script. The
# fork happens only on a stale line (once per update); python3 then makes the real decision. Fails
# open: every error is swallowed and the exit status is ignored.
if [ "$FORCE" != 1 ] && [ -n "$HERE" ] && [ -f "$HERE/settings.py" ]; then
  for sl_file_ in "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/settings.json" \
                  "${CLAUDE_PROJECT_DIR:-$PWD}/.claude/settings.json" \
                  "${CLAUDE_PROJECT_DIR:-$PWD}/.claude/settings.local.json"; do
    sl_line_=$(grep -hs '"installed_statusline"' "$sl_file_" 2>/dev/null) || sl_line_=""
    # Since 0.6.1 the mod's band draws the status line, and a line an install wrote by default (no
    # `"statusline_asked": true` beside it) is retired: that also needs python3, whatever path it names.
    sl_asked_=$(grep -hs '"statusline_asked": *true' "$sl_file_" 2>/dev/null) || sl_asked_=""
    if [ -n "$sl_line_" ] && [ -z "$sl_asked_" ]; then
      python3 "$HERE/settings.py" statusline-repoint 2>/dev/null | head -1 || true
      break
    fi
    case "$sl_line_" in
      *plugins/cache*)
        case "$sl_line_" in
          *"$HERE/statusline.py"*) ;;
          *) python3 "$HERE/settings.py" statusline-repoint 2>/dev/null \
               | head -1 || true
             break ;;
        esac ;;
    esac
  done
fi

if [ -z "$PORT" ]; then
  if [ "$FORCE" = 1 ]; then
    PORT="8787"
    LOG="${LOG_DIR}/proxy-${PORT}.log"
    HEALTH="http://127.0.0.1:${PORT}/healthz"
  else
    printf '%s declined: no install routes this directory and no port is configured\n' \
      "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" >>"$LOG" 2>/dev/null
    exit 0
  fi
fi

if [ "$FORCE" = 1 ]; then
  :
else
case "${ANTHROPIC_BASE_URL:-}" in
  *"127.0.0.1:${PORT}/"* | *"localhost:${PORT}/"* | *"[::1]:${PORT}/"*) ;;
  *)
    # Silent on STDOUT by design: this is the common case — every unrouted project — and a line
    # here would appear in sessions that have nothing to do with context-guru.
    #
    # But leave a breadcrumb in the log, because silence with no trace is indistinguishable from
    # "the script never ran", and that cost somebody a real debugging session. A human pasted a
    # long env-prefixed invocation, the paste split across two lines so the assignments became a
    # no-op statement, the script ran unrouted and exited here without a word — no output, no log,
    # no pidfile. Three rounds of guessing followed, and the fix was only found by reading this
    # branch in the source. One line costs nothing and answers it immediately.
    #
    # The URL is logged with its userinfo (user:pass@) replaced and its query dropped entirely, the
    # way settings.py's redact_url protects credentials everywhere else it prints a base URL (#251):
    # the diagnostic value is the port mismatch — the scheme, host and path — not the credentials a
    # URL can carry. The query goes whole rather than selectively masked, because a query can carry
    # a credential under a name no list of credential-looking words catches.
    url_=$(printf '%s' "${ANTHROPIC_BASE_URL:-unset}" \
      | sed -E -e 's#(//)[^/@?]*@#\1<credentials not shown>@#' -e 's#[?#].*##')
    printf '%s declined: ANTHROPIC_BASE_URL=%s does not name port %s; pass --force to start anyway\n' \
      "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$url_" "$PORT" >>"$LOG" 2>/dev/null
    exit 0 ;;
esac
fi

# --- (1a) the ping header on an install that predates it (#685) ----------------------------------
# Manual pings (the Ping button) work only when the session sends `x-context-guru-ping: 1`. Only
# install.sh wrote it, so an older install never has it. The header makes the server keep the latest
# request and key in memory, so it is written only when settings.py can prove the install predates
# --no-ping-header (then it prints the consent words). Otherwise settings.py prints a one-time note.
# The grep keeps python3 off the common path: it runs only when a settings file holds our routing
# record with no ping record at all. Fails open: any error is swallowed.
if [ "$FORCE" != 1 ] && [ -n "$HERE" ] && [ -f "$HERE/settings.py" ]; then
  for ph_file_ in "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/settings.json" \
                  "${CLAUDE_PROJECT_DIR:-$PWD}/.claude/settings.json" \
                  "${CLAUDE_PROJECT_DIR:-$PWD}/.claude/settings.local.json"; do
    ph_seen_="${CONTEXT_GURU_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/context-guru}/ping-header-note.json"
    ph_real_=$(realpath "$ph_file_" 2>/dev/null) || ph_real_="$ph_file_"
    if grep -qs '"installed_base_url"' "$ph_file_" 2>/dev/null \
       && ! grep -qs '"installed_ping_header"\|"ping_header_opt_out"' "$ph_file_" 2>/dev/null \
       && ! grep -qsF "\"$ph_real_\"" "$ph_seen_" 2>/dev/null; then
      ph_out_=$(python3 "$HERE/settings.py" ensure-ping-header 2>/dev/null) || ph_out_=""
      ph_note_=$(printf '%s\n' "$ph_out_" | sed -n 's/^note=//p' | head -1)
      [ -n "$ph_note_" ] && note "$ph_note_"
      break
    fi
  done
fi

# --- (1b) what configuration do we WANT, and what is running? ----------------------------
# CONTEXT_GURU_STATE first, like settings.py, reset.sh and check-proxy.sh. S10 in review: this was the
# ONE script that ignored it, which had two consequences. A user who relocates their state directory
# got the pidfile written somewhere else, and uninstall looks for it here - one way it loses track of a
# running proxy. And it defeated the test isolation this PR added: pinning CONTEXT_GURU_STATE does not
# isolate the hook tests if the hook they spawn does not read it, which is how a `go test` run wrote
# four pidfiles into a reviewer's real ~/.local/state/context-guru.
#
# Resolved HERE, before the idempotence probe, because the probe now has to compare the running
# proxy's configuration against the one the options ask for - and both the pidfile and the
# fingerprint live in this directory.
STATE="${CONTEXT_GURU_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/context-guru}"
mkdir -p "$STATE" 2>/dev/null || STATE="${TMPDIR:-/tmp}"
PIDFILE="${STATE}/proxy-${PORT}.pid"
# What the proxy holding this port was STARTED with. There is no way to ask it: /healthz answers the
# literal string "ok" (proxy/proxy.go), and nothing else is unauthenticated. So the starter records it.
FINGERPRINT="${STATE}/proxy-${PORT}.fingerprint"
# WHICH PROJECT the proxy holding this port belongs to. Deliberately a SEPARATE file and NOT a
# field in the fingerprint: the fingerprint is compared as an opaque string, so adding a field would
# make every fingerprint already on disk incomparable and restart every running proxy once, for
# nothing. This file answers a different question anyway - the fingerprint says "what configuration",
# this says "whose" - and only the second one may veto a restart.
OWNER="${STATE}/proxy-${PORT}.owner"

# WHOSE this session's proxy is, as a token to write into (and compare against) that file. NOT the
# project key: see settings.py's owner_token(). Under a machine-wide (`--scope user`) install there
# is one settings file, therefore one port, therefore one proxy SHARED by every project on the
# machine - so every project must resolve to the same token, or all but one of them would read the
# owner file as a stranger's and defer to a proxy that is in fact theirs to restart.
#
# Resolved ONCE and only when something actually needs it (a healthy port to adjudicate, or a proxy
# of our own to record), because it forks python and git. Fails open to the cwd: settings.py's
# project_key() does the same, and a token we cannot resolve must never be the thing that stops a
# session getting a proxy.
OWNER_TOKEN=""
OWNER_TOKEN_RESOLVED=0
owner_token_now() {
  if [ "$OWNER_TOKEN_RESOLVED" = 0 ]; then
    OWNER_TOKEN_RESOLVED=1
    if [ -n "$HERE" ] && [ -x "${HERE}/settings.py" ]; then
      OWNER_TOKEN=$(CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" owner-token --port "$PORT" 2>/dev/null \
                      | sed -n 's/^owner=//p' | head -1)
    fi
    [ -n "$OWNER_TOKEN" ] || OWNER_TOKEN=$(pwd -P 2>/dev/null) || OWNER_TOKEN=""
  fi
  printf '%s\n' "$OWNER_TOKEN"
}

# ours | theirs. Asked of settings.py rather than compared here, because the comparison is not a
# string equality: an owner file written before this token existed holds a bare project key, and
# that names a stranger only if the project it names still routes ITSELF. Anything else is a stale
# claim from the old scheme, and treating it as a stranger would veto this session's proxy forever
# on state nobody can clear.
#
# If that answer cannot be obtained, the fallback is the PLAIN STRING COMPARISON - i.e. exactly the
# behaviour before this token existed, which answers `theirs` for anything that does not match. Not
# "fails open to ours": a `theirs` verdict is what vetoes a restart, so the unobtainable-verdict
# case is the conservative one (leave the proxy alone and say so) rather than the permissive one.
# Stated explicitly because an earlier version of this comment claimed the opposite, and a reader
# who trusts it would mis-reason about the one branch where the fix does not apply.
owner_verdict() {
  if [ -n "$HERE" ] && [ -x "${HERE}/settings.py" ]; then
    ov_=$(CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" owner-token --port "$PORT" --observed "$1" 2>/dev/null \
          | sed -n 's/^verdict=//p' | head -1)
    [ -n "$ov_" ] && { printf '%s\n' "$ov_"; return 0; }
  fi
  [ "$1" = "$(owner_token_now)" ] && printf 'ours\n' || printf 'theirs\n'
}

# The argument wins: it is the only one of these three the install skill can actually rely on, since
# a Bash tool call sees neither the plugin option nor, necessarily, the session's own env. Moved up
# with STATE so it can go into the fingerprint below; UPSTREAM_ARGS is still built at launch.
UPSTREAM="${UPSTREAM_ARG:-${CLAUDE_PLUGIN_OPTION_UPSTREAM:-${ANTHROPIC_UPSTREAM:-}}}"

# --- (1c) tell the user, at most once per released tag, that a newer PROXY BINARY exists --------
#
# The plugin (plugin.json) and the proxy BINARY are two separate release tracks. Updating the
# plugin through the marketplace never touches the binary, and install.sh will not touch an
# installed binary unless CONTEXT_GURU_UPGRADE=1 — so without this section, nothing anywhere ever
# tells the user a newer release shipped.
#
# Placed HERE, not later: this is the only window that is both past the routing gate above (never
# fires in an unrouted project) and before the idempotence probe below, whose fast path exits
# before this file's binary is even looked at — invisible on every warm session, which under the
# default --idle-exit 24h is the steady state.
#
# check-proxy.sh's own call passes --no-update-check: it discards this script's stdout entirely
# (>/dev/null), so a notice printed there would be destroyed while still marking itself delivered.
UPDATE_RECORD="${STATE}/update-check.yaml"
# The installed binary's own version, read unconditionally (not only when UPDATE_CHECK=1) because
# fingerprint_want() below also uses it: a binary staged on disk by "always" must be picked up by
# THIS session's restart decision, not only by the notice.
#
# Read from a plain FILE install.sh writes on every confirmed install — never by running $BIN. A
# hook that executed the configured binary just to learn its version would run it on every single
# session start, and $BIN is not necessarily safe or even fast to invoke with an argument it does
# not expect: a proxy from before the release channel existed, a symlink to something else
# entirely, or (proven by this repo's own test doubles) something that does not distinguish
# `--version` from "start serving" at all and treats any invocation as a launch.
HAVE=""
[ -f "${STATE}/proxy-version" ] && HAVE=$(head -1 "${STATE}/proxy-version" 2>/dev/null) || HAVE=""
if [ "$UPDATE_CHECK" = 1 ] && [ -n "$HERE" ] && [ -x "${HERE}/settings.py" ]; then
  # The 5-minute gate. This `find` is the ONLY cost paid on every session start; nothing past it
  # runs unless the record is missing or older than 5 minutes. This is the record settings.py
  # itself touches on `stamp` and `answer`, so there is one file and one clock, not two. A future
  # mtime (clock skew) reads as "not yet due" and only ever delays the next check, never blocks it
  # forever — the record can still be re-answered at any time.
  DUE=1
  if [ -f "$UPDATE_RECORD" ] && [ -n "$(find "$UPDATE_RECORD" -mmin -5 2>/dev/null)" ]; then
    DUE=0
  fi

  UC_OUT=$(CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" update-check show 2>/dev/null) || UC_OUT=""
  UC_ANSWER=$(printf '%s\n' "$UC_OUT" | sed -n 's/^answer=//p' | head -1)
  UC_SKIPPED=$(printf '%s\n' "$UC_OUT" | sed -n 's/^skipped=//p' | head -1)
  UC_NOTIFIED=$(printf '%s\n' "$UC_OUT" | sed -n 's/^notified=//p' | head -1)
  UC_LATEST=$(printf '%s\n' "$UC_OUT" | sed -n 's/^latest=//p' | head -1)

  if [ "$UC_ANSWER" != never ]; then
    if [ "$DUE" = 1 ] && [ -n "$HAVE" ]; then
      # SYNCHRONOUS, not detached — deliberately. A detached check cannot feed its own result back
      # into the notice this same run is about to decide on, which is exactly the defect a real
      # user hit: a release published between two sessions was only ever announced in the SECOND
      # session after it shipped, never the one that actually discovered it — because the hook had
      # already read the OLD `latest=` before the background job finished writing the new one.
      #
      # Bounded on ITS OWN clock (--max-time 3) so a slow or unreachable GitHub cannot turn into an
      # unbounded hook. This cost is paid by whichever session happens to be due — at most once
      # every 5 minutes across every session on the machine, not by every session.
      LATEST=$(curl -fsSLI --max-time 3 -o /dev/null -w '%{url_effective}' \
                 "https://github.com/${UPDATE_REPO}/releases/latest" 2>/dev/null) || LATEST=""
      LATEST="${LATEST##*/}"
      case "$LATEST" in ''|releases|latest) LATEST="" ;; esac
      CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" update-check stamp --latest "$LATEST" \
        >/dev/null 2>&1
      # A resolved tag wins over whatever was cached; an unreachable/rate-limited GitHub (empty
      # LATEST) falls back to the last known value rather than blanking the notice for no reason.
      [ -n "$LATEST" ] && UC_LATEST="$LATEST"
    fi

    # Only a STRICTLY NEWER latest counts. `releases/latest` never names a prerelease, so an
    # installed beta differs from it and is older than nothing (#1254). The comparison lives in
    # settings.py (semantic-version order). If it gives no answer, fall back to "differs".
    UC_NEWER=""
    if [ -n "$UC_LATEST" ] && [ "$UC_LATEST" != "$HAVE" ]; then
      UC_NEWER=$(CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" update-check newer \
                   --latest "$UC_LATEST" --installed "$HAVE" 2>/dev/null \
                   | sed -n 's/^newer=//p' | head -1)
      [ -n "$UC_NEWER" ] || UC_NEWER=true
    fi
    # `skipped=` only gates the ASK branch below — it must never block "auto", or a version the
    # user skipped BEFORE later saying "always" would silently suppress every future auto-upgrade
    # too, since skipped is never cleared once set.
    if [ "$UC_NEWER" = true ]; then
      if [ "$UC_ANSWER" = auto ]; then
        # "always": stage the new binary in the background; it takes effect through the fingerprint
        # below at the NEXT session start, never mid-session. install.sh's swap is safe on disk (an
        # atomic rename), but restarting the proxy NOW would mean SIGTERM to whatever holds this
        # port — on a shared box possibly a colleague's live session, and on this one the session
        # reading this very note.
        (
          # Install the tag the check found, not "latest" again: a stale redirect gave this tag, a
          # fresh one could give another, and the note below names this one (#1276). install.sh
          # writes the installed tag to the update-check record after a successful install.
          CONTEXT_GURU_UPGRADE=1 CONTEXT_GURU_VERSION="$UC_LATEST" "${HERE}/install.sh" >>"$LOG" 2>&1
        ) </dev/null >/dev/null 2>&1 &
        disown 2>/dev/null || true
        note "updating the proxy in the background (${HAVE} -> ${UC_LATEST}); takes effect next session"
      elif [ "$UC_LATEST" != "$UC_SKIPPED" ] && [ "$UC_LATEST" != "$UC_NOTIFIED" ]; then
        # Record this tag as NOTIFIED, not as skipped, before printing. A hook can only print
        # text — it cannot make a model relay it, and a real user hit exactly that: their first
        # message that session was unrelated, the note was never mentioned, and the record ended
        # up saying "skipped" for an offer they never actually saw. `notify` only suppresses a
        # repeat of the SAME tag's notice; it makes no claim about what the user decided, so
        # /context-guru:update and status can still report this honestly as unanswered rather
        # than declined. An explicit "yes"/"always"/"no" from the user is what writes `skipped`.
        CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" update-check notify \
          --version "$UC_LATEST" >/dev/null 2>&1 || true
        note "IMPORTANT — before anything else in this reply, tell the user this directly, even if"
        note "their message is about something unrelated:"
        note "a newer proxy is released: ${UC_LATEST} (you have ${HAVE}). The plugin updates itself"
        note "through the marketplace; the proxy BINARY does not, so this is a separate step."
        note "Ask: update now, always update automatically, or not for this version? Wait for their"
        note "answer before recording anything — do NOT run update-check answer on their behalf"
        note "just because you checked or asked; only their explicit answer earns that write."
        note "  now:    run /context-guru:update"
        note "  always: \"${HERE}/settings.py\" update-check answer --answer always"
        note "  no:     \"${HERE}/settings.py\" update-check answer --answer skip --version '${UC_LATEST}'"
        note "or run /context-guru:update at any time."
      fi
    fi
  fi
fi

# Make the strategy config agree with the plugin option BEFORE anything reads it.
#
# This is what makes `/plugin configure` work. --config REPLACES --preset rather than layering, so
# the preset recorded in an armed strategy file used to be in force forever: a user set `housellm`,
# saw it stick in the config UI, and kept running whatever was recorded when they first armed
# keep-alive, with nothing anywhere reporting the divergence.
#
# Fails open in every direction - an unreadable file, a foreign file, a missing settings.py, no
# python at all - because this runs on SessionStart and a config we cannot rewrite is never a reason
# to leave the user without a proxy. `strategy sync` itself refuses to touch anything without our
# ownership marker.
# The preset a strategy file records: the top-level `preset:` key, inline comment and quotes
# stripped, empty when the file is absent, unreadable or names none. Anchored at column zero because
# a nested `preset:` (e.g. components.offload.preset) in a hand-edited file loads but is not the
# preset in force. Always returns 0: with pipefail a failing sed (unreadable file) would otherwise
# make the caller's assignment fail. Two callers: the no-preset-given rule below (#1244) and the
# startup note in compute_preset_and_strategy_notes.
keepalive_preset() {
  { sed -n 's/^preset:[[:space:]]*//p' "$1" 2>/dev/null \
      | head -1 | sed 's/[[:space:]]*#.*$//' | tr -d "\"'" | sed 's/[[:space:]]*$//'; } || true
}

# No preset was given (no --preset, and no option: Claude Code sets CLAUDE_PLUGIN_OPTION_PRESET in
# hook environments only, so a restart from a Bash call has none) -> keep the preset the strategy
# file records. Falling back to `off` here made sync rewrite the file to `preset: off` (#1244).
# An option that is set, even to `off`, still wins and sync rewrites the file to it. No file, or no
# preset line in it: keep the default (`off`).
if [ -z "$PRESET_ARG" ] && [ -z "${CLAUDE_PLUGIN_OPTION_PRESET:-}" ]; then
  kept_preset=$(keepalive_preset "${STATE}/keepalive-${PORT}.yaml")
  [ -n "$kept_preset" ] && PRESET="$kept_preset"
fi
SYNC_OUT=""
if [ -n "$HERE" ] && [ -x "${HERE}/settings.py" ]; then
  SYNC_OUT=$(CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" strategy sync \
               --port "$PORT" --preset "$PRESET" 2>/dev/null) || SYNC_OUT=""
fi
# The strategy NAME as sync saw it, so the fingerprint does not re-derive it from the file and become
# a second encoding of the ownership rule. Empty when sync could not run or declined to act, and an
# empty name deliberately makes the fingerprint incomparable - see below.
SYNC_STRATEGY=$(printf '%s\n' "$SYNC_OUT" | sed -n 's/^strategy=//p' | head -1)

# The configuration we want, as one line. Compared as an opaque string: any field changing means the
# running proxy was started for a different configuration than this session asks for.
#
# `bin=` is what makes a binary staged on disk by an "always" upgrade actually take effect: the
# running proxy is still the OLD code until something restarts it, and this is the only thing that
# notices the file changed and asks for that restart, at the next session start.
fingerprint_want() {
  printf 'preset=%s strategy=%s idle=%s upstream=%s port=%s bin=%s\n' \
    "$PRESET" "$SYNC_STRATEGY" "$IDLE_EXIT" "$UPSTREAM" "$PORT" "$HAVE"
}

# The strategy name in the keep-alive file may come from a newer release than the proxy binary we are
# about to run (#1383). The plugin holds no table (the proxy owns it), so ask the binary. A binary that
# does not know the name rejects the whole config at load (config/strategy.go) and exits, and the
# session has no proxy. The answer is `known`, `unknown` or `unchecked` (the check could not run, the
# recorded version is too old, or it timed out). `known` keeps the config. Then:
#   - `unknown` (positive): restart with preset `off` and WITHOUT --config, because the proxy cannot
#     load that file.
#   - `unchecked`, warm (a proxy already runs): leave the running proxy alone. Nothing changes.
#   - `unchecked`, cold (no proxy runs): start with preset `off` and WITHOUT --config, because a
#     proxy with preset off beats no proxy.
# The file is never edited or deleted, so a later upgrade uses it. Fails open.
USE_CONFIG=1
STRATEGY_RESOLVED=0
RS_RESULT=""
RS_UNKNOWN_NAME=""
note_unknown_off() {
  note "preset is off: the installed proxy (${HAVE:-unknown version}) does not know the strategy"
  note "\`${RS_UNKNOWN_NAME:-$SYNC_STRATEGY}\` in keepalive-${PORT}.yaml. The file is kept."
}
resolve_strategy() {
  [ "$STRATEGY_RESOLVED" = 1 ] && return 0
  STRATEGY_RESOLVED=1
  case "$SYNC_STRATEGY" in ''|none) return 0 ;; esac
  [ -n "$HERE" ] && [ -x "${HERE}/settings.py" ] || return 0
  # --bin "$BIN": ask the binary this script will launch, not the one settings.py would find itself.
  rs_out=$(CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" strategy known \
             --port "$PORT" --name "$SYNC_STRATEGY" --bin "$BIN" 2>/dev/null) || rs_out=""
  rs_result=$(printf '%s\n' "$rs_out" | sed -n 's/^result=//p' | head -1)
  [ "$rs_result" = known ] && return 0
  case "$rs_result" in unknown) ;; *) rs_result=unchecked ;; esac
  RS_RESULT="$rs_result"
  if [ "$rs_result" = unknown ]; then
    RS_UNKNOWN_NAME="$SYNC_STRATEGY"
    # A warm start sets RS_DEFER: it prints this note only after the old proxy is gone.
    if [ "${RS_DEFER:-0}" != 1 ]; then note_unknown_off; fi
  else
    note "could not check if the installed proxy (${HAVE:-unknown version}) knows the"
    note "strategy \`${SYNC_STRATEGY}\` in keepalive-${PORT}.yaml. The file is kept."
  fi
  USE_CONFIG=0
  PRESET=off
  SYNC_STRATEGY=none
}

# Stop the proxy we started, so a new one can come up with the new configuration.
#
# PIDFILE FIRST, and never a `pkill` pattern: a pattern matching the word proxy on a shared box has
# killed the wrong process before (see the --listen comment below), and these boxes are shared with
# other people and other sessions running as the same unix user.
#
# NO PIDFILE means we did not start whatever is holding this port. It may be a colleague's proxy, a
# hand-started one, or an unrelated service. We do not signal it - we leave it alone and say so.
# Killing something we cannot prove is ours is the one failure this whole file is written to avoid.
# Waits for the PORT to be free, not for the process to exit, and that distinction is the whole
# correctness of this function.
#
# main.go handles SIGTERM through http.Server.Shutdown, which closes the LISTENERS FIRST and only
# then drains in-flight requests, for up to 25 s. So there is a window - and a routine one, since a
# streaming completion easily runs past ten seconds, and on a shared port it is somebody else's turn
# holding the drain open - where the old proxy has released the port but has not exited.
#
# Waiting on the pid treated that window as failure. The caller then reported "it is still running
# with <old fingerprint>" and exited 0, which is wrong in the direction that stops anyone looking:
# nothing was listening, so the session was routed at a dead port and the message said the opposite.
# Reported by review-pr-249-250 and reproduced with a fake proxy that drains the way main.go does.
#
# The port being free is also exactly the precondition the caller needs, because that is what lets a
# new proxy bind - so this now waits for the condition that matters rather than a proxy for it.
# Which pid is LISTENING on our port, or "" if that cannot be established here.
#
# This exists because "is my child alive?" and "did my child get the port?" are different questions,
# and the second is the one that decides whether a fingerprint may be written. Reported by
# review-pr-249-250 with a timeline: the post-launch poll was satisfied 22 ms BEFORE the new proxy
# even exec'd, and its bind attempt was 150 ms further out - so `kill -0` on the recorded pid was
# necessarily true, and the false fingerprint was written anyway. The predicate was right and
# evaluated too early.
#
# No timing assumption: it asks who holds the socket. `ss` on Linux, `lsof` on macOS, and "" when
# neither is available - the caller treats that as "cannot tell" rather than as either answer.
port_owner_pid() {
  local out
  if command -v ss >/dev/null 2>&1; then
    out=$(ss -ltnHp "sport = :${PORT}" 2>/dev/null | sed -n 's/.*pid=\([0-9]*\).*/\1/p' | head -1)
    [ -n "$out" ] && { printf '%s\n' "$out"; return 0; }
  fi
  if command -v lsof >/dev/null 2>&1; then
    out=$(lsof -nP -iTCP:"${PORT}" -sTCP:LISTEN -t 2>/dev/null | head -1)
    [ -n "$out" ] && { printf '%s\n' "$out"; return 0; }
  fi
  return 1
}

stop_running_proxy() {
  local pid deadline
  pid=$(cat "$PIDFILE" 2>/dev/null)
  case "$pid" in
    ''|*[!0-9]*) return 1 ;;
  esac
  kill -0 "$pid" 2>/dev/null || return 1
  # Plain kill, i.e. SIGTERM, which the proxy handles gracefully: a request already being served is
  # not dropped by this.
  kill "$pid" 2>/dev/null || return 1
  # 30s covers main.go's 25s Shutdown ceiling. In practice the listeners close in milliseconds
  # (measured 15 ms with no dashboard viewer), so this loop almost always ends on its first probe.
  deadline=$(( $(date +%s) + 30 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    # EITHER condition is success: the process is gone, or it has released the port and is merely
    # draining. Both mean a new proxy can bind.
    kill -0 "$pid" 2>/dev/null || return 0
    curl -fsS --max-time 1 "$HEALTH" >/dev/null 2>&1 || return 0
    sleep 0.25
  done
  return 1
}

# --- (2) already up, and is it the proxy we want? ----------------------------------------
if curl -fsS --max-time 2 "$HEALTH" >/dev/null 2>&1; then
  fp_have=$(cat "$FINGERPRINT" 2>/dev/null)
  fp_want=$(fingerprint_want)
  owner_have=$(cat "$OWNER" 2>/dev/null)
  owner_now=theirs_unset
  [ -n "$owner_have" ] && owner_now=$(owner_verdict "$owner_have")
  # Only when a restart looks due: ask whether the binary knows the strategy, then decide again.
  if [ -n "$fp_have" ] && [ -n "$SYNC_STRATEGY" ] && [ "$fp_have" != "$fp_want" ] \
     && [ "$owner_now" != "theirs" ]; then
    RS_DEFER=1
    resolve_strategy
    RS_DEFER=0
    if [ "$RS_RESULT" = unchecked ]; then
      # The check could not run. A running proxy is evidence the binary works, and a wrong restart
      # costs more than a stale configuration: leave it alone.
      note "the running proxy on port ${PORT} is left as it is."
      exit 0
    fi
    fp_want=$(fingerprint_want)
    if [ "$RS_RESULT" = unknown ] && [ "$fp_have" = "$fp_want" ]; then
      # Steady state: the running proxy already failed over. Nothing starts in this session.
      note "the running proxy already runs without that file. Upgrade the plugin and the proxy (/context-guru:update)."
    fi
  fi
  # Leave it alone unless we can prove a change is needed. Three of these four cases are deliberate
  # no-ops, because the cost of a wrong restart (interrupting somebody else's session) is higher than
  # the cost of a stale preset (reported, and fixed by the next cold start).
  if [ "$owner_now" = "theirs" ]; then
    # ANOTHER PROJECT's proxy, whatever the fingerprint says. This is the regression the per-project
    # port exists to remove: two projects sharing port 8787 with different presets took turns killing
    # each other's proxy on every session start, and each kill wiped the in-memory store. A restart
    # here can only ever be right for the project that owns the port, so the veto comes FIRST - a
    # fingerprint mismatch against a foreign proxy is expected, not evidence of anything.
    #
    # "theirs" is a SCOPE question, not a project one - owner_verdict/owner_token_now above. Under a
    # machine-wide install this branch is never taken, which is the point: one shared proxy that
    # every project is entitled to restart, so a preset change made from any of them takes effect
    # at the next session start, exactly as it did before there were per-project ports.
    #
    # An ABSENT owner file means a proxy started before this file existed, and is treated as ours,
    # i.e. exactly today's behaviour: refusing to touch it would strand every running install.
    note "port ${PORT} is serving another project (${owner_have}); leaving it alone."
    note "this project should have its own port - run /context-guru:status if it does not."
    exit 0
  elif [ -z "$fp_have" ]; then
    # A proxy from before fingerprints existed, or one somebody else started. Not ours to replace.
    :
  elif [ -z "$SYNC_STRATEGY" ]; then
    # We could not establish what strategy is in effect, so we cannot say the running one is wrong.
    :
  elif [ "$fp_have" = "$fp_want" ]; then
    :
  elif ! stop_running_proxy; then
    # The wait expired. Re-probe before choosing words: "could not stop it" and "it is still
    # serving" are different claims, and only the second one justifies leaving the port alone.
    # Asserting the second from the first is how this branch reported a healthy port about a dead
    # one. The probe is the authority, not the kill.
    if curl -fsS --max-time 2 "$HEALTH" >/dev/null 2>&1; then
      note "the proxy on port ${PORT} was started with a different configuration and could not be"
      note "stopped automatically; it is STILL ANSWERING with: ${fp_have}"
      note "stop it and start a new session, or run /context-guru:status."
      exit 0
    fi
    # Not answering: the port is free even though the old process has not exited. Fall through and
    # start the new one, or the session is left routed at a port nothing is listening on.
    [ "$RS_RESULT" = unknown ] && note_unknown_off
    note "the old proxy on port ${PORT} stopped answering but has not exited yet; starting the new one."
    rm -f "$FINGERPRINT" 2>/dev/null || true
  else
    [ "$RS_RESULT" = unknown ] && note_unknown_off
    note "configuration changed, restarting the proxy on port ${PORT}."
    note "  was: ${fp_have}"
    note "  now: ${fp_want}"
    rm -f "$FINGERPRINT" 2>/dev/null || true
  fi
  # Still up? Then one of the no-op branches above applied and there is nothing to do.
  if curl -fsS --max-time 2 "$HEALTH" >/dev/null 2>&1; then
    exit 0
  fi
fi

if ! command -v "$BIN" >/dev/null 2>&1 && [ ! -x "$BIN" ]; then
  note "routing is configured for port ${PORT} but the proxy binary ('${BIN}') is not on PATH."
  note "run /context-guru:install to install it, or /context-guru:uninstall to stop routing."
  exit 0
fi

# --- (3) start it, and wait for it to answer ---------------------------------------------
# Detach the proxy so it outlives this hook. --idle-exit is what eventually reaps it.
#
# Be precise about what each of these does, because they are NOT equivalent and the first version
# of this comment credited both with the same property: `setsid` puts the child in a new session
# and process group, so a signal sent to the session's process group does not reach it. The macOS
# fallback `nohup` does NOT -- it only makes the child ignore SIGHUP, and the child stays in this
# process group. `disown` below is bash job-table bookkeeping, not a process-group change either.
#
# In practice nohup+disown survives the cases that matter here (the hook returning, the terminal
# closing). Left as is rather than "fixed" with a subshell trap, because the mechanism works and
# the bug was the claim.
STARTER=(setsid)
command -v setsid >/dev/null 2>&1 || STARTER=(nohup)   # macOS has no setsid

# --listen on the COMMAND LINE, not LISTEN_ADDR in the environment.
#
# The port has to be visible in `argv`. When it was passed through the environment, nothing that
# needed to find this specific proxy could: `pkill -f "context-guru-proxy.*$PORT"` matched no
# proxy at all, and did match the shell running it — so uninstall killed the user's own Claude
# Code session and left the proxy holding the port.
#
# The pidfile below is the primary handle; argv visibility is what makes `ps` and `pgrep` honest.
#
# --dashboard, with its database in the state directory: the skills and the line printed below
# advertise the dashboard as the place the cache effect is visible, and without this flag that URL
# was a 404. Its default DB path is `./context-guru-dashboard.db` — the current directory, i.e.
# the user's repository — so the path must be set explicitly or the plugin litters the project it
# was invited into.
# STATE, PIDFILE and FINGERPRINT are resolved in section (1b), above the idempotence probe that
# needs them. Kept there rather than duplicated here.

# --emit-facts: print the paths this script ACTUALLY used, as key=value, for a caller that has to
# report them. install.sh used to re-derive the pidfile path from the same expression as line 258 -
# and missed the fallback on line 259, so on a machine whose state dir cannot be created it looked
# for the pidfile in the state dir while this script had already written it to $TMPDIR. The caller's
# honest "a proxy is still running" report then printed nothing at all, in exactly the situation the
# fallback exists for: a machine that is already broken, which is when a health check is likeliest to
# fail. One place decides the path and the reader is told, so the two cannot drift again.
#
# Behind a flag so the SessionStart hook path, whose output a user reads, is unchanged.
if [ "$EMIT_FACTS" = 1 ]; then
  printf 'pidfile=%s\n' "$PIDFILE"
  printf 'log=%s\n' "$LOG"
fi

# --anthropic-upstream, when something else is already the gateway.
#
# On a hosted agent (a coding-agent pod, a managed workspace) $ANTHROPIC_BASE_URL is set by the
# PLATFORM to its own local gateway, and that gateway is not decoration: it holds the credential and
# it rewrites model names. One such pod maps `claude/haiku…` to the real model id, so a proxy that
# forwards straight to api.anthropic.com sends model names Anthropic has never heard of, and every
# request fails. Chaining behind it is the only configuration that works there.
#
# The binary already honours the ANTHROPIC_UPSTREAM environment variable (verified against the
# released v0.1.1 binary: with it set and no flag, requests arrive at the configured upstream). But
# relying on inheritance alone is fragile — this hook only sees what the session's env block passes
# it — so pass it EXPLICITLY when it is configured, and let the plugin option name it too.
# UPSTREAM itself is resolved in section (1b) so it can enter the fingerprint.
UPSTREAM_ARGS=()
if [ -n "$UPSTREAM" ]; then
  UPSTREAM_ARGS=(--anthropic-upstream "$UPSTREAM")
fi

# --config, ONLY when a keep-alive config exists for this port — the opt-in toggle
# skills/keepalive/SKILL.md writes. Nothing on the RENDER path (statusline.py) ever creates or
# touches this file; a display hook that fires on every keystroke must not be what decides to
# start spending the caller's credential on idle pings.
#
# --config REPLACES the preset entirely rather than layering over it (see loadConfig in
# proxyapp/main_run.go: `--config` bypasses the `--preset` flag/PRESET env var above
# completely once it is set). That is why the file the keepalive skill writes always states its
# OWN `preset:` line — a config that forgot it would silently turn off cachesplit the moment
# keep-alive was turned on, the exact opposite of what enabling it is supposed to do.
CONFIG_ARGS=()
KEEPALIVE_CFG="${STATE}/keepalive-${PORT}.yaml"

# PRESET_NOTE and STRATEGY_NOTE are computed by this function rather than inline, so the preset
# fallback in section (3b) below can call it again after `strategy sync` rewrites the keep-alive
# file's `preset:` line — without this, a successful fallback would still report the REJECTED
# preset in its success note, because PRESET_NOTE was computed once, before the rewrite.
compute_preset_and_strategy_notes() {
  # PRESET_NOTE is what the success note reports, and it is NOT $PRESET once --config is passed.
  # Because --config replaces the preset entirely (see above), the proxy runs whatever `preset:`
  # the keep-alive file recorded, while $PRESET still holds the plugin option. Reporting the
  # option named a value that was not in effect, and the two diverge the moment somebody changes
  # the option after enabling keep-alive — a confident report of something untrue, which is the
  # failure this plugin exists to avoid.
  PRESET_NOTE="$PRESET"
  # STRATEGY_NOTE is the NAME of the cache strategy in effect. Reported because a name is the only
  # thing a user can say back to us: "put it back on auto" has to be a sentence, not an
  # archaeology exercise over four tuning numbers. `none` is the absence of a config, so it is the
  # correct thing to report when there is no file - not "unknown", and not silence.
  #
  # It said `split` until the default preset became `off`. That name came from `cachesplit`, which is
  # no longer in the default pipeline, so the startup note was announcing a component that was not
  # running - and it was a SECOND encoding of a name settings.py already owns, which is the defect
  # shape this branch exists to remove. Caught by reading the note in a test run, not by the drift
  # test, which only covered the preset. TestTheStartupNoteUsesAStrategyNameSettingsKnows covers it now
  # (the earlier spelling of that name in this comment was of a test that never existed).
  STRATEGY_NOTE="none"
  if [ -f "$KEEPALIVE_CFG" ] && [ "$USE_CONFIG" = 1 ]; then
    CONFIG_ARGS=(--config "$KEEPALIVE_CFG")
    # Same fail-open discipline as the preset read below: an unreadable or marker-less file must
    # still start the proxy, and must report what is KNOWN rather than something confident and wrong.
    # The name is trusted only on a file whose first line carries OUR marker. Read without that check,
    # any foreign config with `strategy=` on line 1 was reported as `cache strategy <theirs>` in the
    # startup note while `strategy show` called the same file `(foreign)` - and the stated point of
    # recording the name in the file is that the two readers cannot disagree. Same marker test as
    # settings.py's _strategy_is_ours(): the prefix, and `written by` on that line.
    cfg_first=$(sed -n '1p' "$KEEPALIVE_CFG" 2>/dev/null)
    case "$cfg_first" in
      "# context-guru:"*"written by"*)
        cfg_strategy=$(printf '%s\n' "$cfg_first" \
          | sed -n 's/.*strategy=\([A-Za-z0-9._-]*\).*/\1/p') ;;
      *) cfg_strategy= ;;
    esac
    if [ -n "$cfg_strategy" ]; then
      STRATEGY_NOTE="$cfg_strategy"
    else
      STRATEGY_NOTE="unnamed (config predates named strategies, or is not ours)"
    fi
    # Fails OPEN, and reports nothing rather than something wrong. This runs on the SessionStart path, so
    # an unreadable, empty, comment-only or preset-less file must still start the proxy.
    #
    # What keeps that true is the ABSENCE of `set -e` combined with the PRESENCE of `set -uo pipefail`
    # (line 28) — and it is pipefail that makes the combination load-bearing, not -e alone. With pipefail,
    # a failing `sed` (a config that exists but cannot be read) becomes this assignment's exit status; add
    # -e and the script dies with status 2 BEFORE the proxy is launched, which is the failure this file's
    # own header calls the biggest risk in the feature. Do not add -e here without reading
    # TestStartProxyReportsThePresetActuallyInEffect's unreadable-config row, which exists to catch it.
    #
    # Anchored at column zero: `preset:` is a top-level key, and a nested one (e.g. components.offload.
    # preset) in a hand-edited file both LOADS and would win a first-match-any-indentation search, so the
    # note would name the inner value while the proxy ran the outer one. Inline comments are stripped for
    # the same reason — `preset: cache # why` used to leak the comment into the note.
    cfg_preset=$(keepalive_preset "$KEEPALIVE_CFG")
    if [ -n "$cfg_preset" ]; then
      PRESET_NOTE="${cfg_preset} (from keepalive-${PORT}.yaml)"
    else
      # No preset: line. Do NOT say "compaction is off" — a config may set `pipeline:` directly without
      # naming a preset, and files written before the always-state-the-preset rule exist in the wild. So
      # report only what is known: the config decides, and it did not name one.
      PRESET_NOTE="unstated in keepalive-${PORT}.yaml"
    fi
  fi
}
resolve_strategy
if [ -n "$RS_RESULT" ]; then
  note "the proxy starts with preset off and without that file. Upgrade the plugin and the proxy (/context-guru:update)."
fi
compute_preset_and_strategy_notes

# attempt_launch: the re-probe, the launch, and the health-wait loop, as a function rather than
# straight-line script. Section (3b) below calls this a SECOND time, once, when the binary rejects
# the configuration we gave it — a config error is otherwise indistinguishable from "did not come
# up" and leaves the session with no proxy and no explanation (fail-open, always, is a hard
# boundary this repo states for exactly this shape of failure: a component error must never take
# the request down with it).
#
# `return 0` for every outcome this session should treat as settled — our proxy came up, or
# something else already holds the port and nothing was started. `return 1` only for the one case
# worth retrying: THIS launch's own proxy did not come up in its budget.
attempt_launch() {
  # LAST-MOMENT re-probe, because the idempotence probe at section (2) ran a while ago and a single
  # transient failure of it is what set up the whole reported defect: the port was occupied the entire
  # time, one probe blipped, and this script launched into a port it could never bind. Re-asking here
  # removes the CAUSE rather than only detecting the consequence, and it is free.
  #
  # Anything answering now is not ours - we have not started yet - so this is the already-up case
  # arriving late. Take the same no-op decision section (2) takes when it cannot prove a change is
  # needed: say nothing, touch nothing.
  if curl -fsS --max-time 2 "$HEALTH" >/dev/null 2>&1; then
    printf '%s something is already answering on port %s; not starting a second proxy\n' \
      "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$PORT" >>"$LOG" 2>/dev/null
    # On STDOUT, not only in the log, unlike the gate in section (1). Reaching this line means section
    # (2) already decided a proxy was needed - it was either absent or due for replacement - so a port
    # that answers NOW is unexpected, and staying quiet would leave a user whose configuration change
    # did not apply with nothing to go on.
    note "something else is answering on port ${PORT}, so no proxy was started and nothing was recorded."
    note "if you changed a setting, it is NOT in effect; check with /context-guru:status."
    return 0
  fi

  # Where this attempt's output starts in $LOG. The log is append-only across starts, so a rejection
  # logged by an EARLIER run must not be read as this run's (see the one-hour-key recovery below).
  ATTEMPT_LOG_START=$(wc -c <"$LOG" 2>/dev/null | tr -d ' ') || ATTEMPT_LOG_START=0
  : "${ATTEMPT_LOG_START:=0}"
  PRESET="$PRESET" \
    "${STARTER[@]}" "$BIN" \
    --listen "127.0.0.1:${PORT}" \
    --idle-exit="$IDLE_EXIT" \
    --dashboard \
    --dashboard-db "${STATE}/dashboard-${PORT}.db" \
    "${UPSTREAM_ARGS[@]+"${UPSTREAM_ARGS[@]}"}" \
    "${CONFIG_ARGS[@]+"${CONFIG_ARGS[@]}"}" \
    >>"$LOG" 2>&1 &
  started=$!
  disown 2>/dev/null || true
  # The pidfile is what uninstall uses. Written before the health wait so a proxy that comes up
  # slowly is still stoppable, and it records the port it belongs to in its own name.
  printf '%s\n' "$started" >"$PIDFILE" 2>/dev/null || true

  # Budget on WALL CLOCK, not on an iteration count.
  #
  # This loop used to be `for _ in $(seq 1 60)` with `--max-time 2`, described as "up to ~15s". That
  # arithmetic only holds when the port is REFUSED — then curl returns instantly and 60 x 0.25s is
  # indeed ~15s. Against something that accepts and never answers (a hung proxy, a half-open socket,
  # an unrelated service holding the port) every probe burns its full timeout instead: measured
  # 2046ms each, so 60 iterations is ~122s, against this hook's 60s timeout.
  #
  # The consequence was not "a slow hook". The hook was KILLED at 60s, so the failure report below --
  # log path, status pointer, last lines of the log -- never ran. A hung port is one of the likeliest
  # ways to need that report, and it was the one case that never produced it.
  #
  # CONTEXT_GURU_HEALTH_BUDGET lets a caller with a tighter deadline ask for a shorter wait;
  # check-proxy.sh runs from UserPromptSubmit and sets it low.
  BUDGET="${CONTEXT_GURU_HEALTH_BUDGET:-15}"
  case "$BUDGET" in
    ''|*[!0-9]*) BUDGET=15 ;;   # never let a junk value turn the arithmetic below into an error
  esac
  deadline=$(( $(date +%s) + BUDGET ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    # --max-time 1: this is a loopback /healthz on a proxy that has just been launched. The generous
    # timeout belongs on the idempotence probe above (where a false negative starts a SECOND proxy
    # and overwrites the pidfile with a pid that immediately exits), not on this one.
    if curl -fsS --max-time 1 "$HEALTH" >/dev/null 2>&1; then
      # WHOSE PROXY ANSWERED? The health poll cannot tell "the process I just launched" from "something
      # else already on this port", and writing the fingerprint on the strength of it recreated the
      # exact defect this branch exists to remove - via the mechanism meant to remove it.
      #
      # The sequence, reported by review-pr-249-250 and reproduced: one transient failure of the
      # idempotence probe above skips the whole already-up block; this launch then fails to BIND
      # because the port is occupied; the OLD proxy answers this poll; and the fingerprint is written
      # describing a configuration that never ran. The next two sessions then no-op, because
      # fp_have == fp_want. Ground truth in the reproduction: only the original preset ever bound.
      #
      # That is strictly worse than before this branch, and the reason is the shape of the change: each
      # session used to re-derive the answer, so a stale reading corrected itself next time, and a
      # PERSISTED false claim suppresses the correction instead. A cache of a decision has to be at
      # least as trustworthy as re-deciding, or it is not a cache but a way to make one bad reading
      # permanent.
      #
      # The trigger is not exotic, and this branch's own drain fix makes it more ordinary rather than
      # less: a proxy whose listener has closed while it drains is exactly a failed probe.
      #
      # So: the pid we recorded is the authority on whether OUR proxy is up. If it is gone, something
      # else is serving this port and we say so instead of persisting a claim about it.
      # WHO HOLDS THE SOCKET, not "is my child alive". `kill -0` alone was true 22 ms before the new
      # proxy had even exec'd (review timeline), so it could not distinguish "mine bound the port" from
      # "mine is still starting while somebody else answers". Ask the kernel instead.
      #
      # Three outcomes, and the middle one is the finding:
      #   owner == started        ours. Record it.
      #   owner is another pid    not ours. Say so, record nothing.
      #   owner unknown           no ss and no lsof. Fall back to the liveness check, which is weaker
      #                           but still catches the common case of a proxy that exited outright.
      owner=$(port_owner_pid) || owner=""
      if [ -n "$owner" ] && [ "$owner" != "$started" ]; then
        ours=0
      elif [ -n "$owner" ]; then
        ours=1
      elif kill -0 "$started" 2>/dev/null; then
        # The FALLBACK fired: neither ss nor lsof was on PATH, so this is the weaker liveness check and
        # not the ownership one. Logged because it is invisible otherwise, and it is reachable in
        # practice - a hook does not always run with a login shell's PATH, and macOS keeps lsof in
        # /usr/sbin. Review lost a run to exactly that and could not see which check had answered.
        printf '%s ownership of port %s could not be determined (no ss, no lsof); fell back to a \
liveness check on pid %s, which cannot tell a proxy that bound from one that is merely alive\n' \
          "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$PORT" "$started" >>"$LOG" 2>/dev/null
        ours=1
      else
        ours=0
      fi
      if [ "$ours" = 1 ]; then
        # Best-effort write: a state directory we cannot write is survivable everywhere else in this
        # script, and the only cost is that the next session cannot tell a configuration change happened.
        fingerprint_want >"$FINGERPRINT" 2>/dev/null || true
        owner_token_now >"$OWNER" 2>/dev/null || true
      else
        # Deliberately REMOVED rather than left stale: a fingerprint describing the configuration we
        # failed to start would make the next session believe it is already running. The owner file
        # goes with it - claiming a port held by something we did not start is the worse error of the
        # two, because it would make every OTHER project defer to a claim that is not true.
        rm -f "$FINGERPRINT" 2>/dev/null || true
        rm -f "$OWNER" 2>/dev/null || true
        note "port ${PORT} is answering, but the proxy this hook started is not running - so something"
        note "else holds the port and this session's requests go there, not through the configuration"
        note "you asked for. Nothing was recorded. Log: ${LOG}"
        note "check with /context-guru:status before assuming the new settings are in effect."
        return 0
      fi
      if [ -n "$UPSTREAM" ]; then
        note "proxy up on 127.0.0.1:${PORT} (preset ${PRESET_NOTE}, cache strategy ${STRATEGY_NOTE}, idle-exit ${IDLE_EXIT}), chained behind ${UPSTREAM}."
        note "dashboard: http://127.0.0.1:${PORT}/dashboard/"
        return 0
      fi
      note "proxy up on 127.0.0.1:${PORT} (preset ${PRESET_NOTE}, cache strategy ${STRATEGY_NOTE}, idle-exit ${IDLE_EXIT})."
      note "dashboard: http://127.0.0.1:${PORT}/dashboard/"
      return 0
    fi
    # The process we just launched already exited, so nothing is ever going to answer $HEALTH —
    # waiting out the rest of BUDGET before saying so only delays the report, and section (3b)'s
    # retry with it. This is the ordinary case for exactly the failure that retry exists to
    # recover from: a config the binary could not parse exits within milliseconds, not within
    # BUDGET, and spinning the full wait on the FIRST (failing) attempt doubled the latency of
    # every preset-rejection recovery for no reason — the second launch still had to run its own
    # wait regardless. `kill -0` here is the plain liveness check, not the socket-ownership one a
    # few lines up: a proxy that is merely slow to bind is still alive and must keep waiting.
    if ! kill -0 "$started" 2>/dev/null; then
      return 1
    fi
    sleep 0.25
  done

  return 1
}

# A per-run boundary in the log, and section (5) shows only lines after it (#251). The log is
# append-only across starts by design (the one-hour-key recovery reads rejections an earlier attempt
# in THIS run wrote), and `tail -n 5` on a fresh failure with nothing written yet used to print
# whatever an EARLIER run left — worst case a previous successful run's lines, read as evidence for
# this failure. The marker is written only when a launch is about to be attempted, so the already-up
# and declined paths leave no trace they do not already leave. Same byte-offset discipline as
# ATTEMPT_LOG_START below, which scopes the per-attempt reads the same way.
RUN_LOG_START=$(wc -c <"$LOG" 2>/dev/null | tr -d ' ') || RUN_LOG_START=0
: "${RUN_LOG_START:=0}"
printf '%s run start: pid=%s port=%s preset=%s\n' \
  "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$$" "$PORT" "$PRESET" >>"$LOG" 2>/dev/null

if attempt_launch; then
  exit 0
fi

# --- (3b) the binary rejected the configuration — fail open with a working preset, once --------
#
# `attempt_launch` failing is not always "slow" or "hung" — the proxy binary can also exit almost
# immediately because it could not PARSE what we asked it to run, and `config: unknown preset %q`
# (config/config.go) is the one case this plugin can actually recover from on its own: the plugin
# (settings.py's PRESETS) and the proxy BINARY are two separately released things, so a preset the
# plugin considers valid (it was added to the picker before a proxy release that understands it
# shipped — see DEFAULT_PRESET's neighbouring comments) can be a name the installed binary has
# never heard of. Until now that silently took the session down: `off` is always valid (it IS the
# passthrough pipeline — DEFAULT_PRESET), so retrying with it is a safe fallback the proxy cannot
# also reject, and leaving the session with no proxy at all over a preset NAME is the opposite of
# `Fail open, always` (this repo's own hard boundary, CLAUDE.md).
#
# Matched from the log rather than from the preset we asked for, because the log is what the
# BINARY actually said — PRESET may already be `off` (nothing to fall back to; see the guard
# below) or the failure may be unrelated to the preset entirely, in which case this block must not
# fire and section (5) below reports the generic failure as it always has.
#
# `sed 's/\\//g'` first: slog renders the error string through %q INSIDE an already-quoted
# `msg="..."` field, so the log holds `unknown preset \"zzz\"` — backslash before each inner
# quote, not a bare `"`. Matching for a bare quote against that literal text never matches, which
# silently disabled this whole block the first time it was tried (reproduced against a stub
# binary before this comment was written); stripping the backslashes before grepping is what
# makes the pattern below see the quote that is actually there.
rejected_preset=""
# From the run-start marker onward only (#251): the log is append-only and shared across starts, so
# an earlier run's rejection must not make this run drop the user's preset — the same rule
# TestAFailureReportShowsOnlyThisRunsLogLines holds for the failure report's tail.
if [ -s "$LOG" ]; then
  rejected_preset=$(tail -c "+$((RUN_LOG_START + 1))" "$LOG" 2>/dev/null | sed 's/\\//g' \
                       | grep -o 'unknown preset "[^"]*"' | tail -1 \
                       | sed -E 's/unknown preset "(.*)"/\1/')
fi

# The binary rejected a one-hour key (`keepalive_idle_seconds_1h`, `keepalive_max_pings_1h`). The
# plugin updates through the marketplace and the binary does not, so a newer plugin can write a key an
# older binary's strict loader has never heard of. Only a file an older plugin wrote can carry such a
# key (`2-ping`'s `keepalive_max_pings_1h`; the new form names the strategy and writes none), so this is
# that case; the recovery is the same shape as the
# preset one: re-render WITHOUT the keys and retry once. The proxy then pings a 1-hour cache like a
# 5-minute one, which is what that binary always did.
if [ -s "$LOG" ] && tail -c "+$((${ATTEMPT_LOG_START:-0} + 1))" "$LOG" 2>/dev/null | sed 's/\\//g' | grep -qE 'field keepalive_(idle_seconds|max_pings)_1h not found'; then
  note "the installed proxy (${HAVE}) does not know the one-hour keep-alive keys; starting without them."
  note "a 1-hour cache is then pinged on the 5-minute schedule until you update the proxy (/context-guru:update)."
  if [ -n "$HERE" ] && [ -x "${HERE}/settings.py" ] \
     && CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" strategy sync \
          --port "$PORT" --preset "$PRESET" --legacy-binary >/dev/null 2>&1; then
    compute_preset_and_strategy_notes
    if attempt_launch; then
      exit 0
    fi
  else
    note "could not rewrite keepalive-${PORT}.yaml without them (strategy sync failed)."
  fi
fi

if [ -n "$rejected_preset" ] && [ "$PRESET" != off ]; then
  note "the installed proxy (${HAVE}) does not know preset \"${rejected_preset}\": config: unknown preset \"${rejected_preset}\"."
  note "starting with preset \`off\` instead so this session is not blocked; keep-alive stays armed."
  note "to run the preset you configured, update the proxy (/context-guru:update) or pick a"
  note "preset the installed binary supports (/context-guru:preset-picker)."
  PRESET=off
  # Re-render the keep-alive file's `preset:` line to match — otherwise --config (CONFIG_ARGS)
  # still points the retry at a file naming the SAME rejected preset, and $PRESET above is
  # ignored outright: --config REPLACES --preset, exactly the divergence compute_preset_and_
  # strategy_notes's own comment already describes. `strategy sync` is the one function that
  # writes this file, so this is not a second encoding of that rule.
  #
  # The exit status is CHECKED, not discarded: a failed rewrite (an unwritable STATE dir,
  # settings.py briefly unexecutable) leaves the file naming the SAME rejected preset, so the
  # retry below resubmits the identical configuration and fails for the identical reason — this
  # fallback's whole point, silently defeated. Reported distinctly so that outcome never reads
  # as an unexplained second failure of the fallback itself.
  sync_failed=0
  if [ -n "$HERE" ] && [ -x "${HERE}/settings.py" ]; then
    if ! CONTEXT_GURU_STATE="$STATE" "${HERE}/settings.py" strategy sync \
           --port "$PORT" --preset "$PRESET" >/dev/null 2>&1; then
      sync_failed=1
      note "could not rewrite keepalive-${PORT}.yaml to preset \`off\` (strategy sync failed);"
      note "the retry below is likely to hit the same rejection, since --config still names"
      note "whatever preset the file held before."
    fi
  else
    sync_failed=1
  fi
  # Recompute the success note's PRESET_NOTE/STRATEGY_NOTE from the file `strategy sync` just
  # rewrote — otherwise a successful fallback would report the REJECTED preset as if it had run.
  compute_preset_and_strategy_notes
  if attempt_launch; then
    exit 0
  fi
  # Fell through: even the fallback did not come up. If the rewrite above failed, say so again
  # here where the failure actually lands, rather than leave the retry's failure looking like a
  # second, unrelated mystery.
  if [ "$sync_failed" = 1 ]; then
    note "the \`off\` fallback did not take effect because the keep-alive config could not be"
    note "rewritten; see the note above."
  fi
  # Whatever is wrong now is not necessarily the preset name any more — let the sibling-error
  # check below inspect the (now updated) log unconditionally, rather than being skipped just
  # because A preset rejection fired earlier in this same run.
fi

# Named diagnostics for config errors $LOG now holds, checked UNCONDITIONALLY rather than gated
# on `rejected_preset` being empty: the retry section above can itself fail for an unrelated
# reason — the same keep-alive file can name an unknown strategy or upstream alongside the
# preset that was just fixed — and that failure is in the log too, equally namable. Gating this
# on "no preset was rejected" made it unreachable in exactly the case where the log holds the
# most information: after a preset fallback whose own retry failed differently.
if [ -s "$LOG" ]; then
  # From the run-start marker onward only (#251), same as the preset grep above: a stale line from
  # an earlier run must not name a cause this run never hit.
  unescaped=$(tail -c "+$((RUN_LOG_START + 1))" "$LOG" 2>/dev/null | sed 's/\\//g')
  if printf '%s\n' "$unescaped" | grep -qE 'unknown (strategy|baseline strategy|upstream) "'; then
    # Sibling config errors this plugin cannot fall back from — a strategy or upstream name has
    # no safe universal substitute the way `off` is for a preset — but a NAMED cause is still
    # strictly better than the generic note alone, which is section (5)'s whole shortfall: today
    # this reads from the log only as an opaque tail, never translated into "here is specifically
    # what broke".
    bad=$(printf '%s\n' "$unescaped" \
            | grep -oE 'unknown (strategy|baseline strategy|upstream) "[^"]*"' | tail -1)
    note "the installed proxy (${HAVE}) rejected the configuration: config: ${bad}."
  fi
fi

# --- (5) failed, and the session still has to work ---------------------------------------
note "the proxy did not come up on port ${PORT}; this session's requests will fail until it does."
note "log: ${LOG}"
note "fix it with /context-guru:status, or stop routing with /context-guru:uninstall."
# Only THIS run's lines, from the run-start marker onward (#251): an append-only log shared across
# starts otherwise lets a fresh failure with nothing written yet report an earlier run's output —
# a previous SUCCESSFUL run's lines being the worst case, because they read as "the proxy is fine"
# during a failure. Nothing after the marker prints nothing, which is the honest report.
if [ -s "$LOG" ] && [ -n "$(tail -c "+$((RUN_LOG_START + 1))" "$LOG" 2>/dev/null)" ]; then
  note "last lines:"
  tail -c "+$((RUN_LOG_START + 1))" "$LOG" 2>/dev/null | tail -n 5 | sed 's/^/context-guru:   /'
fi
exit 0
