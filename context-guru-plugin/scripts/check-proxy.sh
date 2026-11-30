#!/usr/bin/env bash
# UserPromptSubmit hook: if this project is routed and the proxy is NOT answering, say so before
# the request goes out.
#
# This exists because of the worst failure mode in the whole plugin: with routing configured and no
# proxy listening, a prompt produces **nothing at all**. No error on stdout, no error on stderr,
# no timeout the user can interpret — the session simply hangs. That is the state after any crash,
# any reboot, and after every `--idle-exit`.
#
# `/context-guru:status` diagnoses it correctly and cannot be reached: invoking a skill needs Claude
# to respond, which needs an API call, which is the broken thing. A hook is the only thing left
# that runs without a model turn, and UserPromptSubmit is the last moment before the request.
#
# Every exit is 0 and this never blocks a prompt. It is a note, not a gate: the user may be about to
# ask something that does not need the API, and a hook that refuses prompts would be a worse
# failure than the one it reports.
set -uo pipefail

HERE="$(unset CDPATH; \cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)" || HERE=""

# THE PORT COMES FROM WHAT ACTUALLY ROUTES THIS DIRECTORY, resolved by `settings.py port routed` —
# the one implementation of that rule, shared with start-proxy.sh, the status line and insights.py.
# See resolve_routed_port in settings.py for the whole story; the part that matters here is that the
# old `${CLAUDE_PLUGIN_OPTION_PORT:-8787}` made this hook go silent on a correct install. 8787 is not
# a default any more (ports are per project, from PORT_SCAN_START upwards, so 8787 is whichever
# project installed first), so in any project on another port the gate below did not match and this
# hook exited without a word — leaving the user with the hang it exists to explain.
#
# Shape-tested first so the common case costs nothing: this plugin installs at user scope, so this
# runs on EVERY prompt in EVERY project, and a URL naming no loopback port cannot be ours whatever
# the state files say. Shape only ever skips; adopting a port needs the provenance record, which is
# the delegate's job — another local proxy on 127.0.0.1:4000/anthropic is not us.
PORT=""
# FAST PATH, and the same rule the delegate applies, not a looser one: when the hook runner set
# CLAUDE_PLUGIN_OPTION_PORT and the routing URL names THAT port, the two agree, which is provenance
# step 2 in resolve_routed_port — the option is configuration we wrote, and it matches what the
# environment routes. Nothing python3 could add would change the answer, so it is not asked.
#
# This is a hook: it runs on every prompt in every project on the machine. Measured, the delegate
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
  *) exit 0 ;;
esac
# Honoured when the delegate could not answer (no python3, a broken install) but the hook runner did
# set the option: a hook that can name a port should use it rather than say nothing.
[ -n "$PORT" ] || PORT="${CLAUDE_PLUGIN_OPTION_PORT:-}"
[ -n "$PORT" ] || exit 0

# The gate the delegate's answer already satisfies, kept because the option-variable fallback above
# does not: an unrouted project must never hear from this hook. The trailing "/" makes this an exact
# port match rather than a prefix one -- see the same gate in start-proxy.sh. PORT=8787 must not
# match a URL on 87871.
case "${ANTHROPIC_BASE_URL:-}" in
  *"127.0.0.1:${PORT}/"* | *"localhost:${PORT}/"* | *"[::1]:${PORT}/"*) ;;
  *) exit 0 ;;
esac

if curl -fsS --max-time 2 "http://127.0.0.1:${PORT}/healthz" >/dev/null 2>&1; then
  exit 0
fi

# Try to start it first — the common case is an idle-exit between prompts, and recovering silently
# is better than reporting a problem the user then has to act on.
#
# THE WHOLE PATH MUST FIT IN THIS HOOK'S TIMEOUT, which is the thing that was wrong here: with
# start-proxy.sh's default 15s health wait, this script measured 19s against a 10s timeout. So the
# hook was killed before reaching the note below and the user saw NOTHING — the identical symptom
# this hook exists to replace with an explanation.
#
# Two changes, because either alone leaves a hole:
#   * ask start-proxy.sh for a 5s wait (it honours CONTEXT_GURU_HEALTH_BUDGET). A proxy that has
#     not answered in 5s is not going to answer inside a prompt's patience anyway, and the note
#     below is a better outcome than a longer silence.
#   * hooks.json allows 30s, so even the slow shapes — a port that accepts and stalls costs a full
#     --max-time on each of the three probes here — finish with room to spare.
#
# The note is deliberately still LAST rather than printed up front. Printing first would guarantee
# the user sees it, but this path's common case is a silent successful recovery, and a scary note
# on every idle-exit recovery is noise on a path that is working. The budget is what makes the
# ordering safe; measured end to end at ~6s for the dead-proxy path, and there is a test that
# reads the timeout out of hooks.json so the two cannot drift apart again.
if [ -x "${CLAUDE_PLUGIN_ROOT:-}/scripts/start-proxy.sh" ]; then
  # --no-update-check: this call's stdout is discarded below, so a release notice printed here
  # would be destroyed while still marking itself delivered — the user would never see it, on
  # ANY session, ever. The real SessionStart hook has no such flag and gets the notice instead.
  CONTEXT_GURU_HEALTH_BUDGET="${CONTEXT_GURU_HEALTH_BUDGET:-5}" \
    "${CLAUDE_PLUGIN_ROOT}/scripts/start-proxy.sh" --no-update-check >/dev/null 2>&1 || true
  if curl -fsS --max-time 2 "http://127.0.0.1:${PORT}/healthz" >/dev/null 2>&1; then
    exit 0
  fi
fi

# Where start-proxy.sh puts the log (#251): the state directory, not TMPDIR. Derived here rather
# than asked of start-proxy.sh because this prints a recovery path for a human, typically when the
# proxy is DOWN and there is nothing to query. The mkdir fallback to TMPDIR is copied from the
# starter's own derivation, byte for byte: without it the two scripts disagree about where the log
# is exactly when the state directory cannot be made, and this one prints a path that does not
# exist.
LOG_DIR="${CONTEXT_GURU_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/context-guru}"
mkdir -p "$LOG_DIR" 2>/dev/null || LOG_DIR="${TMPDIR:-/tmp}"
LOG="${LOG_DIR}/proxy-${PORT}.log"
STARTER="${CLAUDE_PLUGIN_ROOT:-}/scripts/start-proxy.sh"

# The recovery command DELEGATES to start-proxy.sh instead of restating its command line.
#
# It used to print a hand-rolled `context-guru-proxy --listen … --preset …`, and that duplicate had
# drifted from the real launch path in four ways at once. It named CLAUDE_PLUGIN_OPTION_PRESET, which
# --config replaces anyway; and it omitted --config, --anthropic-upstream and --idle-exit. Pasting it
# therefore turned keep-alive OFF for somebody who had explicitly enabled it and was paying for the
# pings, bypassed a configured gateway (which on a platform whose gateway rewrites model names makes
# every request fail), and left a proxy that never idle-exits holding the port. Every one of those was
# silent, at the moment the user is already troubleshooting.
#
# A repaired flag list would drift again the next time start-proxy.sh gains one — which is exactly how
# those four were each missed in turn. Delegation cannot.
#
# Everything is passed as FLAGS, never as an env prefix. start-proxy.sh's own gate comment records what
# an env prefix costs a human: a pasted invocation split across two lines, the assignments became a
# no-op statement, the script ran unrouted and exited without a word. That is why --preset and
# --idle-exit gained argument forms alongside --port and --upstream.
#
# --unrouted is required, not optional: settings `env` values reach hook processes, not interactive
# shells, so ANTHROPIC_BASE_URL is absent in the user's terminal and start-proxy.sh's gate would
# otherwise decline and do nothing. The port and preset must be passed for the same reason — the
# CLAUDE_PLUGIN_OPTION_* values this hook can see are invisible there, so a bare invocation would
# start on 8787 with the default preset.
# No option set: the printed command passes no --preset, and start-proxy.sh then keeps the preset the
# keep-alive file records (`off` only when there is no file, matching DEFAULT_PRESET in settings.py).
PRESET="${CLAUDE_PLUGIN_OPTION_PRESET:-}"
PRESET_FLAG=""
[ -n "$PRESET" ] && PRESET_FLAG=" --preset '${PRESET}'"
IDLE_EXIT="${CLAUDE_PLUGIN_OPTION_IDLE_EXIT:-24h}"
UPSTREAM="${CLAUDE_PLUGIN_OPTION_UPSTREAM:-${ANTHROPIC_UPSTREAM:-}}"
if [ -x "$STARTER" ]; then
  # Every interpolated value is SINGLE-quoted in the printed text, because this string is not run here
  # — it is pasted into a human's shell, where it is re-parsed. An upstream is the realistic case:
  # `http://gw.example:4000/v1?tenant=acme&mode=chain` unquoted makes the `&` background the command at
  # that point, so the paste exits 0, starts a proxy, and chains it to a TRUNCATED upstream
  # (…?tenant=acme) with nothing said. A space truncates the same way, and `;` would run the remainder.
  #
  # Single quotes rather than double: double quotes still expand `$` and backticks in the user's shell,
  # so a value containing either would be silently rewritten at paste time. Single quotes suppress all
  # of it, and none of these values can legitimately contain an apostrophe.
  RECOVER="\"${STARTER}\" --unrouted --port '${PORT}'${PRESET_FLAG} --idle-exit '${IDLE_EXIT}'"
  if [ -n "$UPSTREAM" ]; then
    RECOVER="${RECOVER} --upstream '${UPSTREAM}'"
  fi
  HOW="To fix it now, in a terminal. This is the same script the hook runs, so it picks up your
keep-alive config, the dashboard flags and the pidfile uninstall looks for, without you restating any
of them:
  ${RECOVER}
Log from the last attempt: ${LOG}"
else
  # No starter to point at means the install is broken in a way the user has to fix anyway. Say that,
  # rather than falling back to a hand-written command line — reintroducing the duplicate here would
  # reintroduce the drift, in the one situation where nothing can be verified.
  HOW="This plugin's start-proxy.sh is not where this hook expects it:
  ${STARTER}
so there is no command to hand you that would be safe to run — writing one out would mean restating
the proxy's flags, and a stale copy of that list is what made this note wrong before. Reinstall with
/context-guru:install from a session that still works.
Log from the last attempt: ${LOG}"
fi

# The escape hatch, named here because THIS is the moment it is for: the proxy is down, the next
# request hangs, and the advice this note used to end on was "edit the JSON by hand, or run a skill
# from a session that still works" — the second of which is unavailable to a user whose sessions are
# all routed through the same dead port. Only named when it is actually on disk; pointing at a path
# that is not there would be worse than saying nothing.
HATCH="${CONTEXT_GURU_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/context-guru}/context-guru-reset"
if [ -x "$HATCH" ]; then
  ESCAPE="To stop routing entirely and get working immediately, run this in a terminal — it needs no
working Claude session, restores every settings file this plugin edited from a copy taken before the
first edit, and prints what it changed:

  ${HATCH}

Add --dry-run first if you would rather see the plan than take it."
else
  ESCAPE="To stop routing entirely and get working immediately, remove env.ANTHROPIC_BASE_URL from
.claude/settings.local.json (or run /context-guru:uninstall from a session that still works)."
fi

cat <<EOF
context-guru: this project is routed through http://127.0.0.1:${PORT}/anthropic, and nothing is
answering there. **Your request will hang with no error message** — that is what a dead proxy looks
like from inside Claude Code, and it is why this note exists rather than a skill.

${HOW}

${ESCAPE}
EOF
exit 0
