#!/usr/bin/env python3
"""Add or remove settings keys for the context-guru plugin: env.ANTHROPIC_BASE_URL (routing) and,
optionally, the top-level statusLine key.

This is the deterministic half of the install. The skill decides WHICH file and what to do
about a conflict; this script does the edit and refuses to guess.

Why a script rather than `jq` in the skill's prompt: the target file is the user's real
`settings.json`, holding their theme, model, permission rules, statusline and possibly their
own base URL. Every operation here is therefore conservative to the point of being boring:

* the file is read, parsed, and written back whole — never patched textually;
* a timestamped backup is written BEFORE the file is touched, and its path is reported;
* an existing ANTHROPIC_BASE_URL that is not ours is a CONFLICT and exits non-zero, because
  overwriting somebody's gateway or benchmark endpoint is not a thing to do quietly;
* anything unparseable is refused rather than replaced with a fresh file, which would throw
  away settings the user cannot get back.

Output is one `key=value` line per fact on stdout, so the skill can act on the result without
re-reading the file or parsing prose.

Usage:
  settings.py add           --file PATH --url URL [--force] [--upstream URL] [--bin PATH] [--statusline CMD]
  settings.py add           --file PATH --statusline CMD [--force]   # statusline only, no routing change
  settings.py remove        --file PATH [--url URL] [--user-scope]
  settings.py enable-plugin --file PATH [--plugin ID] [--user-scope] [--no-backup]
  settings.py show         --file PATH
  settings.py resolve-scope                                          # where THIS project's routing lives
"""

from __future__ import annotations

import argparse
import datetime as _dt
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import time

KEY = "ANTHROPIC_BASE_URL"
# The second key, written only when the proxy has to chain behind an existing gateway. It lives in
# the same env block because that block is what the SessionStart hook inherits — see cmd_add.
UPSTREAM_KEY = "ANTHROPIC_UPSTREAM"
# The absolute path to the proxy, for machines where its directory is not on PATH — the hook
# resolves the binary by name, so on those machines this is what makes auto-start work at all.
BIN_KEY = "CONTEXT_GURU_BIN"

# The keys this script owns. `other_env_keys` counts what the USER has in the env block, so it must
# exclude all three of ours — it excluded only the base URL, so a chained install reported 3 "other"
# keys where the user owned 1, and /context-guru:status repeated the wrong number back to them.
OURS = (KEY, UPSTREAM_KEY, BIN_KEY)

# The header that opts a session in to MANUAL pings (the Ping button) when keep-alive is
# off: the proxy holds that session's cache request for a manual ping only: at most 300 s on a 5-minute cache, at most 59 min on a 1-hour cache. It rides in
# ANTHROPIC_CUSTOM_HEADERS, which Claude Code reads as `Name: Value` lines separated by NEWLINES (verified on
# 2.1.307: a comma-joined value arrives as one corrupted header). The user's own headers, a hosted install's
# `x-context-guru-token` included, share that variable, so the line is appended and removed, never overwritten.
HEADERS_KEY = "ANTHROPIC_CUSTOM_HEADERS"
PING_HEADER = "x-context-guru-ping: 1"
PING_HEADER_META = "installed_ping_header"   # the line we added; absent when it was already there or is not ours to remove
PING_OPT_OUT_META = "ping_header_opt_out"    # true when the install was made with --no-ping-header: SessionStart must not heal it


def _ping_line(line: str) -> bool:
    return line.strip().lower().startswith("x-context-guru-ping")


def with_ping_header(value: object) -> tuple[str, bool]:
    """(the headers with our line in, whether WE added it). An existing x-context-guru-ping line, whatever its
    value, is the user's to keep: nothing is added or changed, and the second item is False."""
    text = value if isinstance(value, str) else ""
    lines = [ln for ln in text.replace("\r", "").split("\n") if ln.strip()]
    if any(_ping_line(ln) for ln in lines):
        return text, False
    return "\n".join([*lines, PING_HEADER]), True


def without_ping_header(value: object) -> str:
    """The headers with the line we added taken out and every other line kept. "" when nothing else is left."""
    text = value if isinstance(value, str) else ""
    return "\n".join(ln for ln in text.replace("\r", "").split("\n") if ln.strip() and ln.strip() != PING_HEADER)

# statusLine is a TOP-LEVEL settings key — a sibling of `env`, not a member of it — so it needs its
# own record rather than fitting into OURS/env above. --statusline is optional on `add`: most
# installs never pass it, and every add/remove call that omits it must behave exactly as it did
# before this key existed.
STATUSLINE_KEY = "statusLine"
STATUSLINE_META = "installed_statusline"      # the command string we wrote, so a later run
                                               # recognises its own work even if it is about to
                                               # write a DIFFERENT command (the plugin moved).
STATUSLINE_PREV_META = "previous_statusline"  # what we replaced, so uninstall can hand it back.
STATUSLINE_ASKED_META = "statusline_asked"     # true when the user asked for the line by name (0.6.1+); the
                                               # SessionStart migration then leaves it, see retire_statusline.

# enabledPlugins is the THIRD surface, and the one that decides whether this plugin's commands, skills
# and hooks exist in a session at all (#318). `/plugin` writes it, into whichever scope the user
# picked — in practice the one project they were standing in. A machine-wide install run from there
# routed every project and left enablement where it was, so `/context-guru:*` was missing everywhere
# else while the status line (a plain command path, no enablement needed) kept rendering. Written only
# by a machine-wide install, only where the key is ABSENT, and recorded so uninstall takes back
# exactly what we added — the same shape as STATUSLINE_META above.
ENABLED_KEY = "enabledPlugins"
ENABLED_META = "installed_enabled_plugin"     # the plugin id we set to true; absent when we did not
PLUGIN_ID = "context-guru@context-guru"

# Where this script records what it did, so a later run can tell its own work from the user's.
META = "$context-guru"


def user_env_keys(env: dict) -> int:
    """How many env keys are the USER's: not ours, and not ANTHROPIC_CUSTOM_HEADERS when our line is all it holds."""
    return len([k for k in env if k not in OURS and not (k == HEADERS_KEY and without_ping_header(env[k]) == "")])


def add_ping_header(env: dict, meta: dict) -> bool:
    """Put our line into env's ANTHROPIC_CUSTOM_HEADERS and record that we did. True when it changed."""
    new, added = with_ping_header(env.get(HEADERS_KEY))
    if not added:
        return False
    env[HEADERS_KEY] = new
    meta[PING_HEADER_META] = PING_HEADER
    return True


def record_ping_choice(env: dict, meta: dict, ping_on: bool) -> bool:
    """Remember an install made with --no-ping-header, so the SessionStart self-heal leaves it alone.
    An opt-out also takes back the line WE added earlier (an install or a heal): the opt-out text promises
    that a re-run with --no-ping-header stops the header. True when a line was removed."""
    if ping_on:
        meta.pop(PING_OPT_OUT_META, None)
        return False
    meta[PING_OPT_OUT_META] = True
    removed = remove_ping_header(env, meta)
    meta.pop(PING_HEADER_META, None)
    return removed


def remove_ping_header(env: dict, meta: object) -> bool:
    """Take back the line WE added (and only that one); the user's other headers stay. True when it changed."""
    if not isinstance(meta, dict) or meta.get(PING_HEADER_META) != PING_HEADER or HEADERS_KEY not in env:
        return False
    rest = without_ping_header(env[HEADERS_KEY])
    if rest:
        env[HEADERS_KEY] = rest
    else:
        del env[HEADERS_KEY]
    return True


def is_ours(data: dict, url: str) -> bool:
    """Did WE write this base URL? Answered from a record, never from the URL's shape.

    The tempting version of this is a regex over loopback `/anthropic` URLs, and it is wrong in a
    way a test caught: another local API proxy answers on `http://127.0.0.1:4000/anthropic`, so "any local
    /anthropic URL is ours" would make uninstall delete somebody else's routing. Two local proxies
    are indistinguishable by URL — so instead `add` records the URL it wrote, and this reads it.

    A file with no record predates that (or was hand-edited), and then only an exact match against
    the URL the caller passed counts. Fail toward leaving the user's configuration alone.
    """
    meta = data.get(META)
    if isinstance(meta, dict) and meta.get("installed_base_url"):
        return url == meta["installed_base_url"]
    return False


# Re-run the status line this often (seconds), on top of Claude Code's own event-driven redraws,
# so the cache countdown keeps draining while nothing is happening. Claude Code 2.1.296 honours
# `refreshInterval` (minimum 1); an older one ignores the key and only redraws on events.
STATUSLINE_REFRESH_SECONDS = 1


def _statusline_value(command: str) -> dict:
    return {"type": "command", "command": command, "refreshInterval": STATUSLINE_REFRESH_SECONDS}


def is_ours_statusline(data: dict, current: object) -> bool:
    """Did WE write the CURRENT statusLine value? Same shape as is_ours() above and for the same
    reason: answered from a record of what we wrote, never from guessing at the value's shape —
    a hand-written statusLine that happens to run a script named similarly to ours is still the
    user's, and uninstall must not take it.
    """
    meta = data.get(META)
    if isinstance(meta, dict) and meta.get(STATUSLINE_META):
        # Ours whatever refreshInterval says: older installs wrote none, and a user may tune it.
        return (isinstance(current, dict) and current.get("type") == "command"
                and current.get("command") == meta[STATUSLINE_META]
                and set(current) <= {"type", "command", "refreshInterval"})
    return False


def apply_statusline(data: dict, command: str) -> None:
    """Write our statusLine into `data`, in place. A no-op if `command` is empty (the flag was not
    passed on this call) or the file already holds exactly what we would write. Records what it
    replaced, but only when that value was not already ours (a re-run that only changes the
    command path must not overwrite the ORIGINAL previous_statusline with our own prior value).
    """
    if not command:
        return
    desired = _statusline_value(command)
    current = data.get(STATUSLINE_KEY)
    if is_ours_statusline(data, current) and isinstance(current, dict) and "refreshInterval" in current:
        desired["refreshInterval"] = current["refreshInterval"]  # keep a value the user tuned
    if current == desired:
        if is_ours_statusline(data, current):
            data.setdefault(META, {})[STATUSLINE_ASKED_META] = True  # asked again for the same line: keep it
        return
    meta = data.setdefault(META, {})
    if current is not None and not is_ours_statusline(data, current):
        meta[STATUSLINE_PREV_META] = current
    data[STATUSLINE_KEY] = desired
    meta[STATUSLINE_META] = command
    # Since 0.6.1 nothing writes the line unless the user asked for it (the install's default is off), so a line
    # written now is wanted: the SessionStart migration (retire_statusline) must leave it.
    meta[STATUSLINE_ASKED_META] = True


# The path of a plugin's statusline.py inside Claude Code's plugin cache: `.../plugins/cache/
# <marketplace>/<plugin>/<version>/scripts/statusline.py`, inside the double quotes install.sh wraps
# around it. Anything else (a dev checkout, a hand-written path) does not match and is left alone.
_CACHED_STATUSLINE = re.compile(
    r'"(?P<path>[^"]*/plugins/cache/(?P<market>[^/"]+)/(?P<plugin>[^/"]+)/(?P<version>[^/"]+)/scripts/statusline\.py)"')


def _version_tuple(text: str) -> tuple | None:
    """`0.5.1` -> (0, 5, 1). None for anything that is not dotted digits: a version we cannot order
    is a version we do not move a status line away from."""
    parts = text.split(".")
    if not parts or not all(p.isdigit() for p in parts):
        return None
    return tuple(int(p) for p in parts)


def repoint_statusline(data: dict, running: str) -> bool:
    """Move OUR statusLine to the running plugin's `statusline.py`, in place. True if it changed.

    install.sh writes the absolute, versioned path of the plugin that ran the install (a settings
    file cannot use ${CLAUDE_PLUGIN_ROOT}), and the old version stays in the cache, so after a
    plugin update the old path keeps working and nothing ever reports that it is stale (#551).

    Moves only when ALL of these hold; anything else returns False and changes nothing:
      * the current value is ours by record (is_ours_statusline), never by the look of the path;
      * it names a cached `statusline.py` of the SAME plugin (marketplace and name) as the running one;
      * that version is strictly OLDER than the running one, so an older session (or a second
        Claude Code install) never drags a newer status line back.
    Only the path inside the command changes: flags and `refreshInterval` stay as they were.
    """
    current = data.get(STATUSLINE_KEY)
    if not is_ours_statusline(data, current):
        return False
    new = _CACHED_STATUSLINE.fullmatch('"' + running + '"')
    old = _CACHED_STATUSLINE.search(current["command"])
    if not new or not old or (old.group("market"), old.group("plugin")) != (new.group("market"), new.group("plugin")) or old.group("path") == running:
        return False
    old_v, new_v = _version_tuple(old.group("version")), _version_tuple(new.group("version"))
    if old_v is None or new_v is None or not old_v < new_v:
        return False
    command = current["command"].replace('"' + old.group("path") + '"', '"' + running + '"')
    current["command"] = command
    data[META][STATUSLINE_META] = command
    return True


def mark_statusline_asked(data: dict) -> bool:
    """Record that OUR current statusLine was asked for by name, in place. True if it changed.

    A line installed before 0.6.1 carries no record, so the SessionStart migration (retire_statusline) would remove it.
    A call that asks for the same line again changes nothing else, and must still record that the line is wanted."""
    meta = data.get(META)
    if not isinstance(meta, dict) or meta.get(STATUSLINE_ASKED_META) is True \
            or not is_ours_statusline(data, data.get(STATUSLINE_KEY)):
        return False
    meta[STATUSLINE_ASKED_META] = True
    return True


# The one command the 0.4.x to 0.6.0 install wrote by default (install.sh: `python3 "<scripts>/statusline.py"`).
_DEFAULT_STATUSLINE = re.compile(r'python3 "[^"]*/scripts/statusline\.py"')


def retire_statusline(data: dict) -> bool:
    """Remove OUR statusLine that an install wrote by default (0.4.x to 0.6.0), in place. True if it changed.

    The mod's band draws what the line drew since 0.6.1, so the default line is retired once. Before 0.6.1 nothing
    recorded whether the user asked for a line, so only the exact DEFAULT form is retired: the bare command install.sh
    wrote, no flags, refreshInterval 1. A line with flags (a layout the user picked) or a tuned interval was chosen:
    it is kept, and marked asked so it is never looked at again. Never a line asked for since 0.6.1
    (STATUSLINE_ASKED_META), and never one that is not ours by record. A line we replaced comes back, as `off` does."""
    meta = data.get(META)
    if isinstance(meta, dict) and meta.get(STATUSLINE_ASKED_META) is True:
        return False
    current = data.get(STATUSLINE_KEY)
    if not is_ours_statusline(data, current):
        return False
    if not _DEFAULT_STATUSLINE.fullmatch(current.get("command", "")) or current.get("refreshInterval", 1) != 1:
        meta[STATUSLINE_ASKED_META] = True
        return True  # changed: the record is written, the line stays
    changed, _ = remove_statusline_only(data)
    return changed


def remove_statusline_only(data: dict) -> tuple[bool, str]:
    """Undo exactly what apply_statusline wrote, and nothing else — never touches `env`/routing.
    Returns (changed, restored_json). Shared by `off` (always this, regardless of whether routing
    is also present) and `remove`'s no-routing branch (statusline was the only thing installed).
    """
    meta = data.get(META)
    recorded = meta.get(STATUSLINE_META) if isinstance(meta, dict) else None
    if not recorded or not is_ours_statusline(data, data.get(STATUSLINE_KEY)):
        return False, ""
    restored = ""
    del data[STATUSLINE_KEY]
    if meta.get(STATUSLINE_PREV_META):
        data[STATUSLINE_KEY] = meta[STATUSLINE_PREV_META]
        restored = json.dumps(meta[STATUSLINE_PREV_META], sort_keys=True)
    meta.pop(STATUSLINE_META, None)
    meta.pop(STATUSLINE_PREV_META, None)
    meta.pop(STATUSLINE_ASKED_META, None)
    if not meta:
        data.pop(META, None)
    return True, restored


def apply_enabled_plugin(data: dict, plugin: str) -> str:
    """Enable `plugin` in `data`, in place, if and only if nothing is there yet. Returns what it found:

    * `added` — the key was absent; set to true and recorded as ours.
    * `already` — already true. Not ours, so not recorded: uninstall must leave it.
    * `explicitly_disabled` — false. A decision the user made in `/plugin`; never flipped.
    * `present` — some other value we do not understand. Theirs, left alone.
    * `not_an_object` — `enabledPlugins` is not a JSON object; refused rather than replaced.

    A re-run over our own earlier `added` reports `already` and keeps the record, since the record is
    what says whose the key is — and dropping it would make a later uninstall leave our key behind.
    """
    block = data.get(ENABLED_KEY)
    if block is not None and not isinstance(block, dict):
        return "not_an_object"
    current = (block or {}).get(plugin)
    if current is True:
        return "already"
    if current is not None:
        # Theirs now, even if we once added it: they switched it off (or to something we do not
        # understand) since. Drop our record, or a later re-enable of their own would be taken away
        # by uninstall as if it were still ours. The caller saves when this changes the file.
        meta = data.get(META)
        if isinstance(meta, dict) and meta.get(ENABLED_META) == plugin:
            del meta[ENABLED_META]
            if not meta:
                data.pop(META, None)
        return "explicitly_disabled" if current is False else "present"
    if block is None:
        # Absent and `null` alike: `setdefault` would hand back the stored None.
        block = data[ENABLED_KEY] = {}
    block[plugin] = True
    data.setdefault(META, {})[ENABLED_META] = plugin
    return "added"


def remove_enabled_plugin(data: dict) -> bool:
    """Undo exactly what apply_enabled_plugin added: the key goes only if the record names it AND it is
    still true. A false the user set after the install is theirs now and stays. The record goes either
    way, since it describes a key that is either being removed or is no longer ours. Returns whether
    the key was removed.
    """
    meta = data.get(META)
    recorded = meta.get(ENABLED_META) if isinstance(meta, dict) else None
    if not recorded:
        return False
    meta.pop(ENABLED_META, None)
    block = data.get(ENABLED_KEY)
    if not isinstance(block, dict) or block.get(recorded) is not True:
        return False
    del block[recorded]
    # An empty object and an absent key mean the same thing to Claude Code, so an emptied block is
    # litter rather than somebody's setting.
    if not block:
        data.pop(ENABLED_KEY, None)
    return True


# Values that are URLs get their credentials taken out before they are printed. S4 in review, and
# pre-existing rather than introduced here — but it contradicts the principle this PR spent three
# rounds enforcing in reset.sh, and the leak is the same: `replaced=`, `previous=`, `was=`, `restored=`
# and `base_url=` all echo a base URL the user set, and a base URL can carry `user:pass@` or a
# credential in a query parameter. The install skill prints these lines to the user, which is exactly
# the output a person debugging a 401 pastes into an issue.
_URL_FACTS = ("base_url", "replaced", "previous", "was", "restored", "existing", "proposed",
              "upstream")


def redact_url(value: str) -> str:
    """Strip userinfo and query-string credentials from a URL, leaving the part that identifies it.

    Deliberately keeps scheme/host/path: the whole diagnostic value of these lines is telling the user
    WHICH endpoint they were pointed at, and "<redacted>" would answer the wrong question.
    """
    if not isinstance(value, str) or "://" not in value:
        return value
    scheme, _, rest = value.partition("://")
    host, slash, tail = rest.partition("/")
    if "@" in host:
        host = "<credentials not shown>@" + host.rsplit("@", 1)[1]
    out = f"{scheme}://{host}{slash}{tail}"
    if "?" in out:
        head, _, query = out.partition("?")
        parts = []
        for kv in query.split("&"):
            name = kv.split("=", 1)[0]
            if any(w in name.lower() for w in ("key", "token", "secret", "auth", "password",
                                               "credential", "sig")):
                parts.append(f"{name}=<value not shown>")
            else:
                parts.append(kv)
        out = head + "?" + "&".join(parts)
    return out


def emit(**facts: object) -> None:
    for k, v in facts.items():
        if k in _URL_FACTS and isinstance(v, str):
            v = redact_url(v)
        print(f"{k}={v}")


def load(path: str) -> tuple[dict, bool]:
    """Return (settings, existed). Refuses to proceed on anything it cannot parse."""
    if not os.path.exists(path):
        return {}, False
    with open(path, encoding="utf-8") as fh:
        text = fh.read()
    if not text.strip():
        return {}, True
    try:
        data = json.loads(text)
    except json.JSONDecodeError as exc:
        emit(result="error", reason="unparseable_json", detail=f"{exc}")
        # Deliberately fatal. The alternative — treating a broken file as empty — would
        # silently discard every setting in it.
        sys.exit(3)
    if not isinstance(data, dict):
        emit(result="error", reason="not_an_object")
        sys.exit(3)
    return data, True


def backup(path: str) -> str:
    """Copy `path` aside into its recovery folder and return the copy's name. Never overwrites an
    existing backup.

    Lives in `context-guru-settings-json/` beside the file — the same folder `.pre-install` and
    `.pre-reset-*` use — not loose beside the settings file, which is where it used to live. That
    was a real, reported gap: a full copy of a settings file, sitting in a project's working tree,
    uncovered by the `.gitignore` entry `/context-guru:install` adds for the recovery folder,
    because it lived outside it.

    The stamp used to be second-granularity with a plain `copy2`, which meant an
    install-then-uninstall round trip — well inside one second — wrote both backups to the SAME
    filename, and the survivor held the POST-install state. The user was then told to keep that
    path as their undo, and it was a copy of the change, not of what preceded it.

    Microseconds plus O_EXCL: the exclusive create is what actually guarantees it, since two
    writes in the same microsecond are merely unlikely rather than impossible.
    """
    real = os.path.realpath(path)
    backup_dir = recovery_dir_for(real)
    try:
        ensure_dir_0700(backup_dir, chmod_parent=False)
        write_recovery_readme(backup_dir)
    except OSError:
        # Fail open, same principle as the rest of the recovery-folder mechanism: an unwritable
        # recovery folder must not turn an ordinary settings write into a hard failure. Falls back
        # to where backups lived before this folder existed.
        backup_dir = os.path.dirname(real)
    stem = recovery_stem(real)
    stamp = _dt.datetime.now().strftime("%Y%m%d-%H%M%S-%f")
    for attempt in range(100):
        dest = os.path.join(backup_dir, f"{stem}{BACKUP_SUFFIX}{stamp}"
                             + (f".{attempt}" if attempt else "") + BACKUP_EXT)
        try:
            fd = os.open(dest, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        except FileExistsError:
            continue
        try:
            with os.fdopen(fd, "wb") as out, open(path, "rb") as src:
                shutil.copyfileobj(src, out)
        except BaseException:
            # Same hole copy_once had (B1): a Ctrl-C here left a TRUNCATED file that the install skill
            # then reported as `backup=<path>` — "that is their undo". A partial copy presented as an
            # undo is worse than no backup, because it is trusted.
            try:
                os.unlink(dest)
            except OSError:
                pass
            raise
        shutil.copystat(path, dest)
        prune_backups(real, backup_dir)
        return dest
    raise RuntimeError(f"could not create a backup for {path}")


# How many backups of one settings file to keep. Each add and each remove writes one, so a user
# who installs and uninstalls a few times accumulated them forever — 40 files after 20 cycles, in
# a directory they read by hand. (An uninstall now deletes all of them anyway — see
# forget_backups() — so this window matters mainly across a run of edits that never uninstalls.)
KEEP_BACKUPS = 10


def prune_backups(path: str, backup_dir: str | None = None) -> None:
    """Delete all but the newest KEEP_BACKUPS backups of `path`, in `backup_dir` (defaults to
    `path`'s recovery folder — the normal case; `backup()` passes its own fallback directory
    explicitly when the recovery folder could not be created). Best effort.
    """
    import glob

    real = os.path.realpath(path)
    if backup_dir is None:
        backup_dir = recovery_dir_for(real)
    stem = recovery_stem(real)
    try:
        # glob.escape on the WHOLE joined path, not just the stem: `backup_dir` is derived
        # from the settings file's own directory, which can itself contain `[`, `?` or `*` (a
        # project at `~/projects/foo[1]/.claude/`, say) — escaping only the stem left the
        # directory half of the pattern live, so `proj[1]` was read as a character class and
        # matched nothing. Silent, because pruning is best-effort by design, and the backups it
        # exists to bound then accumulate without limit.
        found = sorted(glob.glob(glob.escape(os.path.join(backup_dir, stem)) + BACKUP_SUFFIX + "*" + BACKUP_EXT),
                       key=os.path.getmtime)
    except OSError:
        return
    for old in found[:-KEEP_BACKUPS]:
        try:
            os.remove(old)
        except OSError:
            pass


def forget_backups(path: str) -> None:
    """Delete every `.context-guru-backup-*` for `path`, best effort. Called after a successful
    uninstall (cmd_remove, cmd_off): once context-guru's own keys are gone from the file, the
    rolling per-edit checkpoints that led up to this point answer a question nobody has anymore —
    the only reference worth keeping is `.pre-install` (what restore reverts to) or, if the escape
    hatch ever runs here, `.pre-reset-*`. A growing pile of same-purpose backups beside them is
    just something to explain, not something to recover from.

    Not called from `maybe_delete_if_empty`'s success path: when the FILE itself is deleted there
    is nothing left worth curating individually, and that function removes the whole recovery
    folder instead.
    """
    import glob

    real = os.path.realpath(path)
    stem = recovery_stem(real)
    # Escape the WHOLE joined path — see the identical fix and comment in prune_backups().
    pattern = glob.escape(os.path.join(recovery_dir_for(real), stem)) + BACKUP_SUFFIX + "*" + BACKUP_EXT
    try:
        found = glob.glob(pattern)
    except OSError:
        return
    for old in found:
        try:
            os.remove(old)
        except OSError:
            pass


def still_holds_our_state(data: dict) -> bool:
    """Is there anything of OURS left in this file's contents? Asked after an uninstall-type write,
    to decide whether the rolling `.context-guru-backup-*` checkpoints beside it still belong to a
    live install.

    Answered from the two things only an INSTALL of ours writes: the metadata block, and the two
    env keys nobody else writes. Nothing else qualifies, and the two exclusions are the whole
    content of this function.

    NOT `env.ANTHROPIC_BASE_URL`, for the same reason `is_ours()` does not: a base URL is not
    evidence of whose it is. A user whose own loopback gateway was just handed back by `remove`
    (`previous_base_url`) has a file with no install of ours in it, and their recovery folder must
    end up as clean as anybody else's. `_looks_routed_by_us` answers a different question — "would
    a copy of this file be a useful original" — and errs toward yes on purpose, which is the wrong
    direction here.

    NOT our own `pluginConfigs` block either, which this function did consult and which made the
    cleanup a no-op on any machine that had ever used the feature the plugin advertises. `port` is
    one of five options; `preset` is written by `skills/preset-picker` into THIS file by
    construction, and `/plugin configure` writes any of them. So after `port unset` removed `port`,
    the entry was still non-empty for those users, the rolling checkpoints stayed — one of them a
    copy of a still-routed file, differing from the reset file by exactly the port — and the
    uninstall skill now claims both of its writes cleaned up. An option is a CHOICE THE USER MADE,
    which this uninstall never offered to remove; it is not an install of ours still standing, and
    reading it as one reproduced the very bug this gate exists to fix (measured, `preset set` then
    step 1). The rollback case the gate is for does not need it: a live install has its metadata
    block and its env keys, and both are still there after `port unset` takes only the option.

    The cost of being contents-only is bounded and accepted: a file that IS routed through a live
    install of ours but carries no metadata block — hand-edited, or an install predating that block
    — loses its rolling checkpoints here. What it does not lose is the original: `.pre-install.json`
    and `context-guru-reset` are untouched by `forget_backups`, so the recovery path that matters
    survives. The alternative reading — keep the checkpoints whenever anything of ours is in the
    file — is what left litter behind every real uninstall, and provenance from the install record
    cannot separate the two cases either: the row still names this file during the uninstall (the
    skill releases it in step 2, after this write), so it says "live install" for exactly the run
    that must clean up.
    """
    meta = data.get(META)
    if isinstance(meta, dict) and meta:
        return True
    env = data.get("env")
    if isinstance(env, dict) and (UPSTREAM_KEY in env or BIN_KEY in env):
        return True
    return False


def post_uninstall_backup_note(deleted: bool) -> str:
    """What to report for `backup=` once an uninstall-type write has cleaned up after itself. The
    path `backup()` returned a moment earlier no longer exists by the time this prints — either
    `maybe_delete_if_empty` removed it along with the whole recovery folder, or `forget_backups`
    removed it on its own — so reporting that path would send someone looking for a file that
    is not there.
    """
    if deleted:
        return "(gone — deleted along with the file and its whole recovery folder)"
    return ("(gone — every backup is removed after a clean uninstall; "
            "see the recovery folder's .pre-install)")


# ---------------------------------------------------------------------------
# The escape hatch: a pre-edit copy of every file we touch, and a plain-sh script OUTSIDE THIS
# PLUGIN that puts it all back.
#
# The timestamped backups above are not enough on their own, and the reason is a real incident.
# `/context-guru:uninstall` is a SKILL — it needs a working Claude Code session. But the failure
# it exists for is "every request through the proxy fails", which is exactly the state in which
# no skill can run: the agent that would undo the routing cannot reach a model to be asked. A
# colleague hit that, 401 on every call, with the documented undo path unavailable for the same
# reason he needed it.
#
# So two things are established BEFORE any routing key exists, in one choke point that no write
# path can skip (see save()):
#
# 1. a per-directory recovery folder, `<dir>/context-guru-settings-json/`, next to the settings
#    file it covers — not in a shared state directory. This used to be a single global ledger
#    (`reset-manifest.tsv`) plus hashed copies under `~/.local/state/context-guru/originals/`, and
#    that design had two real problems: nobody who needed to recover something would ever think to
#    look in `~/.local/state`, and — worse — the ledger was append-only forever, so a file touched
#    once (a `--scope user` test months ago, a project cleanly uninstalled since) stayed on it
#    permanently, and `context-guru-reset` would happily revert that unrelated scope while trying
#    to fix a completely different, currently-broken one. Per-directory, scoped colocation makes
#    that class of bug structurally impossible: there is no shared list to leak from, and
#    `context-guru-reset` only ever looks at the (at most three) canonical settings-file paths, each
#    carrying its own folder. Inside it: `<basename>.pre-install` (a one-time, never-overwritten
#    copy of what the file looked like before context-guru's first edit — the backups beside the
#    file are capped at KEEP_BACKUPS and every add AND remove writes one, so that rolling window is
#    never where the ORIGINAL state should live), `<basename>.created-by-us` (an empty marker: its
#    presence is the only thing that means "put this back by deleting it, not restoring it" —
#    everything else defaults to the safer "never auto-delete"), and a short `README.md` explaining
#    what the folder is, written once.
# 2. the hatch script itself, copied out of the plugin into the (still centralised) state
#    directory. A hatch that lives inside the thing that broke goes away with `/plugin uninstall`,
#    a marketplace refresh, or a wiped plugin cache — i.e. it is missing in a fair share of the
#    cases it is for. The copy under the state directory has no dependency on this plugin still
#    existing, and it is the one thing that legitimately has no per-project home.
#
# All of it is best-effort: an unwritable directory must not fail an install that would otherwise
# work. It is REPORTED instead (`reset_hatch=`, `recovery_dir=`), so the skill can tell the user
# whether they have a hatch rather than assuming it.
# ---------------------------------------------------------------------------

HATCH_NAME = "context-guru-reset"
RECOVERY_DIR_NAME = "context-guru-settings-json"
# Content-bearing recovery files end in .json (an editor, a syntax highlighter, `file`, all treat
# them as what they are), so the SUFFIX carries it, not the settings file's own basename directly —
# `settings.local.json.pre-install` doesn't end in .json at all; `settings.local.pre-install.json`
# does. Every construction site below uses `recovery_stem()`, never the raw basename, to get there.
# `.created-by-us` is the one exception: it is an empty marker, not JSON content, so it keeps the
# plain name a marker file should have.
PRE_INSTALL_SUFFIX = ".pre-install.json"
CREATED_MARKER_SUFFIX = ".created-by-us"
# reset.sh (plain POSIX sh, no shared constants with this file) builds `.pre-reset-*.json` the
# same way independently — see its own PRE_RESET-equivalent naming there.
BACKUP_SUFFIX = ".context-guru-backup-"
BACKUP_EXT = ".json"
RECOVERY_README = """\
# context-guru recovery files

This folder was created by the context-guru Claude Code plugin, next to the settings file it
covers, so it is where you look for it — not buried in `~/.local/state`.

- `<name>.pre-install.json` — a one-time copy of that settings file from *before* context-guru's
  very first edit to it. This is what `/context-guru:uninstall` and the `context-guru-reset`
  escape hatch restore from.
- `<name>.created-by-us` — an empty marker. If present, context-guru created that file from
  nothing (it did not exist before), so undoing the install means deleting it, not restoring it.
- `<name>.pre-reset-<timestamp>.json` — a safety copy `context-guru-reset` takes of the file's
  current (routed) content right before it restores or deletes it, so running the hatch is itself
  undoable. The newest 10 are kept per file.
- `<name>.context-guru-backup-<timestamp>.json` — a copy taken before any other edit this plugin
  makes to the file. A clean `/context-guru:uninstall` (or a successful `context-guru-reset` run)
  deletes all of these for that file on its own; they answer a question nobody has once that has
  happened.

`<name>` is the settings file's own name with `.json` removed (`settings.local` for
`settings.local.json`), so every file above still ends in `.json` except the empty marker.

Full explanation: https://github.com/rossoctl/context-guru/blob/main/docs/how-to/plugin-recovery-files.md

This folder is safe to delete once you are sure you no longer need to recover anything through it.
`/context-guru:install` adds a `.gitignore` entry for it automatically when it can.
"""

# Facts collected during the run and printed once by main(), rather than from inside save() —
# the caller reads `key=value` lines and the result line should come first.
HATCH_FACTS: dict[str, str] = {}


def recovery_dir_for(real: str) -> str:
    """Where `real`'s recovery copies live: a folder beside it, shared by every settings file in
    the same directory (a `.claude/` holding both `settings.json` and `settings.local.json` gets
    one folder, not two) — see the module-level comment above for why this replaced a shared,
    hashed, append-only ledger under the state directory.
    """
    return os.path.join(os.path.dirname(real), RECOVERY_DIR_NAME)


def recovery_stem(real: str) -> str:
    """`real`'s basename with a trailing `.json` removed (`settings.local` for
    `settings.local.json`) — every recovery filename is built from this, not the raw basename, so
    that appending a suffix ending in `.json` produces a name that ends in `.json` ONCE, at the
    end, rather than in the middle (`settings.local.json.pre-install`).
    """
    return os.path.splitext(os.path.basename(real))[0]


def ensure_dir_0700(path: str, *, chmod_parent: bool = True) -> str:
    """makedirs `path`, force 0700 on it (and its parent, when `chmod_parent`), and return it.
    Raises on failure.

    B3 in review: a directory created by an older version of this script (or by anything else) may
    be group- or world-writable under a permissive umask, and trusting it is the whole
    vulnerability — another local account could replace an entry in a recovery folder and have
    `context-guru-reset` write attacker-chosen content into the victim's settings file. mkdir's
    mode argument is masked by the umask, so the explicit chmod is what actually sets it.

    `chmod_parent=False` for `recovery_dir_for()`'s result: unlike every other caller, that
    directory's parent is NOT ours — it is `.claude/` (or a project root for a user-scope install),
    which the user or their team may have deliberately set group- or world-readable, and it is
    reached on every single settings write. Reported and verified: a `775 .claude/` silently became
    `700` on the first write and stayed that way on every one after, undoing a real permission
    choice with nothing disclosing it. The recovery folder itself still gets 0700 either way — it
    can hold a credential-bearing copy of the settings file, the same threat model B3 describes —
    only the PARENT chmod is skippable, because only the parent is a directory this script does not
    own.
    """
    os.makedirs(path, mode=STATE_DIR_MODE, exist_ok=True)
    levels = (path, os.path.dirname(path)) if chmod_parent else (path,)
    for level in levels:
        try:
            if level and os.path.isdir(level) and (os.stat(level).st_mode & 0o077):
                os.chmod(level, STATE_DIR_MODE)
        except OSError:
            pass
    return path


def write_recovery_readme(recovery_dir: str) -> None:
    """Best-effort, write-once. Never overwrites — a user may have made this file their own, and a
    missing README is a cosmetic loss, never a reason to fail or repeat work.
    """
    path = os.path.join(recovery_dir, "README.md")
    if os.path.exists(path):
        return
    try:
        _write_atomic(path, RECOVERY_README.encode("utf-8"), mode=0o600)
    except OSError:
        pass


# ---------------------------------------------------------------------------
# Keeping the recovery folder out of git — deterministic, not a question.
#
# A full copy of a settings file can carry a credential, same as the settings file itself does
# today (nothing stops one living in `settings.local.json`, and the per-edit
# `.context-guru-backup-*` files already sit next to it, uncovered by any `.gitignore`, right now).
# Colocating the recovery folder in the project directory doesn't introduce that exposure; it's
# worth closing anyway, and cheaply: check whether the folder is already covered, and if it is not,
# add the one line that covers it. No question is asked — this is routine, reversible housekeeping
# in the same class as taking a backup automatically already is, not a decision like traffic
# interception or `--scope user` that changes what the user is exposed to. install.sh calls this
# unconditionally (see `route_ensure_gitignore` there) right after the routing write succeeds.
# ---------------------------------------------------------------------------


def _in_git_worktree(directory: str) -> bool:
    """Best-effort: is `directory` inside a git working tree? False on anything short of a clean
    "yes" — no git on PATH, not a repo, a git that errors for some other reason. This gate must
    never turn an ambiguous answer into a write.
    """
    try:
        result = subprocess.run(
            ["git", "-C", directory, "rev-parse", "--is-inside-work-tree"],
            capture_output=True, text=True, timeout=10, check=False)
    except (OSError, subprocess.SubprocessError):
        return False
    return result.returncode == 0 and result.stdout.strip() == "true"


def _git_already_ignores(directory: str, name: str) -> bool:
    """Is `name` (relative to `directory`) already covered by some `.gitignore` git can see? Only
    meaningful once `_in_git_worktree` has said yes. `check-ignore` exits 1 for "not ignored" —
    that is not an error, just the common case this function exists to detect.

    The trailing slash on `name` matters: this runs BEFORE the recovery folder necessarily exists
    on disk (a first-ever install's `add` may not have created it yet when this is called, and it
    is always true of a standalone `gitignore-ensure` call), and `git check-ignore` only matches a
    directory-only pattern (one ending in `/`, which is exactly what this writes) against a bare
    name when that name is confirmed to be a directory — either because it exists, or because the
    query itself is spelled with a trailing slash. Querying without one made an existing,
    correctly-written `.gitignore` entry read back as "not ignored" whenever the folder had not
    been created yet, which is the common case, not the rare one.
    """
    try:
        result = subprocess.run(
            ["git", "-C", directory, "check-ignore", "-q", name + "/"],
            capture_output=True, timeout=10, check=False)
    except (OSError, subprocess.SubprocessError):
        return False
    return result.returncode == 0


def cmd_gitignore_ensure(args: argparse.Namespace) -> int:
    """Make sure `RECOVERY_DIR_NAME` beside `args.file` is git-ignored, deterministically, with no
    question asked — see the module comment above. Every branch fails open: this must never block
    or fail an install, and it never touches anything but a `.gitignore` it can prove is needed.
    """
    directory = os.path.dirname(os.path.realpath(args.file))
    if not _in_git_worktree(directory):
        emit(result="skipped", reason="not_a_git_repo", dir=directory)
        return 0
    if _git_already_ignores(directory, RECOVERY_DIR_NAME):
        emit(result="unchanged", reason="already_ignored", dir=directory)
        return 0

    gitignore = os.path.join(directory, ".gitignore")
    pattern = RECOVERY_DIR_NAME + "/"
    try:
        existing = ""
        if os.path.exists(gitignore):
            with open(gitignore, encoding="utf-8") as fh:
                existing = fh.read()
        # Idempotent belt-and-suspenders: `check-ignore` above should already have caught this, but
        # a second, cheaper check here means a text-level match is never turned into a duplicate
        # line even if the two ever disagree at the edges (a pattern git resolves differently than
        # a literal string compare, for instance).
        if pattern in existing.splitlines():
            emit(result="unchanged", reason="already_present", file=gitignore)
            return 0
        new_content = existing
        if new_content and not new_content.endswith("\n"):
            new_content += "\n"
        new_content += pattern + "\n"
        _write_atomic(gitignore, new_content.encode("utf-8"), mode=0o644)
    except OSError as exc:
        emit(result="skipped", reason="unwritable", detail=f"{exc}")
        return 0
    emit(result="added", file=gitignore, pattern=pattern)
    return 0


def state_dir() -> str:
    """Where the hatch, the record and the original copies live. Overridable for tests."""
    override = os.environ.get("CONTEXT_GURU_STATE")
    if override:
        return override
    base = os.environ.get("XDG_STATE_HOME") or os.path.join(os.path.expanduser("~"), ".local", "state")
    return os.path.join(base, "context-guru")


RECORDED_COMMANDS = ("save-more", "remove-mcp-and-skills")


def cmd_record_run(args: argparse.Namespace) -> int:
    """Record that one of the commands the status line's weekly tip names just ran: its epoch
    seconds under its name in `<state dir>/last-run.json`, merged into what is there and replaced
    atomically. The status line only reads the file (statusline.py _tip_segment).

    Silent on success: the commands chain this after their own report, which the skill shows the
    user verbatim, so it must add nothing to it. A failure goes to stderr with exit 1."""
    path = os.path.join(state_dir(), "last-run.json")
    try:
        with open(path, encoding="utf-8") as fh:
            runs = json.load(fh)
    except (OSError, ValueError):
        runs = {}
    runs = runs if isinstance(runs, dict) else {}
    runs[args.name] = int(time.time())
    try:
        os.makedirs(state_dir(), exist_ok=True)
        tmp = f"{path}.{os.getpid()}.tmp"
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(runs, fh)
        os.replace(tmp, path)
    except OSError as exc:
        print(f"record-run: could not write {path}: {exc}", file=sys.stderr)
        return 1
    return 0


def user_scope_files() -> list[str]:
    """The settings file(s) that route EVERY project on the machine.

    Kept as real paths so a symlinked ~/.claude (dotfiles) is still recognised as user scope.
    """
    base = os.environ.get("CLAUDE_CONFIG_DIR") or os.path.join(os.path.expanduser("~"), ".claude")
    return [os.path.realpath(os.path.join(base, "settings.json"))]


def is_user_scope(path: str) -> bool:
    return os.path.realpath(path) in user_scope_files()


def user_scope_key() -> str:
    """The `install-scope.json` key a MACHINE-WIDE (`--scope user`) install files ITSELF under.

    A machine-wide install is not a project, and filing it as one was a real defect rather than a
    cosmetic one. Its record used to be keyed by `project_key(cwd)` — the project the user happened
    to be standing in when they ran the install — with two consequences, both silent:

      * allocation rule 1 ("this project already has a recorded port -> return it unchanged") handed
        the machine-wide install THAT PROJECT's port, so a project install and a machine-wide install
        made from inside it shared one proxy, one store and one preset. The whole reason ports are
        per-project is that sharing one made every session start kill and restart the proxy.
      * `record_install_scope` then overwrote that project's own row with scope=user and the
        user-scope file, so the project's install became invisible and a later uninstall THERE
        released the record describing the MACHINE-WIDE install.

    The user's own answer to "what about the projects that already route themselves" is `leave`,
    i.e. keep both. That answer could not be honoured from inside such a project: the two installs
    could not hold two ports because they could not hold two records.

    A real, existing directory rather than a sentinel like "(user)": `_recorded_ports` treats a
    record whose directory is gone as an orphan and reissues its port, so a sentinel key would have
    the machine-wide install's port quietly handed to the next project that asked. The user config
    dir is exactly as present as the settings file inside it that the install writes.
    """
    return os.path.dirname(user_scope_files()[0])


def scope_name_for(path: str, project_dir: str | None = None) -> str:
    """Which of the three scopes `path` is FOR `project_dir` (default cwd) — not purely from the
    path itself: "project-local" and "project" are relative to a project, and the project meant is
    `project_dir`, which is not always the caller's cwd. Mirrors install.sh's `route_scope_file()`
    mapping (project/team/user), named to match `_option_file_candidates()`'s own ordering
    (project-local, project, user). "custom" covers a hand-supplied path outside all three (e.g.
    `--attach` to something the user pointed at directly) — still worth recording, just not one of
    the three named scopes.

    `project_dir` matters as soon as a caller can pass a file that belongs to a DIFFERENT project
    than its own cwd — which `record_install_scope`'s migration/tiebreak paths can: the winning
    record after a sibling-worktree tiebreak may be a file under a worktree this call did not
    start in. Comparing that file against `os.getcwd()` would misreport it as "custom" (a real
    project-local file, just not THIS process's), which is exactly the bug this parameter exists
    to avoid. Every call site that predates this parameter passed no argument and got `os.getcwd()`
    — unchanged behavior for all of them.
    """
    base = project_dir or os.getcwd()
    real = os.path.realpath(path)
    if real == os.path.realpath(os.path.join(base, ".claude", "settings.local.json")):
        return "project-local"
    if real == os.path.realpath(os.path.join(base, ".claude", "settings.json")):
        return "project"
    if is_user_scope(path):
        return "user"
    return "custom"


# ---------------------------------------------------------------------------
# Project identity — the key a per-project record (install-scope.json's port field, and anything
# else genuinely per-project) is filed under.
#
# The defect this exists to fix: the plugin's state directory was keyed by PORT, and the port
# defaulted to 8787 for every project regardless of what each project's own options said. Options
# ARE correctly read per-project (see `_option_file_candidates`) — but two projects with
# different presets were still sharing one proxy process, and start-proxy.sh's fingerprint check
# resolved the disagreement by killing whichever proxy did not match the session that just
# started. Every kill wiped the in-memory cache/store — the exact regression the idle-exit floor
# in store/store_test.go already refuses to permit for cost reasons, arriving here for free every
# time two projects disagreed. `port_alloc()` (below) is the other half of the actual fix; this
# function only answers "which project is this", which is what a per-project port has to be keyed
# on to mean anything.
#
# realpath(dir) alone is NOT the right identity, because a git worktree's directory is not the
# project — a worktree of a repo IS that repo, sharing its options (`.claude/settings*.json`
# candidates are read relative to cwd, and a worktree's own `.claude/` is typically the checked-out
# tree, not a separate configuration) and, per the decision recorded in the plan this implements,
# meant to share its port too. So the key is the MAIN checkout's directory, derived from git's own
# notion of "the common dir every worktree of this repo shares" — and only realpath(dir) itself for
# anything that is not a git worktree (a bare repo, no git at all, or an unusual layout this does
# not recognise).
_PROJECT_KEY_CACHE: dict[str, str] = {}


def project_key(path: str | None = None) -> str:
    """The identity a per-project record is filed under: the MAIN checkout's directory for a git
    worktree, or realpath(dir) otherwise.

    Fails open, always, and never raises: any missing git, non-zero exit, unrecognised output, or
    timeout falls back to realpath(dir). This is reached from hook-time code paths (every
    SessionStart, by way of `resolve_install_scope`), where nothing may block a session over a
    project-identity lookup — a wrong-but-harmless identity (two projects that could have shared a
    port do not) is a fine outcome; a hang or a traceback is not.

    Memoised per process, keyed on realpath(dir): this is called from places that do not thread a
    single resolved directory through (config reads, hook starts), and re-forking git on every one
    of those calls in the same process would be the literal cost this identity was introduced to
    avoid duplicating.
    """
    real_dir = os.path.realpath(path or os.getcwd())
    cached = _PROJECT_KEY_CACHE.get(real_dir)
    if cached is not None:
        return cached
    key = _resolve_project_key(real_dir)
    _PROJECT_KEY_CACHE[real_dir] = key
    return key


def _resolve_project_key(real_dir: str) -> str:
    common_dir = _git_common_dir(real_dir)
    if common_dir and os.path.basename(common_dir.rstrip(os.sep)) == ".git":
        # The ordinary case, and the worktree case: a plain checkout's common-dir IS its own
        # `.git`, and every worktree of one repo shares that SAME common-dir (worktrees keep their
        # own `.git` FILE, pointing at `<main>/.git/worktrees/<name>`, but `--git-common-dir`
        # resolves past that to the one directory they all share) — so this branch returns the
        # same key for the main checkout and for every worktree branched from it, which is exactly
        # the "one repo, one record, one port" decision this function exists to implement.
        return os.path.realpath(os.path.dirname(common_dir))
    # A bare repo, or git succeeding with something this does not recognise. Guessing at an
    # identity for that case risks being confidently wrong; realpath(dir) is still correct, only
    # not worktree-aware, which is the safe direction to be wrong in.
    return real_dir


def _git_common_dir(real_dir: str) -> str:
    """The absolute `--git-common-dir` git reports for `real_dir`, or "" on anything short of a
    clean answer (missing git, a timeout, not a repo, non-zero exit). ~2s timeout, because this is
    reached from hook-time code paths and a hanging git must not hang a session start.
    """
    try:
        result = subprocess.run(
            ["git", "-C", real_dir, "rev-parse", "--path-format=absolute", "--git-common-dir"],
            capture_output=True, text=True, timeout=2, check=False)
    except (OSError, subprocess.SubprocessError):
        return ""
    if result.returncode == 0:
        out = result.stdout.strip()
        return os.path.realpath(out) if out else ""
    # `--path-format` needs git >= 2.31 ("unknown option" on anything older) — retry the bare form
    # and resolve its answer, which may be RELATIVE, against `real_dir` ourselves.
    try:
        result = subprocess.run(
            ["git", "-C", real_dir, "rev-parse", "--git-common-dir"],
            capture_output=True, text=True, timeout=2, check=False)
    except (OSError, subprocess.SubprocessError):
        return ""
    if result.returncode != 0:
        return ""
    out = result.stdout.strip()
    if not out:
        return ""
    return os.path.realpath(out if os.path.isabs(out) else os.path.join(real_dir, out))


def install_scope_path() -> str:
    """One file, machine-wide, keyed by project — there is one state directory, not one per repo."""
    return os.path.join(state_dir(), "install-scope.json")


def _record_still_routes(record: dict) -> bool:
    """Is `record["file"]` still the file actually routing us — i.e. does it still exist and
    still carry our env var? Fail-open: any read trouble (missing file, unreadable, corrupt JSON)
    reports False rather than raising, the same as a project that was never routed at all. Used
    only to break a tie between two migration-candidate records that both claim the same project;
    a wrong-but-harmless answer here just falls through to the `recorded_at` tiebreak below it.
    """
    file = record.get("file")
    if not file or not os.path.exists(file):
        return False
    try:
        data, _existed = load(file)
    except OSError:
        return False
    current = (data.get("env") or {}).get(KEY)
    return bool(current) and is_ours(data, current)


def _pick_still_routing_record(a: dict, b: dict) -> dict:
    """Tiebreak between two `install-scope.json` records that both migrate onto the same
    `project_key()` — see the MIGRATION TIEBREAK note on `resolve_install_scope`. Prefer whichever
    one's file is still actually routing; when that does not distinguish them (both or neither
    still route), prefer the more recently `recorded_at` one. `recorded_at` is an ISO-8601 UTC
    timestamp, so a plain string comparison orders it correctly; a record missing the field (it
    always has one, but this must never raise) sorts as older than any that has one.
    """
    a_routes, b_routes = _record_still_routes(a), _record_still_routes(b)
    if a_routes != b_routes:
        return a if a_routes else b
    return a if (a.get("recorded_at") or "") >= (b.get("recorded_at") or "") else b


def _valid_scope_record(record: object) -> bool:
    return isinstance(record, dict) and bool(record.get("scope")) and bool(record.get("file"))


def _sibling_legacy_records(new_key: str, old_key: str, projects: dict) -> list[tuple[str, dict]]:
    """Every pre-migration record in `projects`, OTHER than whatever is already filed under
    `new_key`, that belongs to the SAME project identity — this call's own `old_key` record (if
    it has one), plus, opportunistically, any OTHER worktree's still-unmigrated legacy record.

    This call's own `old_key` is trusted without re-deriving its `project_key()` — the caller
    already knows it resolves to `new_key`, by construction. Any OTHER key in the file is only
    probed (a fresh `project_key(key)` call, which forks `git`) when its directory still exists:
    a worktree that has since been deleted cannot be asked its own git-common-dir any more, and
    guessing at its identity from a stale path risks being confidently wrong. Left unprobed, it
    just sits in the file as an orphan record. Nothing routes through a deleted directory
    regardless of what its record says, so it misleads no reader — but it is not entirely free
    either: it names a port, and `_recorded_ports` skips exactly these records for that reason, so
    that an abandoned checkout does not hold a port out of every other project's pool forever.
    """
    out: list[tuple[str, dict]] = []
    own = projects.get(old_key)
    if _valid_scope_record(own):
        out.append((old_key, own))
    for key, record in projects.items():
        if key in (new_key, old_key) or not _valid_scope_record(record):
            continue
        if os.path.isdir(key) and project_key(key) == new_key:
            out.append((key, record))
    return out


def _read_install_scopes() -> dict:
    """{} on anything short of a valid JSON object — absent, unreadable or corrupt are all the
    same to a reader: nothing recorded yet. This is state a session can live without; it must
    never be the thing that turns a working install into a broken one.
    """
    path = install_scope_path()
    try:
        with open(path, encoding="utf-8") as fh:
            data = json.load(fh)
    except (OSError, json.JSONDecodeError):
        return {}
    projects = data.get("projects")
    return projects if isinstance(projects, dict) else {}


def record_install_scope(file: str, project_dir: str | None = None, scope_dir: str | None = None,
                         drop_keys: list[str] | None = None, url: str | None = None) -> None:
    """Record which scope `file` is, for THIS project (`project_dir`, default cwd), so a later
    command — the statusline skill, `preset`, anything else that writes a Claude settings file —
    can read back the choice the user already made instead of guessing at one of its own. Called
    from every routing-success branch of `cmd_add`. Fail-open: a write here must never fail the
    routing install it rides on.

    `project_dir` is accepted explicitly, rather than always reading `os.getcwd()`, so
    `resolve_install_scope`'s migration and self-heal branches — which may already have resolved
    an identity for a directory that is not necessarily the caller's cwd at the moment this runs —
    can record under the SAME key they just computed, instead of this function re-deriving it (and
    running `git` a second time) from whatever the cwd happens to be.

    `scope_dir` overrides ONLY what `scope_name_for(file, ...)` compares `file` against; it defaults
    to `project_dir`. They differ when a migration tiebreak's WINNER is a sibling worktree's file
    rather than this call's own: `scope_name_for` needs the directory that `file` actually lives
    under (the sibling's), not `project_dir` (this call's own, which is what `file` would need to
    live under to read as anything but "custom"). Getting this wrong only mislabels the `scope`
    field, never the `file` itself, so it is worth getting right but not worth blocking a write
    over.

    MIGRATION: `project_key()` postdates this file's original key, `realpath(cwd)`. A record still
    filed under that old key for this project is dropped here rather than left beside the new one
    — otherwise a project that predates `project_key()` would fork into two entries (one per
    identity) instead of having its one entry rewritten, and a later read keyed on the OLD identity
    (say, from a worktree whose cwd differs from its main checkout) would find stale data instead
    of nothing.

    `url` is the base URL this row is being recorded FOR, and exists so the row can carry its own
    `port` when nothing else supplies one. `port alloc` is what normally writes that field, and
    `install.sh` always runs it — but `add --url http://127.0.0.1:<n>/anthropic` by hand does not,
    and produced a portless row, stamped today, indistinguishable from a row written before ports
    were per-project. A reader then had only one way to answer it: the old single-proxy default,
    8787, which is precisely the blind default this work removes. The URL already names the port, so
    the producer can stop making the ambiguous shape. A non-loopback `--attach` URL names no port of
    ours, so the row is marked `attach` instead: portless by design rather than by age, which is the
    one portless shape a reader must not answer with the legacy 8787.

    `drop_keys` names ADDITIONAL keys to remove in the same write — the losing candidates of a
    migration tiebreak, which are this project's records under sibling worktrees' pre-migration
    keys. Only the caller that ran the tiebreak knows which keys those were, so they have to be
    passed in: without this, a loser sat in the file forever, and because `resolve_install_scope`
    re-probes every surviving sibling key on every call, each leftover cost a `git` fork on every
    SessionStart and had its `port` counted as another project's, burning a port for nothing.
    """
    try:
        projects = _read_install_scopes()
        scope = scope_name_for(file, scope_dir or project_dir)
        # A machine-wide install is filed under the machine, not under the project the user happened
        # to run it from — see user_scope_key(). Everything below about legacy keys and migration is
        # about PROJECT identity (`project_key()` postdating `realpath(cwd)`, worktrees collapsing
        # onto one key) and none of it applies here: the cwd's row belongs to the cwd's project,
        # which may be routing itself on its own port, and popping it is precisely the damage this
        # keying exists to stop. So the user-scope branch migrates nothing and drops nothing.
        user_scoped = scope == "user"
        new_key = user_scope_key() if user_scoped else project_key(project_dir)
        old_key = os.path.realpath(project_dir or os.getcwd())
        old_entry = (None if user_scoped else
                     projects.pop(old_key, None) if old_key != new_key else None)
        # Losers are dropped, but their `port` is still this project's port if nothing else in the
        # file carries one — see the carry-forward note below. `new_key` is never dropped.
        dropped = [] if user_scoped else [projects.pop(key) for key in (drop_keys or [])
                                          if key != new_key and key in projects]
        existing_new_entry = projects.get(new_key)

        # This call IS authoritative about scope/file/recorded_at — it is running because routing
        # (or a migration/tiebreak that just decided the same thing) knows THIS is where the
        # project routes now. Carrying those three fields over from a stale entry would leave a
        # stale `file` in place after e.g. a scope change — exactly the kind of stale-pointer bug
        # Phase 3 exists to fix for proxies, and not one to reintroduce here.
        #
        # `port`, however, is allocated by an entirely separate command (`port alloc`, added in a
        # later phase) that this call knows nothing about; it is the one field to carry FORWARD
        # rather than silently reset, so a routing rewrite never looks like a port release. The
        # entry already at `new_key` wins over a stale `old_key` legacy entry if both have one,
        # which in turn wins over a dropped sibling's — weakest source first, last write wins.
        #
        # A row describing the MACHINE-WIDE install is not one of those candidates, whatever key it
        # is filed under — and before `user_scope_key()` existed it was filed under the project it
        # was run from, so it turns up here as `old_entry`/`existing_new_entry` for a PROJECT install
        # in that directory. Carrying its `port` forward filed the machine-wide port as this
        # project's own with `scope=project`, while this very call was recording routing on a
        # different port: `cmd_port`'s rule-1 laundering again, by the other door. (Narrow in
        # practice — `install.sh` allocs at step 0, which now moves the row before this runs — but
        # `add --url` by hand reaches it.) So it is skipped as a port source, and MOVED to the key
        # the user branch above would have used rather than overwritten by this write.
        candidates: list = [*dropped, old_entry, existing_new_entry]
        if not user_scoped:
            user_key = user_scope_key()
            project_candidates = []
            for candidate in candidates:
                if _is_machine_wide_row(candidate):
                    if user_key not in projects:
                        projects[user_key] = dict(candidate)
                    continue
                project_candidates.append(candidate)
            candidates = project_candidates
        entry: dict = {}
        for candidate in candidates:
            if isinstance(candidate, dict) and "port" in candidate:
                entry["port"] = candidate["port"]
        # Nothing upstream had a port to carry: take it from the URL being recorded, so the row
        # says which proxy it is about rather than leaving a reader to assume one. See `url`.
        if "port" not in entry:
            from_url = url_port(url or "")
            if from_url:
                entry["port"] = int(from_url)
            elif url:
                # The one portless row a reader must NOT read as legacy: an `--attach` install has
                # no local proxy and no port of ours at all, so the 8787 fallback below would
                # report a port nothing here ever served, sourced as "predates per-project ports"
                # about a row stamped today. Saying so in the row is cheaper than inferring it.
                entry["attach"] = True
        entry["scope"] = scope
        entry["file"] = os.path.realpath(file)
        entry["recorded_at"] = _dt.datetime.now(_dt.timezone.utc).isoformat()
        projects[new_key] = entry
        ensure_state_dir(state_dir())
        _write_atomic(install_scope_path(),
                       (json.dumps({"version": 1, "projects": projects}, indent=2) + "\n")
                       .encode("utf-8"), mode=0o600)
    except OSError:
        pass


def resolve_install_scope(project_dir: str | None = None) -> tuple[str | None, str | None, str | None]:
    """(scope, file, source) for `project_dir` (default cwd) — the one place every settings-writer
    other than `add`'s own routing write should ask "which file", instead of hardcoding one.

    `source` is "recorded" (install already ran and told us, filed under the current key),
    "inferred" (no record under either key, but one of the three candidate files is routing THIS
    project — a project that predates this feature, or was routed by hand; the answer is
    self-healed into the record so the probe below runs at most once per project), or None
    (nothing anywhere — the caller's answer is "ask").

    MIGRATION, which must not be skipped: `install-scope.json` records written before
    `project_key()` existed are keyed on the OLD identity, `realpath(cwd)`. Every read here tries
    the current key first and, only on a miss, the old one — and a hit under the old key is
    rewritten under the new one and dropped from the old, the same self-healing shape the
    "inferred" branch below already uses for a project with no record at all. Skipping this would
    leave every pre-existing install invisible to `project_key()`-keyed lookups: `resolve-scope`
    would report "(ask)" for a project that is, in fact, already routed.

    MIGRATION TIEBREAK: `project_key()` collapses every worktree of one repo onto the SAME
    `new_key`, but each worktree kept its OWN pre-migration record (one per `realpath(worktree)`).
    Those records migrate lazily, one `project_dir` at a time — so the FIRST call for ANY worktree
    of a repo can land here with no entry at `new_key` yet, only its own `old_key` legacy record,
    while a SIBLING worktree's legacy record (under a different, not-yet-migrated `old_key`) sits
    unexamined elsewhere in the same file. Migrating blindly onto whichever call happens to run
    first would let an abandoned worktree's stale record win permanently over the one that is
    actually live, just because it was resolved first. So every call gathers every candidate that
    could be THIS project's record — the current `new_key` entry if any, this call's own `old_key`
    legacy entry if any, and any OTHER not-yet-migrated key whose directory still exists and whose
    own `project_key()` also comes out to `new_key` — and picks among ALL of them: whichever
    record's `file` is still ACTUALLY routing (still has our env var pointed at it) wins, and only
    when that does not distinguish them (all or none still route) does the more recently
    `recorded_at` one win. A sibling worktree that was later deleted cannot be probed any more (its
    directory is gone) and is left as a harmless orphan record rather than guessed at.
    """
    projects = _read_install_scopes()
    new_key = project_key(project_dir)
    old_key = os.path.realpath(project_dir or os.getcwd())

    recorded = projects.get(new_key)
    candidates: list[tuple[str, dict]] = []
    if isinstance(recorded, dict) and recorded.get("scope") and recorded.get("file"):
        candidates.append((new_key, recorded))
    if old_key != new_key:
        candidates.extend(_sibling_legacy_records(new_key, old_key, projects))

    winner_key, winner = None, None
    for key, record in candidates:
        if winner is None:
            winner_key, winner = key, record
        elif _pick_still_routing_record(winner, record) is record:
            winner_key, winner = key, record

    if winner is not None:
        # A single candidate that is ALREADY the current `new_key` entry needs no write — the
        # common case, and the one the fast path used to take before any sibling ever existed.
        # Anything else (a legacy record to migrate, or more than one candidate to collapse into
        # the winner and clean the losers out of the file) is worth the write.
        if not (len(candidates) == 1 and candidates[0][0] == new_key):
            # `winner_key` is the directory `winner["file"]` actually lives under — this call's
            # own `old_key`, or a sibling worktree's key from `_sibling_legacy_records` — UNLESS
            # the winner is the entry already at `new_key`, whose own originating directory this
            # call was never told; `scope_dir=None` there falls back to `project_dir` (see
            # `record_install_scope`'s docstring for what that can still get wrong).
            scope_dir = winner_key if winner_key != new_key else None
            record_install_scope(winner["file"], project_dir, scope_dir=scope_dir,
                                 drop_keys=[key for key, _ in candidates if key != new_key])
        return winner["scope"], winner["file"], "recorded"

    prev_cwd = os.getcwd()
    try:
        if project_dir:
            os.chdir(project_dir)
        for path in _option_file_candidates(""):
            if not os.path.exists(path):
                continue
            data, _existed = load(path)
            current = (data.get("env") or {}).get(KEY)
            if current and is_ours(data, current):
                record_install_scope(path, project_dir)
                return scope_name_for(path), os.path.realpath(path), "inferred"
    finally:
        os.chdir(prev_cwd)
    return None, None, None


# ---------------------------------------------------------------------------
# Port allocation — one port per project, always.
#
# The defect this half of the fix removes: the port defaulted to 8787 for EVERY project, so two
# projects with different presets shared one proxy process, and start-proxy.sh's fingerprint
# check resolved the disagreement by killing whichever proxy did not match — wiping the in-memory
# cache/store on every flip between them. `project_key()` (above) answers "which project is
# this"; this section answers "which port is THIS project's, and does it collide with anyone
# else's" — the two questions a per-project port has to answer to mean anything.
#
# Allocation order, cheapest and least surprising first:
#   1. this project already has a recorded port -> return it UNCHANGED. Reinstall, update and
#      repair must never move a project's port: the URL is already written into a settings file,
#      and moving it here would silently break every session still pointed at the old one.
#   2. an EXPLICITLY configured port (the key is PRESENT in pluginConfigs[plugin].options, not
#      merely equal to the default) -> honour it and record it, never reallocated later even if
#      the option is subsequently removed from the file.
#   3. otherwise scan upward from the default, skipping every port another project has already
#      recorded and every port that refuses to bind right now.
# The default is 8787 (plugin.json's `port.default`, asserted equal to this by a drift test —
# see the note on `_explicit_configured_port` about presence vs. value). `CONTEXT_GURU_PORT_BASE`
# overrides where the SCAN starts, without touching that default: it exists only so a test suite
# running on a box another engineer's real services also use can point the scan at a range nobody
# else holds, rather than actually binding real ports in 8787..8850 on a shared machine. Never set
# by a normal install; there is no user-facing reason to move the scan window.
PORT_SCAN_START = int(os.environ.get("CONTEXT_GURU_PORT_BASE") or 8787)

# The port the plugin had before ports were per-project, when there was one proxy per machine. It is
# NOT PORT_SCAN_START: that one moves with CONTEXT_GURU_PORT_BASE so a test suite can scan a range
# nobody else on a shared box holds, whereas this is a historical fact about installs already on
# disk — a row carrying no `port` describes a proxy that really is on 8787, wherever the scan
# window happens to be pointed today. The only surviving case where a default is the answer.
LEGACY_SINGLE_PROXY_PORT = "8787"
PORT_SCAN_END = PORT_SCAN_START + 63  # "8787..8850 is plenty" — 64 ports is far more than this
                       # machine will ever have projects for, and an unbounded scan is a way to
                       # hang on a machine whose firewall makes every bind attempt time out
                       # instead of refuse.


def url_port(url: str) -> str | None:
    """The port a loopback base URL names, or None if it names no loopback port.

    Deliberately strict where `_is_loopback` is generous, and for the mirror-image reason: that one
    answers "could this be us?" and a false negative there re-introduces a defect, while this one
    hands a port to callers that will START a proxy on it or read numbers off it. A URL with no port
    is not a port, and guessing 80 or 8787 for it is the whole class of bug this function exists to
    end.
    """
    if not isinstance(url, str) or not _is_loopback(url):
        return None
    rest = url.split("://", 1)[1] if "://" in url else url
    hostport = rest.split("/", 1)[0]
    port = hostport.partition("]")[2][1:] if hostport.startswith("[") else hostport.partition(":")[2]
    return port if port.isdigit() else None


def _machine_wide_row(projects: dict) -> dict | None:
    """The machine-wide install's row, recognised the way every other reader here recognises it:
    by `scope`, plus a `file` that is the user-scope settings file for a row written before `scope`
    was recorded.
    """
    for rec in projects.values():
        if not isinstance(rec, dict):
            continue
        file = rec.get("file") or ""
        if rec.get("scope") == "user" or (file and is_user_scope(file)):
            return rec
    return None


def resolve_routed_port(env: dict | None = None,
                        project_dir: str | None = None,
                        plugin: str = "context-guru@context-guru") -> tuple[str | None, str]:
    """(port, source) — the port this directory is ROUTED to our proxy on, or (None, why not).

    THE GATE. It answers one question: is the traffic leaving this directory going through a proxy
    of ours, and on which port. An environment that routes somewhere else — the real API, a company
    gateway, another local proxy — is `None`, whatever is recorded on disk.

    That distinction was collapsed in the first version of this and it cost the status line its
    self-gate: with `ANTHROPIC_BASE_URL=https://api.anthropic.com` in a project that had an install
    recorded, the disk fallback answered with the recorded port and the status line rendered a
    permanent `cg!` for a proxy that was not in the path. The blank-status-line defect this work
    fixes, inverted — numbers presented for traffic the proxy never saw.

    `resolve_reportable_port()` is the other question, and the only caller that may ask it is a
    report about an install rather than about this session's traffic.
    """
    return _resolve_port(env, project_dir, plugin, from_disk=False)


def resolve_reportable_port(env: dict | None = None,
                            project_dir: str | None = None,
                            plugin: str = "context-guru@context-guru") -> tuple[str | None, str]:
    """(port, source) — the port whose dashboard DB holds the numbers for this directory's install.

    `resolve_routed_port()` first, so a routed session is answered by what actually routes it. Then,
    and only then, what is configured on disk: a cost report is about an install, not about this
    process's environment, and it has to keep working for a Bash-tool consumer in a session that
    started before the install, or one whose environment points at somebody else's proxy while our
    own dashboard still holds real history.

    Never for a consumer that gates on "am I in the path" — that is `resolve_routed_port()`.
    """
    return _resolve_port(env, project_dir, plugin, from_disk=True)


def _resolve_port(env: dict | None,
                  project_dir: str | None,
                  plugin: str,
                  from_disk: bool) -> tuple[str | None, str]:
    """The two questions above, sharing their provenance rules. See both docstrings.

    One rule, one implementation, because the several copies of it were not the same rule and the
    differences were invisible. This is the function every consumer must use: the statusLine
    command, `insights.py`, and both hooks when their option environment is absent.

    THE DISEASE THIS CURES. Every earlier copy started from a CONFIGURED port and fell back to
    8787, then checked `$ANTHROPIC_BASE_URL` for that port as a safety gate. That order is backwards
    now. Ports are allocated per project from PORT_SCAN_START upwards, so 8787 is not "the default"
    — it is whichever project installed first. And `CLAUDE_PLUGIN_OPTION_PORT`, the thing the
    configured value is normally read from, reaches HOOK environments only: a statusLine command or
    a skill's Bash block never sees it, so the fallback was not a fallback, it was the answer. In a
    project on any other port the safety gate then failed to match and the consumer went silent —
    which is how a correct install had a permanently blank status line, and how `insights.py` once
    priced another project's traffic off an unrelated proxy on 8787.

    So this starts from what ACTUALLY routes the traffic and works back to provenance:

      1. `$ANTHROPIC_BASE_URL` names a loopback port, and a settings file in scope records that
         exact URL as ours (`$context-guru.installed_base_url`) — the strongest answer there is:
         the value that routes the traffic, confirmed to be the value we wrote.
      2. The same URL, with the `port` OPTION (in a settings file, or in
         CLAUDE_PLUGIN_OPTION_PORT for the two hooks that are given it) naming that exact port, or
         with an install record naming it for this project or for the machine-wide install. These
         cover a routed project whose settings file predates the marker, and the instant during a
         fresh install between `port alloc` writing the option and `add` writing the marker.
      3. No usable routing in the environment: fall back to what is configured on disk — the `port`
         option, per option file, then this project's recorded port, then the machine-wide one.
         This is the path a Bash-tool consumer takes in a session started before the install.
      4. Nothing claims this directory: `None`. NOT 8787.

    Step 1 and 2 both require provenance, never the URL's shape alone: two local proxies are
    indistinguishable by URL (`is_ours`' docstring has the detail), and a consumer that adopted any
    loopback `/anthropic` URL would read another proxy's numbers, or start ours underneath it.

    READ-ONLY. `_read_install_scopes()` rather than `resolve_install_scope()`, which self-heals
    legacy rows by writing as it answers: a status line renders on every keystroke and a cost report
    must not edit the state it reports on.
    """
    env = os.environ if env is None else env
    base = (env.get("ANTHROPIC_BASE_URL") or "").strip()
    port = url_port(base)

    candidates = _option_file_candidates(plugin)

    def _read(path: str) -> dict | None:
        try:
            with open(path, encoding="utf-8") as fh:
                data = json.load(fh)
        except (OSError, ValueError):
            return None
        return data if isinstance(data, dict) else None

    try:
        projects = _read_install_scopes()
        key = project_key(project_dir)
    except Exception:  # noqa: BLE001 - state is never load-bearing for a reader
        projects, key = {}, ""

    if port:
        for path in candidates:
            data = _read(path)
            if data is not None and is_ours(data, base):
                return port, f"routing ({path} recorded it)"
        # Configuration is provenance too, and it is the only provenance a fresh install has for the
        # instant between `port alloc` writing the option and `add` writing the marker. The user (or
        # our own installer) put OUR plugin's `port` option on this exact port and the routing URL
        # names it: that is the same pair of facts the pre-fix gate used, in the same direction —
        # what is different is that a MISSING option is no longer silently read as 8787.
        #
        # CLAUDE_PLUGIN_OPTION_PORT is accepted here for the two callers that really do get it, the
        # hooks, and is simply absent everywhere else rather than defaulted.
        opt_env = (env.get("CLAUDE_PLUGIN_OPTION_PORT") or "").strip()
        if opt_env == port:
            return port, "routing (CLAUDE_PLUGIN_OPTION_PORT names it)"
        for path in candidates:
            data = _read(path)
            if data is None:
                continue
            opts = (((data.get("pluginConfigs") or {}).get(plugin) or {}).get("options") or {})
            if isinstance(opts, dict) and str(opts.get("port") or "").strip() == port:
                return port, f"routing ({path} configures it)"
        own = projects.get(key)
        if isinstance(own, dict) and str(own.get("port") or "") == port:
            return port, "routing (install-scope.json, this project)"
        wide = _machine_wide_row(projects)
        if isinstance(wide, dict) and str(wide.get("port") or "") == port:
            return port, "routing (install-scope.json, the machine-wide install)"
        # THE GATE stops here: a loopback proxy we cannot claim is somebody else's, and "am I in the
        # path" is answered no. The REPORT does not, and the difference is not a nicety — a project
        # whose session happens to point at a foreign local proxy (litellm on 4000, a colleague's
        # gateway) still HAS an install, a record, a proxy and a dashboard DB, and all three skills
        # read `result=unrouted` as "nothing here is installed at all". Falling through to the disk
        # block below reports that install and says, separately, that this session is not routed
        # through it.
        if not from_disk:
            return None, (f"ANTHROPIC_BASE_URL names 127.0.0.1:{port}, "
                          "which no install of ours claims")

    # NOT reached by the gate. Everything below answers from DISK, which cannot say anything about
    # where this session's traffic goes — and by here the environment has already said it does not
    # go to a proxy of ours.
    if not from_disk:
        if base:
            return None, f"ANTHROPIC_BASE_URL is {base}, which is not a proxy of ours"
        return None, "ANTHROPIC_BASE_URL is unset, so nothing routes this directory through us"

    for path in candidates:
        data = _read(path)
        if data is None:
            continue
        opts = (((data.get("pluginConfigs") or {}).get(plugin) or {}).get("options") or {})
        if isinstance(opts, dict) and opts.get("port"):
            return str(opts["port"]).strip(), path

    def _port_of(rec: object, what: str, legacy_ok: bool = False) -> tuple[str, str] | None:
        if not isinstance(rec, dict):
            return None
        recorded = str(rec.get("port") or "").strip()
        if recorded.isdigit():
            return recorded, f"install-scope.json ({what})"
        # An attach install is portless by design, not by age — there is no local proxy to name.
        if rec.get("attach"):
            return None
        # A row with no `port` is the shape written before ports were per-project, when there was one
        # proxy per machine on 8787 — and that install really is on 8787, which is the one surviving
        # case where the default is an answer rather than a guess.
        #
        # `legacy_ok` is why it is not the answer everywhere. A portless row is also what a bare
        # `settings.py add --url` produces on current code, stamped today, so the two are
        # indistinguishable — and read off the MACHINE-WIDE row it handed 8787 to any project on the
        # machine, including one that never installed anything. That is the blind 8787 this work
        # removes, surviving inside the rule meant to replace it. So it is allowed only for THIS
        # project's own row, where the claim is at least about the directory being asked about, and
        # `record_install_scope` now derives `port` from the URL so the shape stops being produced.
        if not legacy_ok:
            return None
        return LEGACY_SINGLE_PROXY_PORT, f"(default; {what} predates per-project ports)"

    found = _port_of(projects.get(key), "recorded for this project", legacy_ok=True)
    if found is not None:
        return found
    found = _port_of(_machine_wide_row(projects), "the machine-wide install")
    if found is not None:
        return found
    if base:
        return None, "ANTHROPIC_BASE_URL does not name a loopback port, and nothing on disk does"
    return None, "no install routes this directory"


def _port_bindable(port: int) -> bool:
    """Best-effort: can 127.0.0.1:<port> be bound right now? Bound and closed immediately,
    deliberately WITHOUT SO_REUSEADDR, so a port something else is actively listening on is
    reported as taken.

    This is TOCTOU by nature — nothing stops a second `install` running between this probe and
    the proxy actually binding. That is accepted deliberately rather than added locking, because
    Phase 3 makes start-proxy.sh REPORT a foreign occupant instead of killing it: the failure mode
    of a lost race is a clear conflict message, never silent co-tenancy or a killed proxy.
    """
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        sock.bind(("127.0.0.1", port))
        return True
    except OSError:
        return False
    finally:
        sock.close()


def _explicit_configured_port(plugin: str, only: list[str] | None = None) -> tuple[int | None, str]:
    """(port, file) from the first candidate file (most specific first) where `options.port` is
    literally PRESENT, or (None, "") if none has it.

    Presence, not value, is what "explicit" means here — deliberately. Comparing the configured
    value against the plugin.json default (8787) cannot tell "the user typed 8787 on purpose"
    apart from "nothing is configured and 8787 is simply what applies", and the two have to be
    treated differently: the first must never be reallocated even though it happens to equal what
    an unconfigured project would have gotten anyway.

    `only` narrows the candidates, for a caller asking on behalf of something that is not the cwd
    project. The default list is Claude Code's own precedence, project-local first, which is the
    right answer for every question asked ABOUT this project and the wrong one for a MACHINE-WIDE
    install: standing in a project that pins its own port, "is a port configured for the
    machine-wide install" would answer with that project's. See cmd_port's alloc.
    """
    for path in (only if only is not None else _option_file_candidates(plugin)):
        if not os.path.exists(path):
            continue
        try:
            with open(path, encoding="utf-8") as fh:
                data = json.load(fh)
        except (OSError, json.JSONDecodeError):
            continue
        opts = (((data.get("pluginConfigs") or {}).get(plugin) or {}).get("options") or {})
        if not isinstance(opts, dict) or "port" not in opts:
            continue
        value = opts["port"]
        # bool is an int subclass in Python — exclude it explicitly, since `"port": true` is not a
        # port and treating it as one (True == 1) would silently "honour" a typo as port 1.
        if isinstance(value, int) and not isinstance(value, bool):
            return value, path
        if isinstance(value, str) and value.strip().isdigit():
            return int(value), path
        # Present but not a usable number — a hand-edited file, most likely. Not trustworthy
        # enough to honour OR to record; fall through to the scan rather than write back
        # something nobody actually configured.
        continue
    return None, ""


def _is_machine_wide_row(rec: object) -> bool:
    """Does this row describe the MACHINE-WIDE install? `scope` is the discriminator `install.sh`
    already uses; the `file` check catches a row written before `scope` was recorded.
    """
    if not isinstance(rec, dict):
        return False
    file = rec.get("file") or ""
    return rec.get("scope") == "user" or bool(file and is_user_scope(file))


def _machine_wide_record(projects: dict) -> tuple[str, dict] | None:
    """The row describing a MACHINE-WIDE install, under whatever key it happens to be filed.

    NOT `projects.get(user_scope_key())`. That key is new: every machine-wide install made before it
    existed is filed under the project the user happened to run it from, carrying `scope=user` and
    the machine-wide file. Keying this question on the key made every check built on it fire only
    for installs this version created — so on an existing machine the checks were all no-ops, which
    is the same as not having written them. `scope` is the discriminator `install.sh` already uses
    for the same question, and it is in the row regardless of what the row is called.

    First match wins: there is one machine-wide install by definition (one file, one option, one
    port), and a file holding two such rows is a legacy row plus its migrated self, which name the
    same install. Callers that must not hand out a machine-wide port use `_machine_wide_ports`
    instead, which does not have to pick.
    """
    for key, rec in projects.items():
        if _is_machine_wide_row(rec):
            return key, rec
    return None


def _machine_wide_ports(projects: dict) -> set[int]:
    """Every port any machine-wide row records — for the scan, which must not hand out a port some
    install is serving on. `_machine_wide_record` picks one row because the guards need one answer;
    a port must not be reissued just because its row lost that tie-break.
    """
    ports = set()
    for _key, rec in projects.items():
        if _is_machine_wide_row(rec) and isinstance(rec.get("port"), int):
            ports.add(rec["port"])
    return ports


def _recorded_ports(exclude_key: str) -> set[int]:
    """Every port some OTHER project already has recorded, so the scan in `cmd_port`'s `alloc`
    never hands out one of them. `exclude_key` is this project's own key — its own recorded port
    (if any) is not a collision with itself, and rule 1 already returns it unchanged before this
    is ever consulted.

    A record whose project directory no longer exists is SKIPPED. Without that, every deleted
    checkout held its port out of the pool permanently: the scan range is 64 ports wide, uninstall
    is the only thing that releases a record, and deleting a project directory is a far more
    ordinary way for one to end than running uninstall first. The pool would shrink by one for
    every clone a user ever threw away, and the eventual failure is `no_port_available` on a
    machine where nothing is listening on any of them.

    Skipping is safe because it is not the last line of defence: the caller only accepts a
    candidate that `_port_bindable` also confirms nothing is listening on, so re-issuing a port
    whose record is an orphan can never steal one from a live proxy. It can only reuse a number
    whose owner is genuinely gone. (`proxy-<port>.owner` is the other half — it is what refuses an
    install onto a port a LIVE proxy owns, and uninstall removes it alongside the record.)

    Returns (used, orphans), where `orphans` maps a port to the absent-directory records holding
    it. Skipping alone was not enough and the second half is not optional: the orphan record STAYS
    in the file, and rule 1 of `alloc` hands a recorded port straight back, so a directory that
    came back — a re-clone at a path used before, an unmounted volume returning — ended up with a
    record naming a port that had since been reissued to someone else. Two projects on one port is
    the exact defect this whole change exists to remove, so the caller drops the orphan record in
    the same write that reissues its port.
    """
    used: set[int] = set()
    orphans: dict[int, list[str]] = {}
    for key, rec in _read_install_scopes().items():
        if key == exclude_key:
            continue
        if not isinstance(rec, dict) or not isinstance(rec.get("port"), int):
            continue
        # os.path.isdir, not any attempt to re-derive the project's identity: a deleted directory
        # cannot be asked anything, and the only question here is whether it is still there.
        if os.path.isdir(key):
            used.add(rec["port"])
        else:
            orphans.setdefault(rec["port"], []).append(key)
    return used, orphans


def owner_token(port: str | None = None) -> tuple[str, str]:
    """Who owns the proxy on `port`, as `start-proxy.sh` must compare it.

    Returns (token, scope).

    The owner file exists so that one project never kills a proxy another project is being served
    by. `project_key()` was the wrong token for that, because it answers a different question:
    "who am I", not "who is this port shared with". Under `--scope user` there is ONE settings
    file, therefore one `port` option, therefore ONE port shared by every project on the machine —
    that being exactly what machine-wide means — while every project still has its own
    `project_key()`. Keying the owner on the project made every project but the first a stranger to
    the proxy it is supposed to be using: the veto fires before the fingerprint comparison, so a
    preset change made from any non-owning project never restarted the proxy and never took
    effect, and every one of those sessions was told "this project should have its own port", which
    is the precise opposite of the install the user asked for.

    So the token is keyed on the ROUTING SCOPE, which is the thing that actually decides whether
    the port is shared: a machine-wide route yields one token for every project that shares it; a
    project-scoped route yields this project's key, because only that project routes to it.

    `resolve_install_scope()` answers that from CWD — right for "what is MY port", wrong for "who
    owns PORT", which is the question an owner file is actually about. A machine-wide install run
    from inside a project that has its OWN project-local route (the ordinary case: the user has to
    stand somewhere to run the install command) resolved to that project's scope, because its
    settings.local.json legitimately outranks the user-scope file for THAT project's own traffic —
    and the resulting token got stamped onto the MACHINE-WIDE port, not the project's own. Every
    later machine-wide session then read a stranger's name off its own port's owner file and
    deferred forever, unable to ever restart its own proxy. `port`, when given, resolves the token
    from whichever install actually claims that port in `install-scope.json`, sidestepping cwd
    entirely; omitted, this falls back to the cwd-based answer above for a caller that only knows
    "my own port" (nothing records it yet, or no caller has threaded one through this far).
    """
    if port:
        want = str(port)
        # `os.path.isdir(key)` excludes a record whose project directory is gone, the same guard
        # `_recorded_ports` already applies for the same reason: a deleted checkout's old record
        # can still carry a `port` field, and without this a dead project's directory path gets
        # stamped into `proxy-<port>.owner` as if it were a live claim — which every later
        # `owner_verdict` then compares against a token nothing can ever match again.
        rows = [(key, rec) for key, rec in _read_install_scopes().items()
                if isinstance(rec, dict) and str(rec.get("port") or "") == want
                and os.path.isdir(key)]
        # Prefer the machine-wide row on a tie: a user-scope install and a project-scope install
        # cannot legitimately share one port (port_alloc's whole point), so a collision here means
        # stale bookkeeping rather than a real ambiguity — and the machine-wide route is the one
        # whose traffic this port is actually serving if nothing else contradicts it.
        # `_is_machine_wide_row` is the one recognizer, reused rather than reimplemented here — a
        # fourth inline copy of its predicate is exactly how this file's readers drift apart again.
        wide = next((rec for _key, rec in rows if _is_machine_wide_row(rec)), None)
        if wide is not None:
            file = wide.get("file") or ""
            return "user:" + (os.path.realpath(file) if file else user_scope_files()[0]), "user"
        if rows:
            # More than one non-wide row can genuinely match: this is precisely the stale-port-
            # claim shape this function exists to fix (two projects' records both naming the same
            # port, left over from the pre-fix cwd-based bug), so it is not a hypothetical tie.
            # `rows[0]` was dict-iteration order, which is insertion order but not a decision
            # anyone chose — reading it back after any unrelated edit to install-scope.json can
            # silently change which project owner-token reports. Break it on `recorded_at`
            # instead, newest first, so the answer tracks whichever record was written most
            # recently rather than whichever happens to sort first in the file.
            key, rec = max(rows, key=lambda kv: kv[1].get("recorded_at") or "")
            return key, rec.get("scope") or "project"
        # Nobody's install-scope record claims this port — fall through to the cwd-based answer,
        # which is this function's pre-existing behaviour and the right one when there is nothing
        # recorded to resolve from instead.
    scope, file, _source = resolve_install_scope()
    if scope == "user":
        # The user settings file, not the bare word: two HOMEs on one machine (a test harness, a
        # second account) are two machine-wide installs, and they must not claim each other's
        # proxy just because both call themselves `user`.
        return "user:" + (os.path.realpath(file) if file else user_scope_files()[0]), scope
    return project_key(), scope


def cmd_owner_token(args: argparse.Namespace) -> int:
    port = (getattr(args, "port", "") or "").strip() or None
    token, scope = owner_token(port)
    scope = scope or "(none)"   # nothing routed yet; a literal "None" in the output would be noise
    if not args.observed:
        emit(result="ok", owner=token, scope=scope)
        return 0

    observed = args.observed.strip()
    if observed == token:
        emit(result="ok", owner=token, scope=scope, verdict="ours", reason="exact")
        return 0

    if scope == "user" and not observed.startswith("user:"):
        # A bare path under a MACHINE-WIDE route. Three ways to get here, and the first two need
        # opposite answers, so the file alone cannot decide — the install records can:
        #
        #  - a proxy started before this token existed, by whichever project happened to go first.
        #    Ours: the port is shared by every project this route covers, and deferring to a claim
        #    from a scheme we no longer use would veto the restart forever, on state nobody can
        #    clear. That is the regression finding 2 of the review is about — a preset change made
        #    from any non-owning project never took effect.
        #  - a project that installed ITSELF on this port and is genuinely being served by that
        #    proxy. Theirs, machine-wide route or not: it is not covered by this route (its own
        #    settings file is more specific and keeps winning), so stopping its proxy would take
        #    away the one it is actually using.
        #
        # The discriminator is whether that path still routes itself, which is precisely what the
        # `--on-existing-projects` gate asks about. Note `adopt` makes the answer "no" for the
        # projects it folds in, which is right: they are covered by this route afterwards.
        rec = _read_install_scopes().get(observed)
        is_project_record = (isinstance(rec, dict)
                and rec.get("scope") in ("project", "project-local", "custom")
                and bool(rec.get("file")) and os.path.isdir(observed))
        if not is_project_record:
            emit(result="ok", owner=token, scope=scope, verdict="ours", reason="legacy_unscoped",
                 observed=observed)
            return 0

        #  - the third way: a project that DOES still route itself, genuinely and currently, but to
        #    a DIFFERENT port than the one this call is adjudicating. Its claim on THIS port is
        #    stale by construction — written by an old owner_token() that resolved from cwd instead
        #    of from the port (the bug `port` exists to fix) — and the file-presence/isdir check
        #    above cannot tell that from the second case, because both have a perfectly real,
        #    perfectly current project-local record; the only difference is which port it names.
        #    Ours, same as legacy_unscoped and for the same reason: refusing to self-heal this
        #    would veto the machine-wide route's own restart forever, on exactly the same stuck
        #    state legacy_unscoped was already written to clear.
        #
        #    Requires `rec["port"]` to be PRESENT, not merely absent-and-therefore-unequal: a
        #    project recorded by scope/file alone, with no port ever written for it (every record
        #    `record_install_scope` writes by hand rather than through `port_alloc` — the ordinary
        #    case for a project that installed itself before ports were tracked, or whose record a
        #    caller constructed directly) must not be read as "claims a different port" merely
        #    because it does not name one. Absence of evidence that the port matches is not
        #    evidence that it does not; treating it as the latter made a project that
        #    `is_project_record` already proved is genuinely, currently self-routing lose that
        #    protection the instant its record happened not to carry a `port` field — the exact
        #    regression TestStartProxyRestartsTheSharedProxyForANonOwningProject's
        #    "still owns its proxy" subtest exists to catch.
        if port and rec.get("port") and str(rec.get("port")) != str(port):
            emit(result="ok", owner=token, scope=scope, verdict="ours", reason="stale_port_claim",
                 observed=observed)
            return 0

    # Any other difference is a stranger, unchanged from the plain string comparison this replaced:
    # under a PROJECT-scoped route the port belongs to one project, so a different owner — recorded
    # or not, existing or not — is somebody else's and is left alone. Deliberately not self-healed
    # here: a project-scoped session has its own port to go to, so the cost of being wrong is a
    # session without a proxy, against killing a proxy another project is using.
    emit(result="ok", owner=token, scope=scope, verdict="theirs", observed=observed)
    return 0


def cmd_port(args: argparse.Namespace) -> int:
    key = project_key()
    # `alloc` and `show` act on the record NAMED, when one is named. This is how a machine-wide
    # install reaches its own record (user_scope_key()) instead of the record of whichever project
    # the user is standing in: without it, rule 1 below hands a `--scope user` install that
    # project's port, and the two installs cannot hold two ports.
    #
    # LITERALLY, with no project_key() resolution, unlike `release`'s own --key handling further
    # down: an allocation writes the key it was given, so a key that resolved to something else
    # would record the port under a row the caller never named. `release` resolves as a FALLBACK
    # only because it also has to accept a plain directory from `adopt`.
    if getattr(args, "key", None) and args.op in ("alloc", "show"):
        key = args.key

    if args.op == "routed":
        # THE GATE, for a caller whose next act depends on being in the path: "is this directory's
        # traffic going through a proxy of ours, and on which port". `show` cannot answer it — it
        # reports one record, by key, and says nothing about the environment or about the option
        # files that outrank that record. The two hooks call this when CLAUDE_PLUGIN_OPTION_PORT is
        # absent, which is every path reached from a terminal rather than from Claude Code's hook
        # runner. An environment pointing anywhere else is `unrouted`, whatever is on disk — see
        # resolve_routed_port. A report wants `port install` instead.
        #
        # `result=unrouted` rather than an error exit: not being routed is a normal, common answer
        # (most projects on a machine with a project-scope install), and a non-zero exit would make
        # every caller's `set -e` or `||` chain treat the ordinary case as a failure.
        port, source = resolve_routed_port(plugin=args.plugin)
        if port is None:
            emit(result="unrouted", port="(none)", why=source)
        else:
            emit(result="ok", port=port, source=source)
        return 0

    if args.op == "install":
        # The REPORT question: "whose dashboard holds this directory's numbers". Both facts in one
        # command, because a skill needs both and asking twice is how the two drift: `port=` is the
        # install, `routed=` is whether this session's traffic is actually going through it. A report
        # that says `port=8792` is "what this directory is routed to" while the environment points at
        # api.anthropic.com states something untrue, so `routed=false` carries `not_routed_why=` and
        # the skill says which it is.
        port, source = resolve_reportable_port(plugin=args.plugin)
        routed, why = resolve_routed_port(plugin=args.plugin)
        if port is None:
            emit(result="unrouted", port="(none)", why=source)
        elif routed:
            emit(result="ok", port=port, source=source, routed="true")
        else:
            emit(result="ok", port=port, source=source, routed="false", not_routed_why=why)
        return 0

    if args.op == "show":
        rec = _read_install_scopes().get(key)
        port = rec.get("port") if isinstance(rec, dict) else None
        # `record=` and `option_port=` exist so a caller can undo PRECISELY. install.sh's step 0
        # commits the port before anything else can fail, and its unwind could not tell "the record I
        # just made" from "the record that was already here": `result=ok` also covers
        # source=recorded and source=configured, so a failed RE-install of a working install deleted
        # that project's record and the user's pinned `options.port` while `ANTHROPIC_BASE_URL` still
        # named the old port — routed at a port the next session would not even compute. Read the
        # prior state, undo only what you made.
        state = "present" if isinstance(port, int) else "absent"
        opt: object = "(none)"
        if args.file:
            try:
                with open(args.file, encoding="utf-8") as fh:
                    data = json.load(fh)
                opts = (((data.get("pluginConfigs") or {}).get(args.plugin) or {})
                        .get("options") or {})
                if isinstance(opts, dict) and "port" in opts:
                    opt = opts["port"]
            except FileNotFoundError:
                pass
            except (OSError, json.JSONDecodeError):
                # Unreadable is NOT absent. A caller that treats it as absent would "undo" an option
                # it never saw, which is the same overreach in a quieter form.
                opt = "(unreadable)"
        if isinstance(port, int):
            emit(result="ok", port=port, record=state, option_port=opt)
        else:
            emit(result="ok", port="(none)", record=state, option_port=opt,
                 note="no port recorded for this project")
        return 0

    if args.op == "release":
        # Uninstall's call. Removes the WHOLE project record, not just the port field — a project
        # that has stopped routing has nothing left for `resolve_install_scope` to answer either,
        # and leaving a scope/file/port shell behind would misreport it as still configured.
        # Fail-open: this must never be load-bearing for uninstall completing, per the plan.
        projects = _read_install_scopes()
        # --key names the project directly, for a caller acting on a project it is not running in
        # (install.sh's `adopt`). Without it the only way to name a project was to `cd` into it,
        # which is a second way for a path to get mangled on the way there.
        #
        # The LITERAL key first, and only then the resolved one. `project_key()` of a git worktree is
        # the MAIN CHECKOUT, so resolving unconditionally meant that for a record keyed by a worktree
        # path — which is what every install from a worktree before the migration left behind, since
        # the migration lives in `record_install_scope` and the `scopes` gate never reaches a write
        # path — this popped the main checkout's row instead. `adopt` then deleted the record the
        # running install had just written for itself and left the row it was told to remove in
        # place: the exact inverse of the request, silently, reported as `released`.
        if getattr(args, "key", None):
            # The machine-wide row is named literally whether or not it is still there. Resolution is
            # a fallback for a plain DIRECTORY, and user_scope_key() is a directory - so for anyone
            # whose home is a git checkout (versioned dotfiles) project_key("~/.claude") answers the
            # repo root, and the release names a row nothing files anything under. Today that can only
            # fail to pop a row that is already gone, which is why it is one line and not a fix to a
            # visible bug.
            if args.key in projects or args.key == user_scope_key():
                key = args.key
            elif os.path.isdir(args.key):
                key = project_key(args.key)
            else:
                key = args.key
            # And never this project, whatever the key resolved to. A caller that names ANOTHER
            # project can only be wrong if it ends up here, and the record this process is running
            # under is the one nothing else can reconstruct — `ANTHROPIC_BASE_URL` in the settings
            # file survives it and names a port nobody can compute again. The own-project release is
            # uninstall's, and uninstall passes no --key.
            #
            # Fail-open like the rest of `release`: exit 0, because this must never be the thing that
            # blocks an uninstall, and a refusal that is reported is not a failure.
            if key == project_key():
                emit(result="refused", reason="key_is_this_project", key=args.key, resolved=key,
                     note="--key names the project this process is running in; releasing it here "
                          "would delete the caller's own record. Run `release` without --key to "
                          "release this project deliberately.")
                return 0
        removed = projects.pop(key, None)
        if removed is None:
            emit(result="unchanged", note="no record for this project")
            return 0
        try:
            ensure_state_dir(state_dir())
            _write_atomic(install_scope_path(),
                           (json.dumps({"version": 1, "projects": projects}, indent=2) + "\n")
                           .encode("utf-8"), mode=0o600)
        except OSError as exc:
            emit(result="skipped", reason="unwritable", detail=f"{exc}",
                 note="the record could not be removed, but this must never block uninstall")
            return 0
        released_port = removed.get("port", "(none)") if isinstance(removed, dict) else "(none)"
        # The `.owner`/`.fingerprint` half of this release, done HERE rather than left to whichever
        # skill called us. install.sh's port-ownership gate (`port_owned_by_another_project`) reads
        # `proxy-<port>.owner` straight off disk and never consults install-scope.json, so a record
        # popped above with these two files left behind is a port that looks free to `alloc` but
        # still refuses at that gate on the next install that lands on it — the exact shape of "a
        # skill's prose step got skipped" this project's own history keeps finding. Best-effort and
        # unconditional, matching `release`'s fail-open contract: a leftover file is the failure mode
        # being fixed, not one this can regress into.
        if isinstance(released_port, int):
            for suffix in ("owner", "fingerprint"):
                try:
                    os.remove(os.path.join(state_dir(), f"proxy-{released_port}.{suffix}"))
                except OSError:
                    pass
        emit(result="released", port=released_port)
        return 0

    if args.op == "unset":
        # Remove the `port` OPTION from one settings file, leaving everything else in it alone.
        # Needed by install.sh's `--on-existing-projects adopt`: a project being folded into a
        # user-scope install stops having its own route, and a leftover per-project `port` would
        # then point its hooks at a port nothing serves — worse than the state before, because the
        # project looks configured. Deliberately does NOT touch install-scope.json; `release` owns
        # that, and the caller runs both.
        if not args.file:
            emit(result="error", reason="unset_needs_a_file")
            return 3
        data, existed = load(args.file)
        if not existed:
            emit(result="unchanged", file=args.file, note="no such file")
            return 0
        options = (((data.get("pluginConfigs") or {}).get(args.plugin) or {}).get("options"))
        if not isinstance(options, dict) or "port" not in options:
            emit(result="unchanged", file=args.file, note="no port option here")
            return 0
        saved = backup(args.file)
        del options["port"]
        # Leave no litter, the same rule cmd_remove follows: an `options: {}` we created goes with
        # the option, and so does the plugin entry and the `pluginConfigs` block once they hold
        # nothing else. Otherwise a reset ends with a husk of ours in the user's file, which is what
        # a project that had NO pluginConfigs before the install was left carrying.
        cfgs = data.get("pluginConfigs")
        if isinstance(cfgs, dict):
            entry = cfgs.get(args.plugin)
            if isinstance(entry, dict):
                if not options:
                    entry.pop("options", None)
                if not entry:
                    cfgs.pop(args.plugin, None)
            if not cfgs:
                data.pop("pluginConfigs", None)
        # Every caller of `port unset` is the TAIL of an undo — the uninstall skill's step 2, adopt
        # folding a project into a machine-wide install, and install.sh's own step-0 rollback — so
        # this write is the one that finishes the job, and it used to leave behind the very backup it
        # had just taken. `remove` ran `forget_backups` in step 1 and skills/uninstall/SKILL.md told
        # the user so ("nothing left to offer there"); step 2 then put a fresh
        # `.context-guru-backup-*.json` back in the recovery folder, timestamped after the uninstall,
        # and nothing ever removed it. Measured on a real install after /context-guru:uninstall.
        #
        # Gated on what the file holds AFTER the write rather than on who called: if an INSTALL of
        # ours is still in there — install.sh's step-0 rollback undoes a FAILED re-install and
        # leaves a working install's routing in place — the rolling checkpoints are that install's
        # and stay. An option of ours is not an install (see still_holds_our_state): every user who
        # has picked a preset has one in this very file, and reading it as "still installed" made
        # this whole cleanup a no-op for them.
        deleted = maybe_delete_if_empty(args.file, data)
        if not deleted:
            save(args.file, data)
            if not still_holds_our_state(data):
                forget_backups(args.file)
                saved = post_uninstall_backup_note(False)
        else:
            saved = post_uninstall_backup_note(True)
        emit(result="removed", file=args.file, backup=saved,
             file_deleted=str(deleted).lower())
        return 0

    # op == alloc
    projects = _read_install_scopes()
    user_key = user_scope_key()
    mw_key, mw_rec = _machine_wide_record(projects) or (None, None)
    rec = projects.get(key)
    # A row describing the MACHINE-WIDE install is not this project's record, whatever key it is
    # filed under — and on every machine that installed before `user_scope_key()` existed, it is
    # filed under a project's. Rule 1 below ("this project already has a recorded port -> return it
    # unchanged") then handed a PROJECT install in that directory the machine-wide port, and
    # `record_install_scope` rewrote the row as `scope=project` carrying that port: one shared port
    # laundered into a row that looks perfectly legitimate, and the documented cleanup for a
    # legacy row ("re-install or uninstall in that project") was the thing that did it.
    #
    # `key == user_key` is the one caller the row does belong to — that is the machine-wide install
    # asking for its own port, which is exactly what rule 1 is for.
    migrate_mw_row = False
    if rec is not None and rec is mw_rec and key != user_key:
        rec = None
        # Disowning the row is not enough: the write at the end of this function is
        # `projects[key] = dict(rec or {}) | {"port": port}`, so a disowned row under THIS key is
        # OVERWRITTEN by a bare `{"port": <this project's new port>}`. Measured: this project got its
        # own port correctly, and then the machine-wide install had no record at all — so the very
        # next project on the machine read the machine-wide `options.port` and answered
        # `configured`, because every protection here asks `_machine_wide_record` and the row it asks
        # about was gone. The guard erased the evidence the guard depends on.
        #
        # So MOVE it, in the same write, to the key `record_install_scope`'s user branch would have
        # used. This is the one rewrite of a legacy row that is safe: the key is derived, not
        # guessed, and `scope`/`file`/`port` are carried verbatim — it renames a row that already
        # describes the machine-wide install, rather than inferring anything about it.
        migrate_mw_row = True

    drop_orphans: list[str] = []
    if isinstance(rec, dict) and isinstance(rec.get("port"), int):
        port, source = rec["port"], "recorded"
        # VERIFY, do not assume. Returning a recorded port unchanged is right — the URL naming it
        # is already written into a settings file, and moving it would strand that file — but it
        # must not paper over a port two live projects both have recorded. Reachable from a
        # hand-edited install-scope.json, a restored backup, or (before the orphan drop above) a
        # directory that came back after its port was reissued. No allocation can resolve this:
        # both records are equally real, and picking one silently is how the projects end up
        # sharing a proxy with different presets. `port=` is still emitted, deliberately, so a
        # caller that fails open does so onto THIS project's own recorded port rather than onto
        # the plugin.json default, which would be a different project's proxy again.
        # SHARING ONE FILE IS NOT A CLASH. A machine-wide (`--scope user`) install is one settings
        # file, therefore one `port` option, therefore one port for every project it routes — by
        # design, that being what machine-wide means. So the question is not "does another project
        # have this port" but "does another project ROUTE ITSELF to it": same file, no clash;
        # different file (or no file yet, which cannot be shown to be the same one), a clash.
        my_file = rec.get("file") if isinstance(rec, dict) else None
        clash = sorted(k for k, r in projects.items()
                       if k != key and isinstance(r, dict) and r.get("port") == port
                       and os.path.isdir(k)
                       and not (my_file and r.get("file") == my_file))
        if clash:
            emit(result="error", reason="port_recorded_by_another_project", port=port,
                 source=source, other_project=clash[0], others=len(clash),
                 note=f"port {port} is recorded for this project AND for {clash[0]}; nothing was "
                      "written. Clear the port option in one of them (or uninstall there) so a "
                      "fresh port is allocated — two projects on one port is what this allocation "
                      "exists to prevent")
            return 3
    else:
        # Rule 2 must not hand either kind of install the OTHER kind's port. The invariant is
        # symmetric — a machine-wide install and a project install on one port means one proxy, one
        # store, one preset and a kill-and-restart at every session start — so both directions are
        # excluded here, and the record is what tells them apart.
        #
        # Outwards: a machine-wide install reads its own file only. Project-local options outrank user
        # ones, so from inside a project that pins a port — including one this plugin pinned there
        # itself, which an `allocated` install writes into that project's settings — rule 2 handed
        # the machine-wide install THAT project's port.
        only = user_scope_files() if key == user_key else None
        explicit_port, explicit_file = _explicit_configured_port(args.plugin, only)
        # Inwards: `_option_file_candidates`' last entry IS the machine-wide file, so a PROJECT install
        # read the machine-wide install's own `options.port` and called it `configured` — the same
        # defect in the other direction, on the order the docs recommend (machine-wide first, then a
        # project). Worse than a shared number, because `configured` skips the option write below: the
        # project's hooks would resolve their port THROUGH a file it does not own, and the machine-wide
        # uninstall unsetting that option (correctly) would drop every project that inherited it to the
        # plugin.json default while its own URL still named the old port.
        #
        # A user-level `port` with NO machine-wide record is a different thing — a pin the user
        # typed, which every project should honour. The record is the whole distinction, and it
        # exists — under whatever key, which is why this asks `_machine_wide_record` and not the
        # key. Asking the key made this fire only for installs this version created, i.e. never on
        # an existing machine.
        if (explicit_port is not None and key != user_key and is_user_scope(explicit_file)
                and mw_rec is not None):
            # Falls through to the scan, which excludes the machine-wide port via `_recorded_ports`
            # (its key is a real directory, so it is not an orphan) and writes the port it picks into
            # this project's own file.
            explicit_port = None
        if explicit_port is not None:
            port, source = explicit_port, "configured"
        else:
            used, orphans = _recorded_ports(key)
            # A machine-wide port is never a candidate, even when its row is filed under THIS key
            # (the legacy shape above, which `_recorded_ports` skips as "this project's own") and
            # even when its directory is gone (an orphan row cannot make a routing file stop naming
            # the port it names). Every such row, not just the one `_machine_wide_record` picks.
            used |= _machine_wide_ports(projects)
            port = None
            for candidate in range(PORT_SCAN_START, PORT_SCAN_END + 1):
                if candidate in used or not _port_bindable(candidate):
                    continue
                port = candidate
                break
            # Whatever absent-directory records were holding the port we just took go with it — see
            # _recorded_ports. Nothing is lost by dropping them: if such a project comes back, its
            # own settings file still carries the `port` option this command wrote, so rule 2
            # (`configured`) hands it the same port back without the record.
            drop_orphans = list(orphans.get(port, [])) if port is not None else []
            if port is None:
                emit(result="error", reason="no_port_available",
                     note=f"every port from {PORT_SCAN_START} to {PORT_SCAN_END} is either "
                          "recorded by another project or refused to bind; nothing was written")
                return 3
            source = "allocated"

    if args.dry_run:
        # A preview only — no write to install-scope.json, no write to any settings file, no
        # reservation. Used by install.sh's `--plan`, which must not write anything at all: an
        # allocation made during a plan a user never confirms would commit this project to a port
        # (and take it out of the pool for every other project) before consent was even asked.
        emit(result="ok", port=port, source=source,
             note="dry run: nothing was recorded or written")
        return 0

    if args.promised_port is not None and port != args.promised_port:
        # The port a `--dry-run` reported (and this project's user consented to, in whatever URL
        # install.sh's --plan showed) is no longer the port a REAL alloc would pick — someone else
        # took it, or an explicit config changed, in the gap between the plan and this call.
        # plugin.json says the port "must be FIXED rather than negotiated": writing a URL nobody
        # actually agreed to would negotiate it anyway, silently. Refuse instead of writing
        # anything, distinctly from "no port available" — the caller must re-plan and get fresh
        # consent for whatever port is real now, not just retry.
        emit(result="error", reason="port_changed_since_plan", promised=args.promised_port,
             port=port, note="the port promised at plan time is no longer the one a real "
                  "allocation would pick; nothing was written — re-run --plan for fresh consent")
        return 3

    try:
        entry = dict(rec) if isinstance(rec, dict) else {}
        entry["port"] = port
        if migrate_mw_row and user_key not in projects:
            # Before `projects[key]` is reassigned, and only when the destination is free: two rows
            # naming the machine-wide install is the legacy row plus its migrated self, and the one
            # already under `user_key` is the newer of the two.
            projects[user_key] = dict(mw_rec)
        projects[key] = entry
        for orphan_key in drop_orphans:
            projects.pop(orphan_key, None)
        ensure_state_dir(state_dir())
        _write_atomic(install_scope_path(),
                       (json.dumps({"version": 1, "projects": projects}, indent=2) + "\n")
                       .encode("utf-8"), mode=0o600)
    except OSError as exc:
        emit(result="error", reason="unwritable_install_scope", detail=f"{exc}",
             note="the port was chosen but could not be recorded; a later call may pick a "
                  "different one")
        return 3

    # Also write it into the plugin's OWN options, at the scope routing already uses — not a
    # second scope decision, the SAME one `resolve_install_scope` already answers for the
    # statusline and for `preset`'s fallback (see cmd_preset's own `target is None` branch, which
    # takes the identical fallback below when nothing is configured or routed yet). This is what
    # makes every hook see the right port with no new lookup: CLAUDE_PLUGIN_OPTION_PORT already
    # resolves per-scope once this key exists in the file the scope points at.
    #
    # Skipped when the port came from rule 2 (`configured`): it is already present in whichever
    # file the user (or a previous install) put it in, and writing it again into a DIFFERENT file
    # — `target` here need not be the same file `_explicit_configured_port` found it in — would
    # create a redundant second copy rather than honour the one that already exists.
    target = args.file
    if source != "configured":
        if not target:
            _scope, resolved_file, _source = resolve_install_scope()
            target = resolved_file or os.path.join(".claude", "settings.local.json")
        data, existed = load(target)
        plugins = data.setdefault("pluginConfigs", {})
        if not isinstance(plugins, dict):
            emit(result="error", reason="pluginConfigs_not_an_object", file=target)
            return 3
        plugin_entry = plugins.setdefault(args.plugin, {})
        if not isinstance(plugin_entry, dict):
            emit(result="error", reason="plugin_entry_not_an_object", file=target)
            return 3
        options = plugin_entry.setdefault("options", {})
        if not isinstance(options, dict):
            emit(result="error", reason="options_not_an_object", file=target)
            return 3
        if options.get("port") != port:
            # A JSON int, never a string — plugin.json types `port` as `"number"`, and a stray
            # quoted value here would make `CLAUDE_PLUGIN_OPTION_PORT` carry the string "8787"
            # rather than the number every reader of it expects.
            if existed:
                backup(target)
            options["port"] = port
            save(target, data)

    emit(result="ok", port=port, source=source, file=target or "(unchanged; already configured)")
    return 0


def _write_atomic(path: str, data: bytes, mode: int = 0o600) -> None:
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path), prefix=os.path.basename(path) + ".tmp-")
    try:
        with os.fdopen(fd, "wb") as fh:
            fh.write(data)
        os.chmod(tmp, mode)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


# 0700, and re-asserted rather than assumed. B3 in review: the COPIES were hardened to 0600 and the
# DIRECTORIES were not, so under a permissive umask (`umask 000` reproduces it) both came out
# drwxrwxrwx. Another local account could then replace an entry in a recovery folder and have
# reset.sh write attacker-chosen content into the victim's settings file — one that controls where
# all their model traffic goes and can hold a credential. mkdir's mode argument is masked by the
# umask, so the explicit chmod (in `ensure_dir_0700`, defined above alongside `recovery_dir_for`) is
# what actually sets it.
STATE_DIR_MODE = 0o700


def ensure_state_dir(*parts: str) -> str:
    """makedirs the state path, force 0700 on every level we own, and return it. Raises on failure.

    A thin wrapper over `ensure_dir_0700` for state-dir callers that build their path from parts
    rather than already holding a full one.
    """
    return ensure_dir_0700(os.path.join(*parts))


def copy_once(src: str, dest: str) -> str:
    """Copy `src` to `dest` exactly once, atomically. Returns `dest`, or "" if it could not be done.

    B1 in review, and the most serious defect the hatch has had: this used to open `dest` with
    O_EXCL and stream into it. Only OSError unlinked a partial, and **KeyboardInterrupt is a
    BaseException** — so a Ctrl-C during the first install (the install is the slow, interruptible
    part, and a user watching it hang is exactly who presses Ctrl-C) left a TRUNCATED file at `dest`.
    O_EXCL then guaranteed by design that it was never replaced. reset.sh gated on `-f` rather than
    `-s`, and its "verify" step greps for key names — which a destroyed file passes trivially — so the
    hatch restored an 8-byte fragment over a real settings file, printed "Done. 1 file(s) put back.",
    and exited 0. Reproduced.

    The irony was precise: the never-overwrite property that makes this copy trustworthy is exactly
    what turned a transient interrupt into permanent, unrecoverable state.

    So: stream into a temp name, fsync it, then hardlink it into place. os.link is atomic and fails if
    the destination exists, which preserves never-overwrite *without* a partially written destination
    ever being reachable. The temp is removed on every path including BaseException — which is allowed
    to propagate, because a user pressing Ctrl-C means it.
    """
    tmp = f"{dest}.partial-{os.getpid()}"
    try:
        try:
            fd = os.open(tmp, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        except OSError:
            return ""
        with os.fdopen(fd, "wb") as out, open(src, "rb") as fh:
            shutil.copyfileobj(fh, out)
            out.flush()
            os.fsync(out.fileno())
        try:
            os.link(tmp, dest)
        except FileExistsError:
            # Already recorded by an earlier run. That copy is authoritative; keep it.
            return dest if os.path.exists(dest) else ""
        except OSError:
            return ""
        return dest
    finally:
        try:
            os.unlink(tmp)
        except OSError:
            pass


def install_hatch(state: str) -> str:
    """Copy reset.sh out of the plugin and into `state`. Returns the installed path, or "".

    Refreshed when the content differs, so a plugin update updates the hatch — the copy is the
    one that will actually be run, and a stale copy of a recovery tool is its own hazard.
    """
    src = os.path.join(os.path.dirname(os.path.abspath(__file__)), "reset.sh")
    dest = os.path.join(state, HATCH_NAME)
    try:
        with open(src, "rb") as fh:
            new = fh.read()
    except OSError:
        # Source gone (a partial plugin install). An older copy already out here is still valid.
        return dest if os.path.exists(dest) else ""
    try:
        current = None
        if os.path.exists(dest):
            with open(dest, "rb") as fh:
                current = fh.read()
        if current != new:
            _write_atomic(dest, new, 0o700)
        elif not os.access(dest, os.X_OK):
            os.chmod(dest, 0o700)
    except OSError:
        return ""
    # A second copy where the user's shell will find it by name. Only if the directory already
    # exists — this is the proxy binary's own destination, so on a machine that ran the install it
    # does; creating it would be a PATH change nobody asked for.
    bindir = os.path.join(os.path.expanduser("~"), ".local", "bin")
    if os.path.isdir(bindir):
        try:
            link = os.path.join(bindir, HATCH_NAME)
            existing = None
            if os.path.exists(link):
                with open(link, "rb") as fh:
                    existing = fh.read()
            if existing != new:
                _write_atomic(link, new, 0o700)
        except OSError:
            pass
    return dest


def _created_by_us(real: str) -> bool:
    """Did context-guru's own first edit CREATE `real`, per the `.created-by-us` marker in its
    recovery folder? Missing, unreadable or unrecorded all answer False — the side that never
    deletes a file we are not certain we brought into existence.
    """
    marker = os.path.join(recovery_dir_for(real), recovery_stem(real) + CREATED_MARKER_SUFFIX)
    return os.path.exists(marker)


def maybe_delete_if_empty(path: str, data: dict) -> bool:
    """If removing our keys left `data` with nothing else in it AND context-guru created `path`,
    delete the file instead of leaving an empty `{}` shell behind — uninstalling from a project
    that had no settings file at all must not end with one. Returns True if the file was deleted,
    in which case the caller must not also call save().

    Never deletes a file that held something before context-guru's first edit (per
    `_created_by_us`): that content — a theme, a permission grant, another plugin's config — is
    the user's, whatever is left in `data` right now, and removing it would take that with it.

    Also removes the file's entire recovery folder, not just its backups: with the file gone,
    there is no `.pre-install` to hold (it never existed either — see `_created_by_us`) and nothing
    left worth curating individually.
    """
    if data:
        return False
    real = os.path.realpath(path)
    if not _created_by_us(real):
        return False
    try:
        os.remove(path)
    except OSError:
        return False
    shutil.rmtree(recovery_dir_for(real), ignore_errors=True)
    return True


def _is_loopback(url: str) -> bool:
    """Does this URL name this machine? Used only as the weakest signal in _looks_routed_by_us.

    Written out rather than a `startswith` tuple because every shape the tuple missed was a false
    NEGATIVE — no port (`http://127.0.0.1/anthropic`), `0.0.0.0`, `[::1]` without a port, `https://`
    — and a false negative here is the direction that re-introduces the defect the caller exists to
    prevent: taking a copy of an already-routed file and calling it an original.
    """
    rest = url
    for scheme in ("http://", "https://"):
        if rest.startswith(scheme):
            rest = rest[len(scheme):]
            break
    else:
        return False
    host = rest.split("/", 1)[0]
    if host.startswith("["):                      # [::1] or [::1]:8787
        host = host.split("]", 1)[0] + "]"
    else:
        host = host.split(":", 1)[0]
    return host in ("127.0.0.1", "localhost", "[::1]", "0.0.0.0", "::1")


def _looks_routed_by_us(real: str) -> bool:
    """Is this file ALREADY in our post-install state, so a copy of it is not an "original"?

    This is the guard on a severe defect found in review. `record_touch` runs from `save()`, and
    `save()` is also `cmd_remove`'s write path — so when the FIRST recorded touch of a file was a
    REMOVAL, the O_EXCL "copy taken before the first edit" was a copy of the ROUTED file, and being
    O_EXCL it was permanent. The hatch then faithfully restored routing into an unrouted project:
    the one behaviour a recovery tool cannot have, reproduced, and worst on exactly the population
    this hatch is for — every pre-hatch install that upgrades and then uninstalls.

    Content, not intent: `remove` is the obvious way in, but threading "this is an install" through
    `save()` would still take a routed copy when an ADD runs against a file we had already routed
    (a wiped state directory, a re-run with --force). What makes a copy meaningless is that the file
    already carries our work, whoever is writing and why.

    Erring is asymmetric, so this errs one way on purpose. A false positive costs the user a
    whole-file restore they could have had, and the hatch says so honestly and points at the
    timestamped backups. A false negative re-applies the routing they ran the hatch to escape.

    A base URL that is NOT ours is deliberately not a signal — a user's own loopback gateway
    (another local API proxy, say) is precisely the value most worth having a copy of. Hence
    the record and our own keys below, plus the narrow loopback test, rather than "any base URL".
    """
    try:
        with open(real, encoding="utf-8") as fh:
            data = json.load(fh)
    except (OSError, json.JSONDecodeError, UnicodeDecodeError):
        # Unparseable never reaches a write (load() refuses first), so this is a file we are not
        # going to touch anyway. Say "not ours" and let the O_EXCL copy happen: an unreadable file
        # is the case where a byte-for-byte copy is worth most.
        return False
    if not isinstance(data, dict):
        return False
    if META in data:
        # We have written this file before, and recorded it. The strongest signal there is, and the
        # one the pre-hatch population carries: this metadata predates the hatch.
        return True
    env = data.get("env")
    if not isinstance(env, dict):
        return False
    if UPSTREAM_KEY in env or BIN_KEY in env:
        return True   # nobody else writes these two
    url = env.get(KEY)
    if isinstance(url, str) and _is_loopback(url):
        # A pre-hatch install old enough to have no metadata. Ambiguous with a user's own loopback
        # proxy, and resolved toward the safer failure per the docstring.
        return True
    return False


def record_touch(real: str, existed: bool) -> None:
    """Fail-open wrapper. See _record_touch.

    `except Exception` rather than `except OSError`: "fail open, always" is a hard boundary in this
    repo, so the hatch machinery must not be able to fail a settings write for ANY reason — the
    install it would break is one that would otherwise have worked.
    """
    try:
        _record_touch(real, existed)
    except Exception as exc:                      # noqa: BLE001 - deliberate, see docstring
        HATCH_FACTS["reset_hatch"] = "unavailable"
        HATCH_FACTS["reset_hatch_detail"] = f"{type(exc).__name__}: {exc}"


def _record_touch(real: str, existed: bool) -> None:
    """Note that we are about to edit `real`, and make sure a way back exists.

    Called from save() before the write, so `existed` is the truth about the file as the user had
    it. Idempotent: `.pre-install` is created via `copy_once` (O_EXCL under the hood) and
    `.created-by-us` is only ever written if neither marker exists yet — the tenth edit never
    overwrites what the first one recorded. The `_looks_routed_by_us` branch has no marker of its
    own by design; it is a pure function of the file's current content, so re-deriving the same
    answer on every call is fine and even more robust than caching one.
    """
    recovery = recovery_dir_for(real)
    try:
        ensure_dir_0700(recovery, chmod_parent=False)
    except OSError as exc:
        HATCH_FACTS["reset_hatch"] = "unavailable"
        HATCH_FACTS["reset_hatch_detail"] = f"cannot write {recovery}: {exc}"
        return
    write_recovery_readme(recovery)

    stem = recovery_stem(real)
    pre_install = os.path.join(recovery, stem + PRE_INSTALL_SUFFIX)
    created_marker = os.path.join(recovery, stem + CREATED_MARKER_SUFFIX)

    skipped_copy = False
    if not os.path.exists(pre_install) and not os.path.exists(created_marker):
        # First time THIS file is being recorded — decide, once, what "before" means for it.
        if not existed:
            try:
                _write_atomic(created_marker, b"", mode=0o600)
            except OSError:
                pass
        elif _looks_routed_by_us(real):
            # No original to take — the moment for that already passed, possibly in a version of
            # this plugin that predates recovery folders (or one that predates them existing for
            # THIS file). `ensure_hatch()` reaches the same state through its own path; both leave
            # neither marker behind, and both are reported identically below.
            #
            # Deliberately not reported as unavailable here without checking `pre_install` first —
            # a review finding on the old design: an ordinary uninstall of an ordinarily-installed
            # project takes this branch (the file IS ours by then), and reporting "no original" at
            # this point would have overwritten a good, verified copy already sitting on disk. That
            # cannot happen with this design (there is nothing here to overwrite), but the same
            # "check what's actually there, not what this call decided" discipline is kept below.
            skipped_copy = True
        else:
            copy_once(real, pre_install)

    hatch = ""
    try:
        # install_hatch() writes straight into state_dir() with no makedirs of its own — it relied
        # on ensure_state_dir(state, "originals") having already created the parent as a side
        # effect, back when that ran unconditionally here. It does not anymore (only the RECOVERY
        # directory is ensured above), so the state directory needs its own explicit creation.
        ensure_state_dir(state_dir())
        hatch = install_hatch(state_dir())
    except OSError:
        pass
    HATCH_FACTS["reset_hatch"] = hatch or "unavailable"
    HATCH_FACTS["recovery_dir"] = recovery
    if os.path.exists(pre_install):
        HATCH_FACTS["recovery_original"] = pre_install
    elif os.path.exists(created_marker):
        HATCH_FACTS["recovery_original"] = "(created by us; nothing to restore)"
    elif existed:
        HATCH_FACTS["recovery_original"] = "unavailable"
        HATCH_FACTS["recovery_original_reason"] = (
            "the file already carried context-guru's keys when it was first recorded"
            if skipped_copy else "no pre-edit copy could be taken")


def save(path: str, data: dict) -> None:
    """Write `data` to `path` atomically, preserving the file's identity and permissions.

    Three things here are each a defect that was found rather than anticipated:

    * **Follow symlinks.** A dotfile-managed `settings.json` is commonly a symlink into a
      repository. `os.replace` onto the link path REPLACES THE LINK with a regular file, so the
      edit silently never reaches the file the user actually manages and their dotfiles still
      hold the old content. Resolve first, then write to the real path.
    * **Preserve the mode.** The temp file is created fresh, so the replaced file's mode was
      taken from the umask: a `600` settings file holding `ANTHROPIC_AUTH_TOKEN` came back
      world-readable `644` under the common default umask.
    * **Atomic.** An interrupted write must not leave half a settings file, which would break
      every session in that scope rather than only ours.
    """
    real = os.path.realpath(path)
    os.makedirs(os.path.dirname(os.path.abspath(real)) or ".", exist_ok=True)
    # Every write in this script funnels through here, which is why the hatch is established here
    # and not in the six callers: `add` alone has six exits that write, and one of them forgetting
    # to record the file would produce a routed machine with no recorded way back — the one bug
    # class this must not have. `real`, not `path`: a dotfiles symlink is restored by writing the
    # file it points at, the same reason the write below resolves it.
    record_touch(real, os.path.exists(real))
    # 0600 from the instant the file exists, not from copymode() below.
    #
    # `open(tmp, "w")` creates with 0666 & ~umask — typically 0644 — and the mode was corrected
    # only after the entire file had been written and flushed. For a settings.json holding
    # ANTHROPIC_AUTH_TOKEN (the reason the mode is preserved at all, per the docstring above) that
    # is a window in which the replacement sits world-readable on disk. Start private, then widen
    # with copymode; never the other way round.
    #
    # mkstemp rather than O_EXCL on the fixed name `.context-guru-tmp`: O_EXCL would close the
    # mode window too, but a leftover temp file from a crash or a full disk would then make every
    # later save fail until somebody deleted it by hand — trading a mode window for a permanent
    # lockout of the file this script exists to edit. A unique name has neither problem.
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(os.path.abspath(real)) or ".",
                               prefix=os.path.basename(real) + ".context-guru-tmp-")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(data, fh, indent=2, ensure_ascii=False)
            fh.write("\n")
        if os.path.exists(real):
            shutil.copymode(real, tmp)
        else:
            os.chmod(tmp, 0o600)
        os.replace(tmp, real)
    except BaseException:
        # Leave no litter on the failure paths — this directory is the user's ~/.claude.
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def cmd_show(args: argparse.Namespace) -> int:
    data, existed = load(args.file)
    current = (data.get("env") or {}).get(KEY)
    sl = data.get(STATUSLINE_KEY)
    emit(
        result="ok",
        file=args.file,
        exists=str(existed).lower(),
        base_url=current if current else "(unset)",
        other_env_keys=user_env_keys(data.get("env") or {}),
        top_level_keys=len(data),
        statusline=json.dumps(sl, sort_keys=True) if sl else "(unset)",
        # Provenance, from the record rather than the URL's shape. install.sh decided "already
        # routed" by matching `127.0.0.1:<port>` against the current value, which is the inference
        # valid_base_url()'s own docstring forbids: two local proxies are indistinguishable by URL,
        # so somebody else's proxy on our port read as ours and the conflict was never reported.
        # `show` emitted nothing carrying this, so the caller had nothing better to use. Now it does.
        ours=str(bool(current) and is_ours(data, current)).lower(),
    )
    return 0


def cmd_resolve_scope(_args: argparse.Namespace) -> int:
    """Read-only: which file THIS project's routing already lives in, so a skill never has to
    hardcode `~/.claude/settings.json` or guess. Every settings-writer other than `add`'s own
    routing write should call this instead of deciding scope on its own — see `resolve_install_scope`.
    """
    scope, file, source = resolve_install_scope()
    if scope is None:
        emit(result="ok", scope="(ask)", file="(ask)", source="(none)",
             note="no routing recorded or found for this project; ask project vs. machine-wide, "
                  "the same choice /context-guru:install would ask")
        return 0
    emit(result="ok", scope=scope, file=file, source=source)
    return 0


def cmd_project_key(args: argparse.Namespace) -> int:
    """Read-only: the identity this project's per-project state is filed under. Nothing but a
    lookup — `project_key` itself already fails open to `realpath(cwd)`, so this cannot fail in a
    way a caller has to handle, which is what lets start-proxy.sh use it on a hook path.

    `--user-scope` answers the other identity: the one a MACHINE-WIDE install files itself under.
    It is here rather than computed in install.sh so that where that record lives has ONE encoding —
    two (one in Python, one in bash) is how a record ends up written under a key nothing looks up.
    """
    if getattr(args, "user_scope", False):
        emit(result="ok", key=user_scope_key(), scope="user")
        return 0
    emit(result="ok", key=project_key())
    return 0


def cmd_scopes(_args: argparse.Namespace) -> int:
    """Read-only: every per-project routing record there is, one line each.

    Exists for install.sh's `--scope user` gate. A user-scope install routes EVERY project on the
    machine, so a project that already has its OWN routing is about to start overriding the
    machine-wide one it just asked for — silently, because the more specific settings file simply
    wins. The install cannot answer whether that is what the user wanted, so it has to be able to
    LIST them and ask; that is all this does.

    One line per record, each carrying the whole record, rather than numbered keys: the consumer is
    bash, and a `project_1=`/`scope_1=`/`port_1=` shape makes it assemble records out of parallel
    arrays, which is how a report ends up pairing one project's path with another's port.
    """
    projects = _read_install_scopes()
    emit(result="ok", count=len(projects))
    for key in sorted(projects):
        record = projects[key]
        if not isinstance(record, dict):
            continue
        # A record with a port but no scope/file is NOT a project that routes itself. `port alloc`
        # writes the port before the routing write, so a plan that stopped at a later gate, or an
        # install that failed after step 0, leaves exactly that shape behind. Reported on its own
        # line: the `--scope user` gate reads `existing_project=` to decide whose routing would
        # override the machine-wide one, and a project with no routing overrides nothing — listing
        # it there refused an install over a project that was never installed.
        line = "existing_project" if (record.get("scope") and record.get("file")) \
            else "port_only_record"
        print("{}={} scope={} port={} file={}".format(
            line, key, record.get("scope") or "(unknown)", record.get("port") or "(none)",
            record.get("file") or "(none)"))
    return 0


def ensure_hatch(file: str) -> None:
    """Put a hatch in place for a project that is already routed, without editing anything.

    Called only when `cmd_add` reports `result=unchanged` — i.e. the file is confirmed routed to
    us already — so `_record_touch`'s own `_looks_routed_by_us` check takes its "no pre-edit copy
    to take" branch: that moment already passed, possibly in a version of this plugin that
    predates recovery folders. This used to be a separate function that unconditionally assumed
    that outcome instead of checking for it; collapsed here because the check and the resulting
    facts are otherwise a second encoding of exactly what `_record_touch` already does, and a
    second encoding is how these two drifted before.
    """
    try:
        _record_touch(os.path.realpath(file), existed=True)
    except Exception as exc:                      # noqa: BLE001 - deliberate, see record_touch
        HATCH_FACTS["reset_hatch"] = "unavailable"
        HATCH_FACTS["reset_hatch_detail"] = f"{type(exc).__name__}: {exc}"


def cmd_add(args: argparse.Namespace) -> int:
    # SHAPE GATE, before anything is read or written. See valid_base_url() for why this is not
    # is_ours() and why it does not touch --upstream. Exit 2 rather than 1: this is a refusal a
    # caller can distinguish from a failure, the same code the scope and conflict gates use.
    if args.url:
        if why := valid_base_url(args.url):
            emit(result="error", reason="invalid_base_url", detail=why, url=args.url,
                 note="refused before writing: a routing key pointing at this would break every "
                      "request, and `add` reporting success is what made that hard to notice")
            return 2
    # SCOPE GATE — on anything this call would write into the machine-wide file: ROUTING or
    # STATUSLINE. Read the statusline flag early: neither read below depends on `load()`.
    sl_command = getattr(args, "statusline", "")
    #
    # B2 in review (superseded, see below): the gate used to be `args.url`-only, so `add --file
    # ~/.claude/settings.json --statusline <cmd>` — a call that writes no routing key at all — was
    # refused with `reason=user_scope_needs_flag`. Six documented invocations broke. The reasoning
    # at the time was that a statusline is machine-wide by design and routes nothing, so it was
    # exempted from the routing gate entirely.
    #
    # That covered "what happens if this write fails" and missed "what happens if it succeeds": a
    # statusline written at user scope RENDERS in every project on the machine — the exact blast
    # radius this gate exists to require sign-off for, just described with "renders in" instead of
    # "routes". `install.sh` used to install the status line at user scope unconditionally on
    # every install, which is what let a project-scope routing install silently write and back up
    # the user's machine-wide settings file. It now writes the status line to the same file
    # routing used (see `record_install_scope`/`resolve_install_scope`), so this gate is mostly
    # defense-in-depth for a direct or hand-written call that bypasses that resolution — but it
    # still has to hold, because a skill hardcoding a path is exactly how this went wrong before.
    #
    # A project-scope install that goes wrong breaks one project. The same mistake in
    # ~/.claude/settings.json breaks EVERY Claude Code session on the machine — including the ones
    # the user would use to fix it, and including every project that has nothing to do with
    # context-guru. That asymmetry is why project scope is the documented default.
    #
    # It was ONLY documented, though: the default lived in the install skill's prose, and the script
    # would write whatever --file it was handed. A prompt is not a guardrail — it can be skipped, or
    # read differently by the next model, and the failure it guards against is a machine-wide
    # lockout. So the refusal lives here, where nothing can talk it round, and takes an explicit
    # flag that means the user was asked. Removal is deliberately NOT gated: uninstall must be able
    # to clean every scope, and blocking recovery would be the wrong side to err on.
    if (args.url or sl_command) and is_user_scope(args.file) and not getattr(args, "user_scope", False):
        writes = "both" if (args.url and sl_command) else ("routing" if args.url else "statusline")
        blast = {"routing": "routes EVERY project on the machine",
                 "statusline": "renders in EVERY project on the machine",
                 "both": "routes and renders in EVERY project on the machine"}[writes]
        emit(result="error", reason="user_scope_needs_flag", file=args.file, writes=writes,
             note=f"this file {blast}, so it needs --user-scope as well. Confirm with the user "
                  "first, naming that blast radius; project scope (.claude/settings.local.json) "
                  "is the default for a reason.")
        return 2

    data, existed = load(args.file)
    env = data.get("env")
    if env is None:
        env = {}
    if not isinstance(env, dict):
        emit(result="error", reason="env_not_an_object")
        return 3

    # What a COMPLETE install looks like in this file. Every exit below is judged against this whole
    # set, not against the base URL alone.
    #
    # That distinction is the fix for a defect worth spelling out, because it defeated the remedy for
    # every other failure in this flow. `unchanged` used to mean "the base URL matches", and the two
    # early returns below wrote nothing else — so:
    #
    #   add --url <same> --upstream http://gw:4000 --bin /opt/cg/proxy
    #     -> result=unchanged, exit 0, and NEITHER new key written
    #
    # Re-running the install is the obvious thing to do after an attempt dies partway, which is how
    # every hosted-agent attempt ended — and it was a no-op that reported success. There was no way to
    # add the upstream to an already-routed project at all. The repointed path had the same hole, so
    # changing the configured port silently un-chained the proxy.
    desired = {KEY: args.url}
    if getattr(args, "upstream", ""):
        desired[UPSTREAM_KEY] = args.upstream
    if getattr(args, "bin", ""):
        desired[BIN_KEY] = args.bin

    # --statusline (read above, at the scope gate) is checked here, ahead of every base_url branch
    # below, for the same reason the `desired` set above exists at all: a conflict on it must stop
    # the WHOLE call, including the base_url side, rather than writing half an install and
    # reporting success. It is a TOP-LEVEL key (see apply_statusline), so it cannot join
    # `desired`/`env` above; this is its own gate.
    sl_desired = _statusline_value(sl_command) if sl_command else None
    if sl_command:
        existing_sl = data.get(STATUSLINE_KEY)
        if existing_sl is not None and not is_ours_statusline(data, existing_sl) and not args.force:
            emit(result="conflict", reason="statusline_already_set", file=args.file,
                 existing=json.dumps(existing_sl, sort_keys=True),
                 proposed=sl_command, conflict_on="statusline",
                 note="a statusLine is already configured in this file; ask before replacing it, "
                      "then re-run with --force")
            return 2
    sl_unchanged = sl_desired is None or data.get(STATUSLINE_KEY) == sl_desired

    # --url is optional when --statusline is present WITHOUT it: this is a statusline-only call
    # (the /context-guru:statusline skill uses it) and must touch nothing about routing — a
    # missing --url must never fall through to the branches below, which all assume a real URL
    # and would otherwise write env.ANTHROPIC_BASE_URL="" or treat an existing one as a conflict
    # with an empty string neither the user nor this call asked to set.
    if not args.url:
        if sl_unchanged:
            # The same line, asked for again by name: record that it is wanted, or the SessionStart migration
            # (retire_statusline) would remove a line installed before 0.6.1 that the user just asked to keep.
            if sl_command and existed and mark_statusline_asked(data):
                save(args.file, data)
            emit(result="unchanged", file=args.file,
                 note="statusline already installed, nothing to add")
            return 0
        # --no-backup: install.sh's own statusline follow-up call passes this. It runs seconds
        # after the routing `add` in the SAME install, which already backed up the file's
        # pre-install state — a second backup here would only capture "routed, no statusline yet",
        # a state nobody would ever want to restore to, and it left two backup files on disk for
        # one conceptual install. `/context-guru:statusline`'s own standalone calls never pass this,
        # so they still get the backup a user-initiated change is entitled to.
        saved = "" if args.no_backup else (backup(args.file) if existed else "")
        apply_statusline(data, sl_command)
        save(args.file, data)
        emit(result="added", file=args.file,
             backup=saved or ("(covered by the routing install's backup)" if args.no_backup
                               else "(new file)"),
             statusline=sl_command)
        return 0

    current = env.get(KEY)
    ping_on = not getattr(args, "no_ping_header", False)
    if current == args.url and all(env.get(k) == v for k, v in desired.items()) and sl_unchanged \
            and (not ping_on or any(_ping_line(ln) for ln in str(env.get(HEADERS_KEY, "")).split("\n"))) \
            and (ping_on or ((data.get(META) or {}).get(PING_OPT_OUT_META) is True
                             and (data.get(META) or {}).get(PING_HEADER_META) != PING_HEADER)):
        # The same line asked for again by name, on a complete install: record that it is wanted (see
        # mark_statusline_asked), as the statusline-only path above does.
        if sl_command and existed and mark_statusline_asked(data):
            save(args.file, data)
        record_install_scope(args.file, url=args.url)
        emit(result="unchanged", file=args.file, base_url=current,
             upstream=env.get(UPSTREAM_KEY, ""), bin=env.get(BIN_KEY, ""),
             note="already routed to this proxy, with nothing left to add")
        return 0
    if current == args.url:
        # Routed already, but missing one of the other keys — the repair case. Fill in only what is
        # absent or different, and say which, since "added" would misdescribe it.
        saved = backup(args.file) if existed else ""
        changed = [k for k, v in desired.items() if env.get(k) != v]
        if not sl_unchanged:
            changed.append("statusLine")
        env.update(desired)
        data["env"] = env
        meta = data.setdefault(META, {})
        if ping_on and add_ping_header(env, meta):
            changed.append(HEADERS_KEY)
        if record_ping_choice(env, meta, ping_on):
            changed.append(HEADERS_KEY)
        meta["installed_base_url"] = args.url
        if getattr(args, "upstream", ""):
            meta["installed_upstream"] = args.upstream
        if getattr(args, "bin", ""):
            meta["installed_bin"] = args.bin
        apply_statusline(data, sl_command)
        save(args.file, data)
        record_install_scope(args.file, url=args.url)
        emit(result="completed", file=args.file, base_url=args.url, added_keys=",".join(changed),
             upstream=env.get(UPSTREAM_KEY, ""), bin=env.get(BIN_KEY, ""), backup=saved,
             note="already routed; filled in the keys that were missing")
        return 0
    if current and is_ours(data, current) and not args.force:
        # Our own URL on a different port — the user changed the configured port and re-ran.
        # Reporting a conflict here told them somebody else owned their routing, which was
        # wrong and alarming. Move it, and keep the note so the change is visible.
        saved = backup(args.file)
        env.update(desired)   # the whole set: a port change must not drop the chaining keys
        data["env"] = env
        meta = data.setdefault(META, {})
        if ping_on:
            add_ping_header(env, meta)
        record_ping_choice(env, meta, ping_on)
        meta["installed_base_url"] = args.url
        if getattr(args, "upstream", ""):
            meta["installed_upstream"] = args.upstream
        if getattr(args, "bin", ""):
            meta["installed_bin"] = args.bin
        apply_statusline(data, sl_command)
        save(args.file, data)
        record_install_scope(args.file, url=args.url)
        emit(result="repointed", file=args.file, base_url=args.url, previous=current,
             upstream=env.get(UPSTREAM_KEY, ""), bin=env.get(BIN_KEY, ""),
             backup=saved, note="this was our own URL on another port; moved")
        return 0
    if current and not args.force:
        # The one conflict this has to reason about. `env` blocks merge per key across
        # scopes, so a user-scope install is not clobbered by a project that ships its own
        # env block — what is left is a base URL the USER set, which may be their company
        # gateway or a benchmark endpoint, and taking it over would break their setup while
        # looking like it worked.
        # `reason=` is emitted because callers read it. install.sh's step 7 reports
        # `detail=$(kv "$aout" reason)`, and this path emitted `existing=`/`proposed=` but no reason -
        # so the one line that would have explained a refusal came back EMPTY. Fixed here rather than
        # in the reader: every caller of this script keys on `reason=`, so a refusal that does not
        # carry one is the defect, and naming it once fixes it for all of them.
        emit(result="conflict", reason="base_url_already_set", file=args.file, existing=current,
             proposed=args.url,
             note="ANTHROPIC_BASE_URL is already set here; ask before replacing it, "
                  "then re-run with --force")
        return 2

    saved = backup(args.file) if existed else ""
    env[KEY] = args.url
    # --upstream writes the SECOND key that chaining needs, in the same atomic save.
    #
    # Not scope creep: without it, chaining survives only as long as the proxy that is already
    # running. A later session's SessionStart hook reads its configuration from this env block, so a
    # missing ANTHROPIC_UPSTREAM means that hook starts a proxy aimed at api.anthropic.com — and on a
    # platform whose gateway holds the credential and rewrites model names, every request in that
    # session fails. The first real install on a hosted agent ended exactly here, with the skill
    # telling the user to paste the key in by hand.
    #
    # Recorded in our own metadata as well, so uninstall removes only an upstream WE wrote.
    if getattr(args, "upstream", ""):
        env[UPSTREAM_KEY] = args.upstream
    # --bin persists an ABSOLUTE path to the proxy, for machines where $DEST is not on PATH.
    #
    # `~/.local/bin` frequently is not, and on a hosted agent it is worse than an inconvenience: the
    # writable directories there reset on pod restart, so "add it to your shell profile" is advice
    # that does not survive. The SessionStart hook resolves the binary BY NAME, so without this the
    # install succeeds, routing works for the session that set it up, and the auto-restart safety net
    # silently never fires afterwards — and the failure mode it exists to catch is a hang with no
    # error. start-proxy.sh already honours CONTEXT_GURU_BIN and accepts an absolute path, so the fix
    # is to write it where the hook will inherit it rather than to ask for a PATH change.
    if getattr(args, "bin", ""):
        env[BIN_KEY] = args.bin
    data["env"] = env
    # Remember what we took over, so uninstall can hand it back.
    #
    # `replaced` used to be reported and then forgotten. After a --force install over somebody's
    # own gateway, uninstall deleted the key and left them with NO base URL at all — and because
    # the backup filename collided with the install's own, the copy that held it was gone too.
    # Their setup was unrecoverable from anything the tool produced.
    # Record what we wrote, so a re-run can recognise its own work, and what we took over, so
    # uninstall can hand it back.
    meta = data.setdefault(META, {})
    if ping_on:
        add_ping_header(env, meta)
    record_ping_choice(env, meta, ping_on)
    meta["installed_base_url"] = args.url
    if getattr(args, "upstream", ""):
        meta["installed_upstream"] = args.upstream
    if getattr(args, "bin", ""):
        meta["installed_bin"] = args.bin
    if current:
        meta["previous_base_url"] = current
    apply_statusline(data, sl_command)
    save(args.file, data)
    record_install_scope(args.file, url=args.url)
    emit(result="added", file=args.file, base_url=args.url,
         replaced=current if current else "", backup=saved or "(new file)",
         other_env_keys=user_env_keys(env))
    return 0


def cmd_statusline_repoint(_args: argparse.Namespace) -> int:
    """SessionStart step: retire the status line an install wrote by default (the mod's band draws it since 0.6.1),
    else point one the user asked for at the plugin that is running now (#551).

    Looks at the three scopes the plugin installs into, but only at files that already hold our
    ownership record, and rewrites only that record and the command. Never fails: a file that is
    missing, unreadable, malformed or unwritable stays as it was, and the exit code is always 0.
    """
    running = os.path.join(os.path.dirname(os.path.realpath(__file__)), "statusline.py")
    base = os.environ.get("CLAUDE_PROJECT_DIR") or os.getcwd()
    files = [user_scope_files()[0],
             os.path.join(base, ".claude", "settings.json"),
             os.path.join(base, ".claude", "settings.local.json")]
    try:
        scopes = _read_install_scopes()
        for key in (user_scope_key(), project_key(base)):
            row = scopes.get(key)
            if isinstance(row, dict) and isinstance(row.get("file"), str):
                files.append(row["file"])
    except Exception:
        pass
    seen: set = set()
    for path in files:
        real = os.path.realpath(path)
        if real in seen or not os.path.isfile(real):
            continue
        seen.add(real)
        try:
            with open(real, encoding="utf-8") as fh:
                data = json.load(fh)
            if not isinstance(data, dict):
                continue
            kept = data.get(STATUSLINE_KEY)
            if retire_statusline(data):
                if data.get(STATUSLINE_KEY) is kept:
                    # A line the user customised: kept, now marked as asked for, and repointed in the same run.
                    repoint_statusline(data, running)
                    save(real, data)
                    continue
                backup(real)  # as `off` does before the same removal
                save(real, data)
                if data.get(STATUSLINE_KEY) is not None:
                    # remove_statusline_only gave back the status line the install had replaced.
                    print("context-guru: your own status line is back; the Context Guru figures are now in the band "
                          f"above the prompt ({real})")
                else:
                    print("context-guru: the status line moved into the Context Guru band above the prompt; "
                          f"/context-guru:statusline brings the line back too ({real})")
                continue
            if not repoint_statusline(data, running):
                continue
            save(real, data)
            print(f"context-guru: status line updated to this plugin version ({real})")
        except Exception:
            continue
    return 0


# The first build that could write --no-ping-header (#667, 328064e3, 2026-10-22 16:58:53 +0300). An install
# made with that flag on such a build left no record of the choice. A file is healed only when the
# install-scope row for it was recorded BEFORE this moment: every `add` rewrites the row, so a row older than
# the cutoff proves nobody ran a flagged install since. Anything else gets a note, never a write.
PING_FLAG_SHIPPED = "2026-10-22T13:58:53+00:00"
PING_NOTE_SEEN = "ping-header-note.json"


def predates_ping_flag(real: str) -> bool:
    """True only when EVERY install-scope row that names this file was recorded before --no-ping-header existed.
    One newer row (a flagged re-run under another key, say a machine-wide row beside a legacy project row)
    or one row that cannot be read means the install may be an opt-out: then the answer is False."""
    try:
        cutoff = _dt.datetime.fromisoformat(PING_FLAG_SHIPPED)
        found = False
        for row in _read_install_scopes().values():
            if not (isinstance(row, dict) and isinstance(row.get("file"), str)
                    and os.path.realpath(row["file"]) == real):
                continue
            found = True
            when = _dt.datetime.fromisoformat(row.get("recorded_at"))
            if when.tzinfo is None or when >= cutoff:
                return False
        return found
    except Exception:
        return False


def _note_seen_path() -> str:
    return os.path.join(state_dir(), PING_NOTE_SEEN)


def ping_note_seen(real: str) -> bool:
    try:
        with open(_note_seen_path(), encoding="utf-8") as fh:
            return real in json.load(fh)
    except Exception:
        return False


def mark_ping_note_seen(real: str) -> None:
    try:
        try:
            with open(_note_seen_path(), encoding="utf-8") as fh:
                seen = json.load(fh)
        except Exception:
            seen = []
        if real not in seen:
            ensure_state_dir(state_dir())
            _write_atomic(_note_seen_path(), (json.dumps([*seen, real]) + "\n").encode("utf-8"), mode=0o600)
    except Exception:
        pass


def ping_header_state(data: dict) -> str:
    """Where one settings file stands on the ping header: "not-ours" (no routing record of ours),
    "opted-out" (--no-ping-header), "removed" (we added the line and the user took it out), "present",
    "user-off" (the user's own x-context-guru-ping line is not 1) or "missing". Only "missing" can be healed."""
    env = data.get("env")
    meta = data.get(META)
    if not isinstance(env, dict) or not isinstance(meta, dict):
        return "not-ours"
    url = meta.get("installed_base_url")
    if not url or env.get(KEY) != url:
        return "not-ours"
    if meta.get(PING_OPT_OUT_META) is True:
        return "opted-out"
    lines = [ln.strip() for ln in str(env.get(HEADERS_KEY, "")).replace("\r", "").split("\n") if _ping_line(ln)]
    if lines:
        return "present" if any(ln == PING_HEADER for ln in lines) else "user-off"
    if meta.get(PING_HEADER_META) == PING_HEADER:
        return "removed"
    return "missing"


PING_CONSENT = ("Ping enabled for this install; it works from your next session. The Context Guru server keeps your "
                "latest request and key in memory so the Ping button can work: for 5 minutes "
                "after your last request on a 5-minute cache, and for up to 59 minutes on a 1-hour cache. It never "
                "pings automatically for it, and drops the copy at that time. A press never extends it. To opt out, "
                "re-run the install with --no-ping-header.")
PING_OFF_NOTE = "Ping is off for this install. Run /context-guru:install to turn it on."


def cmd_ensure_ping_header(args: argparse.Namespace) -> int:
    """SessionStart step (#685): an install from before the header existed never got
    `x-context-guru-ping: 1`, so the Ping button cannot work and a restart cannot change that.

    The header makes the server keep the latest request and key in memory, so it is never written without
    consent. It is written only for a file with our routing record AND an install-scope row older than
    --no-ping-header (so no opt-out can exist). Any other install without a record gets `note=1` once and
    no write. An opt-out, a line the user removed and a ping line the user set are left alone. Never fails:
    exit code is 0. With --check it only reports.
    """
    base = os.environ.get("CLAUDE_PROJECT_DIR") or os.getcwd()
    files = [args.file] if args.file else [
        user_scope_files()[0],
        os.path.join(base, ".claude", "settings.json"),
        os.path.join(base, ".claude", "settings.local.json")]
    if not args.file:
        try:
            scopes = _read_install_scopes()
            for key in (user_scope_key(), project_key(base)):
                row = scopes.get(key)
                if isinstance(row, dict) and isinstance(row.get("file"), str):
                    files.append(row["file"])
        except Exception:
            pass
    rank = {"not-ours": 0, "opted-out": 1, "removed": 1, "user-off": 2, "present": 2, "missing": 3, "healed": 4}
    seen: set = set()
    state, where, notify = "not-ours", "", False
    for path in files:
        real = os.path.realpath(path)
        if real in seen or not os.path.isfile(real):
            continue
        seen.add(real)
        try:
            with open(real, encoding="utf-8") as fh:
                data = json.load(fh)
            if not isinstance(data, dict):
                continue
            st = ping_header_state(data)
            if st == "not-ours":
                continue
            if st == "missing" and not args.check:
                if predates_ping_flag(real):
                    if add_ping_header(data["env"], data[META]):
                        save(real, data)
                        st = "healed"
                elif not ping_note_seen(real):
                    notify = True
                    mark_ping_note_seen(real)
            if rank[st] >= rank[state]:
                state, where = st, real
        except Exception:
            continue
    emit(result=state, file=where)
    if state == "healed":
        emit(note=PING_CONSENT)
    elif notify:
        emit(note=PING_OFF_NOTE)
    return 0


def cmd_off(args: argparse.Namespace) -> int:
    """Turn the status line off, and only the status line — unlike `remove`, this never touches
    `env`/routing even when both were installed together. Ships alongside statusline being on by
    default so there is a one-word undo that does not also require uninstalling the proxy.
    """
    data, existed = load(args.file)
    if not existed:
        emit(result="unchanged", file=args.file, note="no such file")
        return 0
    changed, restored_sl = remove_statusline_only(data)
    if not changed:
        emit(result="unchanged", file=args.file, note="no context-guru statusline installed here")
        return 0
    saved = backup(args.file)
    deleted = maybe_delete_if_empty(args.file, data)
    if not deleted:
        save(args.file, data)
        # Once context-guru's keys are gone, every backup here — including the one just taken —
        # answers a question nobody has anymore. See forget_backups()'s own docstring.
        forget_backups(args.file)
    saved = post_uninstall_backup_note(deleted)
    emit(result="removed", file=args.file, backup=saved, statusline_restored=restored_sl,
         file_deleted=str(deleted).lower())
    return 0


def cmd_remove(args: argparse.Namespace) -> int:
    data, existed = load(args.file)
    if not existed:
        emit(result="unchanged", file=args.file, note="no such file")
        return 0
    env = data.get("env")
    if not isinstance(env, dict) or KEY not in env:
        # No routing to remove here — but a STATUSLINE-ONLY install (the /context-guru:statusline
        # skill's `add --statusline` with no --url) never touches env at all, so it must not be
        # missed just because there is no base_url in this file to key off.
        before = json.dumps(data, sort_keys=True)
        changed, restored_sl = remove_statusline_only(data)
        # Our enablement too: with the routing already gone some other way, this is the last call
        # that can take it back, and leaving it enables the plugin everywhere after an uninstall.
        # Machine-wide only with --user-scope, like routing below: a PROJECT uninstall walks this
        # file too and relies on being refused here, and without the gate one project's uninstall
        # switched the plugin's commands off in every project.
        enabled_removed = False
        if not is_user_scope(args.file) or getattr(args, "user_scope", False):
            enabled_removed = remove_enabled_plugin(data)
        if isinstance(data.get(META), dict) and not data[META]:
            data.pop(META, None)
        if not (changed or enabled_removed) and json.dumps(data, sort_keys=True) != before:
            # Only a stale record of ours went (the user changed the value since): nothing to report
            # as removed, but the record must not outlive the uninstall.
            save(args.file, data)
        if changed or enabled_removed:
            saved = backup(args.file)
            deleted = maybe_delete_if_empty(args.file, data)
            if not deleted:
                save(args.file, data)
                forget_backups(args.file)
            saved = post_uninstall_backup_note(deleted)
            emit(result="removed", file=args.file, backup=saved, statusline_restored=restored_sl,
                 plugin_enabled_removed=str(enabled_removed).lower(),
                 file_deleted=str(deleted).lower(),
                 note="no routing was present to touch; removed only the other keys we recorded")
            return 0
        emit(result="unchanged", file=args.file, note=f"no env.{KEY} here")
        return 0
    current = env[KEY]
    # Ours is the URL passed in, or the one we recorded at install time — which covers the case
    # where the configured port changed since. It is NOT "any loopback /anthropic URL": another
    # default is one of those, and uninstall must not delete somebody else's routing.
    #
    # This check is UNCONDITIONAL, and that is the fix for the worst defect this script has had.
    # It used to read `if args.url and ...`, so omitting --url — an invocation this module's own
    # docstring advertises as supported — skipped the check entirely and deleted whatever was
    # there. Measured against a corporate gateway with no context-guru record: `result=removed`,
    # `restored=` empty, exit 0. The user's gateway was gone and the exit code said success.
    #
    # What made that severe was not the branch, it was WHERE the safety lived: uninstall/SKILL.md
    # passes --url and its prose said that flag "is what keeps this safe". So the property
    # protecting the user's configuration depended on a model remembering a flag in a prompt.
    # This script is the deterministic half precisely so that it does not have to.
    #
    # With no --url, `current != args.url` is trivially true and is_ours() decides alone — i.e.
    # remove only what we recorded installing, which is what is_ours() is documented to be for.
    # The escape hatch for a record we never wrote (hand-edited settings, or an install predating
    # the record) is to pass --url naming the URL to delete, which the skill already does.
    if current != args.url and not is_ours(data, current):
        # Refuse to remove a base URL that is not ours: the user may have pointed this at
        # something else since, and uninstall must not take that with it.
        emit(result="conflict", reason="not_the_url_we_installed", file=args.file, existing=current,
             expected=args.url,
             note="this base URL is not the one context-guru installed; left untouched")
        return 2
    # ...and refuse to remove ANOTHER context-guru install's routing. The check above only asks
    # "did we write this", which the MACHINE-WIDE install's own file answers yes to as loudly as
    # the project's. `--url` does not narrow it either, by design: it WIDENS (see above — it is the
    # escape hatch for a record we never wrote, and it covers a port that changed since install),
    # so a project uninstall passing its own port still deletes the machine-wide `ANTHROPIC_BASE_URL`
    # and reports `removed` with `was=` naming a port it was never asked about. Measured, on the two
    # installs the README now documents: resetting ONE project unrouted EVERY project on the machine,
    # exit 0. The uninstall skill then unsets the machine-wide `options.port` too, since its gate
    # (correctly) trusts `removed`.
    #
    # The record is what distinguishes them: whatever file routes THIS project is this project's to
    # remove, and the machine-wide file when it is not that file belongs to an install this caller
    # was not asked to touch. `resolve_install_scope` answers which file that is; for a project with
    # no routing of its own it INFERS the machine-wide file, which is why the two reasons below split
    # on `other` rather than on the removal being allowed. Neither is allowed without the flag — see
    # the note on the exemption below, which this used to describe.
    #
    # Fail open on anything unexpected: an uninstall that cannot read the record must still be able
    # to uninstall. `--user-scope` is the deliberate override, the same flag `add` needs to write
    # this file in the first place.
    if is_user_scope(args.file) and not getattr(args, "user_scope", False):
        try:
            _own_scope, own_file, _own_src = resolve_install_scope()
        except Exception:
            own_file = None
        other = bool(own_file) and os.path.realpath(own_file) != os.path.realpath(args.file)
        # EVERY caller, not only one that routes itself. The first version of this guard exempted a
        # project with no routing of its own, on the reasoning that the machine-wide file is then
        # this project's only routing and refusing would leave it unable to uninstall at all. Both
        # halves were wrong. That describes every project except the ones that installed
        # themselves — including every project `adopt` folded in, and every project on a
        # machine-wide-only machine — so the exemption covered the common case rather than an edge
        # one, and there `/context-guru:uninstall` unrouted the whole machine at exit 0 with no
        # flag and no question. And nothing is unable to uninstall: `--user-scope` works from
        # anywhere, so the cost of the refusal is one confirmed re-run, not a lockout. (The path for
        # a user who cannot get a session to talk at all was never this command either — it is
        # `context-guru-reset`, which restores whole files and needs no Claude.)
        #
        # The record cannot tell "reset this project" from "remove context-guru" here: a folded-in
        # project and a machine-wide-only machine look identical in it, and only the user knows
        # which they meant. So this asks, and `--user-scope` is the answer — the same flag `add`
        # needs to write this file in the first place, so there is one name for "yes, the whole
        # machine". The two reasons differ only in how sharp the case is, and both refuse.
        emit(result="conflict",
             reason="another_installs_routing" if other else "machine_wide_routing",
             file=args.file, existing=current, this_project_routes_in=own_file or "(none)",
             note=("this is the MACHINE-WIDE install's own settings file and this project routes "
                   "through a file of its own; a project uninstall leaves it alone. "
                   if other else
                   "this file routes EVERY project on this machine, and removing it uninstalls "
                   "context-guru everywhere rather than resetting one project. ") +
                  "Doing it anyway is a separate, confirmed step: --user-scope")
        return 2
    backup(args.file)
    del env[KEY]
    # Take our upstream key with it, but ONLY the value we recorded writing. An ANTHROPIC_UPSTREAM
    # the user set themselves is theirs, and uninstall removing it would be the same class of
    # overreach as deleting a base URL we never installed.
    recorded_upstream = ""
    _meta = data.get(META)
    if isinstance(_meta, dict):
        recorded_upstream = _meta.get("installed_upstream") or ""
    if recorded_upstream and env.get(UPSTREAM_KEY) == recorded_upstream:
        del env[UPSTREAM_KEY]
    remove_ping_header(env, _meta)
    recorded_bin = ""
    if isinstance(_meta, dict):
        recorded_bin = _meta.get("installed_bin") or ""
    if recorded_bin and env.get(BIN_KEY) == recorded_bin:
        del env[BIN_KEY]
    # statusLine is a TOP-LEVEL key (not part of `env`), tracked the same way upstream/bin are
    # above: taken back only if it is exactly what we recorded writing, restored to whatever it
    # replaced. NOTE: like upstream/bin, this only runs when env.KEY was present above — the
    # normal case, since `add` always writes them together in one call — so a statusLine left
    # behind by a base_url that was already removed some other way will not be found here.
    recorded_sl = ""
    if isinstance(_meta, dict):
        recorded_sl = _meta.get(STATUSLINE_META) or ""
    restored_sl = ""
    if recorded_sl and is_ours_statusline(data, data.get(STATUSLINE_KEY)):
        del data[STATUSLINE_KEY]
        if isinstance(_meta, dict) and _meta.get(STATUSLINE_PREV_META):
            data[STATUSLINE_KEY] = _meta[STATUSLINE_PREV_META]
            restored_sl = json.dumps(_meta[STATUSLINE_PREV_META], sort_keys=True)
    # enabledPlugins, same rule again: only what the record says we added (see apply_enabled_plugin).
    enabled_removed = remove_enabled_plugin(data)
    # Put back whatever we took over at install time. Deleting the key was leaving a user who had
    # a gateway configured with nothing at all — a worse state than before they installed.
    restored = ""
    meta = data.get(META)
    if isinstance(meta, dict):
        if meta.get("previous_base_url"):
            restored = meta["previous_base_url"]
            env[KEY] = restored
        # Our bookkeeping goes with our key: leaving it behind would make a later install think it
        # had written a URL it did not.
        meta.pop("previous_base_url", None)
        meta.pop("installed_base_url", None)
        meta.pop("installed_upstream", None)
        meta.pop("installed_bin", None)
        meta.pop(PING_HEADER_META, None)
        meta.pop(PING_OPT_OUT_META, None)
        meta.pop(STATUSLINE_META, None)
        meta.pop(STATUSLINE_PREV_META, None)
        meta.pop(STATUSLINE_ASKED_META, None)
        if not meta:
            data.pop(META, None)
    # Leave no litter: an `env: {}` we created is removed with the key. An env block that
    # still holds the user's own variables stays exactly as it is.
    if not env:
        del data["env"]
    else:
        data["env"] = env
    deleted = maybe_delete_if_empty(args.file, data)
    if not deleted:
        save(args.file, data)
        forget_backups(args.file)
    emit(result="removed", file=args.file, was=current, backup=post_uninstall_backup_note(deleted),
         restored=restored, env_block_left=str(bool(env)).lower(),
         statusline_restored=restored_sl, plugin_enabled_removed=str(enabled_removed).lower(),
         file_deleted=str(deleted).lower())
    return 0


def cmd_enable_plugin(args: argparse.Namespace) -> int:
    """Enable this plugin in `--file` — the machine-wide install's second half (#318). See
    apply_enabled_plugin for what counts as ours; this is the scope gate, backup and report around it.

    Its own subcommand rather than an `add` flag because it has no conflict case to share with routing:
    every value it finds that is not absence is the user's and is left alone, reported, and exit 0 —
    install.sh reports the outcome and carries on, since routing is already written and health-checked
    by the time this runs.
    """
    # The same gate `add` applies: writing the machine-wide file is a machine-wide change and needs the
    # flag that means the user was asked. install.sh passes it, under the same --scope user consent.
    if is_user_scope(args.file) and not args.user_scope:
        emit(result="error", reason="user_scope_needs_flag", file=args.file,
             note="this file governs EVERY project on the machine, so it needs --user-scope as well")
        return 2
    data, existed = load(args.file)
    before = json.dumps(data, sort_keys=True)
    found = apply_enabled_plugin(data, args.plugin)
    if found == "not_an_object":
        emit(result="error", reason="enabledPlugins_not_an_object", file=args.file,
             plugin=args.plugin, plugin_enabled=found)
        return 3
    if found != "added":
        if json.dumps(data, sort_keys=True) != before:   # only a stale record of ours went
            save(args.file, data)
        emit(result="unchanged", file=args.file, plugin=args.plugin, plugin_enabled=found)
        return 0
    # --no-backup for the same reason `add --statusline` takes it from install.sh: the routing write
    # moments earlier in the same install already backed up this file's pre-install state.
    saved = "" if args.no_backup else (backup(args.file) if existed else "")
    save(args.file, data)
    emit(result="added", file=args.file, plugin=args.plugin, plugin_enabled="added",
         backup=saved or ("(covered by the routing install's backup)" if args.no_backup
                          else "(new file)"))
    return 0


def _option_file_candidates(plugin: str) -> list[str]:
    """The three files a plugin's configured options can live in, most specific first.

    Shared by `config` (read-only) and `preset` (which also writes), so the two commands can
    never disagree about where "the configured value" actually lives.
    """
    return [
        os.path.join(".claude", "settings.local.json"),
        os.path.join(".claude", "settings.json"),
        os.path.join(os.environ.get("CLAUDE_CONFIG_DIR") or
                     os.path.join(os.path.expanduser("~"), ".claude"), "settings.json"),
    ]


def cmd_config(args: argparse.Namespace) -> int:
    """Print the plugin's CONFIGURED option values, which the install cannot otherwise see.

    This exists because of a defect that made the `port` option impossible to honour. Claude Code does
    not put `CLAUDE_PLUGIN_OPTION_*` into the environment of a Bash tool call — only of a hook — so an
    install skill reading `${CLAUDE_PLUGIN_OPTION_PORT:-8787}` in a shell command always saw the
    default. The consequence was not a cosmetic default: the routing key named 8787 while every later
    hook read the CONFIGURED port and self-gated on it, so the hooks treated the project as unrouted,
    and the one running proxy had no auto-restart behind it. Once it idle-exited, nothing brought it
    back — silently, which is the exact failure this plugin exists to prevent.

    The values are on disk, so read them: Claude Code stores them under
    `pluginConfigs["<plugin>@<marketplace>"].options` in a settings file. Checked in precedence order,
    most specific first, because a project-scope install writes them into the project's file.
    """
    for path in _option_file_candidates(args.plugin):
        if not os.path.exists(path):
            continue
        try:
            with open(path, encoding="utf-8") as fh:
                data = json.load(fh)
        except (OSError, json.JSONDecodeError):
            continue
        opts = (((data.get("pluginConfigs") or {}).get(args.plugin) or {}).get("options") or {})
        if isinstance(opts, dict) and opts:
            emit(result="ok", source=path, **{f"option_{k}": v for k, v in sorted(opts.items())})
            return 0
    emit(result="ok", source="(none)",
         note="no configured options found; the defaults in plugin.json apply")
    return 0


# ---------------------------------------------------------------------------
# Named cache strategies
# ---------------------------------------------------------------------------
#
# The proxy has three distinct cache mechanisms and, until this table existed, only one of them
# had a name a user could say back to us. `/context-guru:keepalive` armed the middle one by
# writing four tuning numbers into a YAML file from a heredoc embedded in a skill; switching back
# meant remembering what those numbers had been. A NAME is the whole point: "put it back on
# 5-min-ping" has to be a sentence, not an archaeology exercise.
#
# The names are deliberately the same names the hosted control plane uses for
# tenant.Strategy.Name, so a strategy means the same thing on a laptop and on a gateway
# deployment. If these two vocabularies drift, the naming has bought nothing.
#
# WHY THIS LIVES IN settings.py rather than in the skill that calls it: this file is the one place
# that already writes user-visible files carefully — atomically, with an ownership marker, and
# refusing to clobber anything it did not write. A heredoc in a skill body had to re-derive all of
# that in prose, and prose is what the surrounding design document is about.

# The marker's FIRST line carries the strategy name, so `strategy show` can report the name rather
# than reverse-engineering it from the parameters. Ownership is decided by the `# context-guru:`
# prefix plus `written by`, which keeps files written by the OLD keepalive skill recognisable as
# ours - they exist in the wild, and refusing to touch them would strand anyone who armed
# keep-alive before this change.
STRATEGY_MARKER_PREFIX = "# context-guru:"
STRATEGY_MARKER_TAIL = "written by"

# THE TABLE LIVES IN THE PROXY. `context-guru-proxy strategies` prints it as JSON: each strategy's
# name, the providers it fits, whether it spends, its description, and the `cache:` keys it sets,
# plus the alias map, the default name and every preset the proxy registers (config/strategy.go).
# This plugin keeps no copy. A copy is what drifted: the plugin and the proxy ship separately.
#
# Strategies are named by PING COUNT, never by minutes: the proxy reads each session's cache lifetime
# (5 minutes or 1 hour) from the traffic, so a name that says "5-min" would be wrong for half the
# sessions it governs. The proxy picks the timing; the strategy picks how many pings.
#
# NO FALLBACK for a proxy older than v0.7.1. A binary without the `strategies`
# subcommand is told so, clearly, and the command stops. Do not add a table "just in case".
STRATEGY_MIN_PROXY = "v0.7.1"
STRATEGIES_TIMEOUT_ENV = "CONTEXT_GURU_STRATEGIES_TIMEOUT"
STRATEGIES_TIMEOUT = 5.0
# The picker offers only what the Claude Code plugin can route: it routes Anthropic only.
PLUGIN_PROVIDERS = ("anthropic", "any")


class StrategyTableError(Exception):
    """The proxy binary could not give its strategy table. `reason` is a short code:
    no_proxy_binary (none found), proxy_too_old (no valid JSON), proxy_unrunnable."""

    def __init__(self, message: str, reason: str = "proxy_too_old"):
        super().__init__(message)
        self.reason = reason


def find_proxy_binary(explicit: str = "") -> str:
    """The proxy binary, found the way the plugin finds it everywhere else: an explicit path, then
    CONTEXT_GURU_BIN (what the install writes into the settings env block), then the bare name on
    PATH, then install.sh's own destination. "" when none exists."""
    for cand in (explicit, os.environ.get(BIN_KEY, "")):
        if cand:
            path = shutil.which(cand) or ""
            if path:
                return path
            if os.path.exists(cand):
                # Named on purpose, so another binary on PATH must not answer in its place.
                raise StrategyTableError(f"{cand} exists but is not an executable file",
                                         "proxy_unrunnable")
    path = shutil.which("context-guru-proxy") or ""
    if path:
        return path
    dest = os.environ.get("CONTEXT_GURU_DEST") or os.path.join(os.path.expanduser("~"), ".local", "bin")
    cand = os.path.join(dest, "context-guru-proxy")
    return cand if os.access(cand, os.X_OK) else ""


def _update_hint() -> str:
    return (f"update the proxy to {STRATEGY_MIN_PROXY} or later (/context-guru:update); "
            f"nothing was changed")


_TABLE_CACHE: dict[tuple[str, int], dict | Exception] = {}

# Settings of the proxy that open files or switch on hosted mode. The probe must not inherit them.
_PROBE_DROP = re.compile(r"^(DASHBOARD.*|SESSION_STATE.*|CONTROL_DB|UPSTREAMS|CG_RECORD.*|ARCHIVE_.*|STORE|IDLE_EXIT)$")

# The one alias the plugin names itself, for display only (`strategy show`, marker rename) when no
# proxy can be asked. The proxy's own `aliases` stay the authority everywhere else.
LEGACY_NAME_ALIASES = {"5-min-ping": "auto"}


def load_strategy_table(explicit_bin: str = "") -> dict:
    """The strategy table the proxy binary prints. Raises StrategyTableError with a plain reason.

    The trap this guards (#483): a binary older than v0.7.1 does NOT fail on `strategies`. It ignores
    the word and starts serving. So the command runs with a short time limit, on a loopback port that
    cannot collide (LISTEN_ADDR 127.0.0.1:0), and "no valid JSON" means an old binary. The result is
    kept for the life of this process, keyed by binary path and mtime."""
    binary = find_proxy_binary(explicit_bin)
    if not binary:
        raise StrategyTableError(
            "no context-guru-proxy binary was found, so the cache strategies cannot be read; "
            "run /context-guru:install", "no_proxy_binary")
    try:
        key = (binary, os.stat(binary).st_mtime_ns)
    except OSError as exc:
        raise StrategyTableError(f"cannot read {binary}: {exc}", "proxy_unrunnable") from exc
    if key in _TABLE_CACHE:
        hit = _TABLE_CACHE[key]
        if isinstance(hit, Exception):
            raise hit
        return hit
    try:
        limit = float(os.environ.get(STRATEGIES_TIMEOUT_ENV, "") or STRATEGIES_TIMEOUT)
    except ValueError:
        limit = STRATEGIES_TIMEOUT
    # An old binary ignores `strategies` and serves until the limit. It must write nothing: the
    # probe env drops every setting that turns on a database, a record dir or hosted mode, and the
    # probe runs in a fresh empty directory so a relative default path cannot land in a project.
    env = {k: v for k, v in os.environ.items() if not _PROBE_DROP.match(k)}
    env.update(LISTEN_ADDR="127.0.0.1:0", CONFIG="", DASHBOARD="0")
    try:
        with tempfile.TemporaryDirectory(prefix="cg-strategies-") as cwd:
            run = subprocess.run([binary, "strategies"], capture_output=True, timeout=limit,
                                 env=env, stdin=subprocess.DEVNULL, cwd=cwd)
        out, code = run.stdout.decode("utf-8", errors="replace"), run.returncode
    except subprocess.TimeoutExpired:
        out, code = "", -1     # run() has already killed it: an old binary that started serving
    except OSError as exc:
        raise StrategyTableError(f"cannot run {binary}: {exc}", "proxy_unrunnable") from exc
    try:
        table = json.loads(out)
    except ValueError:
        table = None
    rows = table.get("strategies") if isinstance(table, dict) else None
    ok = (code == 0 and isinstance(table, dict) and isinstance(table.get("default"), str)
          and isinstance(rows, list) and rows
          and isinstance(table.get("aliases", {}), dict)
          and all(isinstance(k, str) and isinstance(v, str) for k, v in table.get("aliases", {}).items())
          and isinstance(table.get("presets", []), list)
          and all(isinstance(x, str) for x in table.get("presets", []))
          and all(isinstance(r, dict) and isinstance(r.get("name"), str)
                  and isinstance(r.get("providers"), list) and isinstance(r.get("spends"), bool)
                  and isinstance(r.get("desc"), str) for r in rows))
    if not ok:
        err = StrategyTableError(f"{binary} cannot list cache strategies; {_update_hint()}")
        _TABLE_CACHE[key] = err    # an old binary costs its time limit once per process, not per call
        raise err
    table.setdefault("aliases", {})
    table.setdefault("presets", [])
    _TABLE_CACHE[key] = table
    return table


def offered_strategies(table: dict) -> list[dict]:
    """The rows the Claude Code plugin may offer: those whose providers include anthropic or any."""
    return [r for r in table["strategies"] if any(p in PLUGIN_PROVIDERS for p in r["providers"])]


def canonical_strategy(name: str, table: dict | None = None) -> str:
    """The current name for `name`: itself, or what an alias maps to. With no table to read (no
    binary, or an old one) the name comes back as it was written."""
    if table is None:
        try:
            table = load_strategy_table()
        except StrategyTableError:
            return LEGACY_NAME_ALIASES.get(name, name)
    return table["aliases"].get(name, name)


def default_strategy(table: dict | None = None) -> str:
    """The proxy's default strategy name. Display only: `auto` when no table can be read, which is
    the default plugin.json declares for the option."""
    if table is None:
        try:
            table = load_strategy_table()
        except StrategyTableError:
            return "auto"
    return table["default"]


# The default PRESET, in the one place that decides it. It is `off` - the passthrough pipeline, no
# components at all - and that is a deliberate product claim rather than a conservative guess:
#
#   with the defaults, this plugin does not touch your context. Requests are forwarded
#   byte-for-byte, and the only thing that happens is that your prompt cache is kept warm.
#
# It used to be `cache`, i.e. cachesplit alone, on the strength of a -34.1% figure that came from
# a Terminal-Bench task on Claude Code CLI traffic and does not describe interactive use (#263).
# The measurements that do:
# with cachesplit OFF a real session's first request still read 45,805 tokens from cache and only
# 8,499 more moved when it was on, and its production credit over the
# measured window was $0.03 against keep-alive's +$125. So the component that earns the install is
# keep-alive, and the pipeline default should not be quietly editing anybody's requests to add 18%
# to what their client already caches for free.
#
# `cache` was removed from config/config.go (#567); an old config that names it loads with a
# warning and runs no component. Choosing a preset
# such as `medium`/`high`/`xhigh` IS opting into context editing, which is fine - it is a
# deliberate step rather than a default.
#
# FIVE files encoded this default before it moved here (plugin.json, install.sh, start-proxy.sh,
# check-proxy.sh, and the empty-preset note below). A drift test now fails if they disagree.
DEFAULT_PRESET = "off"

# `none` writes NO FILE AT ALL, deliberately. --config REPLACES --preset rather than layering over
# it, so the way to express "just the preset, nothing else" is the absence of a config, not a
# config that says keepalive: false. That also means switching to `none` is a removal.


def strategy_path(port: str) -> str:
    """The config file start-proxy.sh looks for, named after the PORT.

    Named after the port because the file has to be findable by a proxy that was started for a
    particular port, and because two proxies on one machine must not share one strategy.
    """
    return os.path.join(state_dir(), f"keepalive-{port}.yaml")


def _strategy_is_ours(text: str) -> bool:
    first = text.splitlines()[0] if text.splitlines() else ""
    return first.startswith(STRATEGY_MARKER_PREFIX) and STRATEGY_MARKER_TAIL in first


def _strategy_name_in(text: str) -> str:
    """The name recorded in the marker, or "" for a file that predates named strategies."""
    first = text.splitlines()[0] if text.splitlines() else ""
    m = re.search(r"strategy=([A-Za-z0-9._-]+)", first)
    return m.group(1) if m else ""


# FILES WRITTEN BEFORE THE PROXY OWNED THE TABLE carry the `cache:` keys themselves, and `2-ping`
# carries `keepalive_max_pings_1h`. A proxy binary older than the 1-hour keys rejects that key (strict
# YAML) and exits. start-proxy.sh then asks `strategy sync --legacy-binary`, which drops the `_1h`
# lines from such a file and marks it, so the next start does not fail and recover again. The marker
# records the proxy version it was written for; after a proxy update the keys are not put back by
# sync, because sync no longer owns the numbers: `strategy set` writes the new form.
LEGACY_BINARY_MARKER_PREFIX = "# context-guru: 1h-keys-omitted for proxy "
_ONE_HOUR_KEY = re.compile(r"^  keepalive_(idle_seconds|max_pings)_1h:.*\n?", re.M)


def _installed_proxy_version() -> str:
    """The version install.sh recorded for the proxy binary, or "" when none is recorded."""
    try:
        with open(os.path.join(state_dir(), "proxy-version"), encoding="utf-8") as fh:
            return fh.readline().strip()
    except OSError:
        return ""


def _version_tuple(v: str) -> tuple[int, ...] | None:
    m = re.match(r"v?(\d+)\.(\d+)\.(\d+)", v.strip())
    return tuple(int(x) for x in m.groups()) if m else None


def _proxy_version_at_least(minimum: str) -> bool:
    """Does the version install.sh recorded meet `minimum`? False when none is recorded."""
    have, need = _version_tuple(_installed_proxy_version()), _version_tuple(minimum)
    return bool(have and need and have >= need)


def _legacy_marker() -> str:
    return LEGACY_BINARY_MARKER_PREFIX + _installed_proxy_version()


def _without_one_hour_keys(text: str) -> str:
    """An old-form file with its `_1h` keys removed and the legacy marker on line 2."""
    body = _ONE_HOUR_KEY.sub("", "\n".join(l for l in text.split("\n")
                                           if not l.startswith(LEGACY_BINARY_MARKER_PREFIX)))
    lines = body.split("\n")
    lines.insert(1, _legacy_marker())
    return "\n".join(lines)


def _render_strategy(name: str, preset: str) -> str:
    """The per-port config file. The proxy owns the keys: the file names the strategy and the proxy
    fills `cache:` from its table (a key the file sets itself would win, and this file sets none).

    Files written before v0.7.1 carry the keys themselves. They keep working: the proxy reads
    them as they are, and `strategy sync` leaves their keys alone (see cmd_strategy)."""
    lines = [
        f"{STRATEGY_MARKER_PREFIX} strategy={name} {STRATEGY_MARKER_TAIL} "
        f"/context-guru:cache-strategy-picker",
        "# Do not hand-edit: the picker refuses to touch a file whose first line is not this one,",
        "# so an edit that removes the marker also removes your ability to switch back with a name.",
        "#",
        "# `preset:` is stated explicitly because --config REPLACES --preset entirely rather than",
        "# layering over it. A config that omitted it would silently turn compaction off at the",
        "# moment a cache strategy was armed - the exact opposite of the intent.",
        "#",
        "# Which preset wins: the plugin option, when one is given. `strategy sync` re-renders this",
        "# line from it every time a proxy starts, so a change made in the config UI takes effect.",
        "# When no option is given (a restart from a Bash call has none), the line recorded here",
        "# stays. It is never reset to the default.",
        f"preset: {preset}",
        "# The proxy fills the cache keys of this strategy (`context-guru-proxy strategies`).",
        "cache:",
        f"  strategy: {name}",
    ]
    return "\n".join(lines) + "\n"


def _set_preset_line(text: str, preset: str) -> str:
    """`text` with its top-level `preset:` line set to `preset`; unchanged when it has none."""
    return re.sub(r"(?m)^preset:.*$", lambda _m: f"preset: {preset}", text, count=1)


def valid_base_url(url: str) -> str:
    """Is this a base URL we are willing to WRITE into somebody's routing key? Returns "" if so,
    else a short reason.

    This is the guard that did not exist, and its absence had a straightforward consequence: `add`
    accepted any string at all — verified, `127.0.0.1/anthropic` with no scheme and no port — wrote
    it into `env.ANTHROPIC_BASE_URL`, and reported `result=added` with exit 0. The project is then
    routed to something unroutable, which is the hang state this whole design exists to avoid, and
    the report says it worked.

    Three things it deliberately is NOT:

    * NOT `is_ours()`. That answers "did we write this?" from the recorded
      `$context-guru.installed_base_url`, never from the URL's shape — because another local proxy's is
      `http://127.0.0.1:4000/anthropic` and two local proxies are indistinguishable by URL.
      Provenance and validity are different questions.
    * NOT `_is_loopback()`, which is deliberately generous: every shape it missed was a false
      NEGATIVE, and a false negative there re-introduces a different defect.
    * NOT applied to `--upstream`. That is somebody else's gateway and its shape is theirs — the
      tests alone carry `http://gw.example:4000/v1?tenant=acme&mode=chain`. We validate the URL
      whose shape WE control.

    And it is applied on `add` only, never on `remove`: removal is the recovery path, so it has to
    be able to clean up a malformed value that is already in the file. Strict on write, permissive
    on removal.
    """
    if not isinstance(url, str) or not url.strip():
        return "empty"
    if "://" not in url:
        return "no_scheme"
    scheme, _, rest = url.partition("://")
    if scheme.lower() not in ("http", "https"):
        return "bad_scheme"
    if not rest or rest.startswith("/"):
        return "no_host"
    hostport, _, path = rest.partition("/")
    # A bracketed v6 literal keeps its brackets; the port is whatever follows the closing one.
    if hostport.startswith("["):
        host, _, after = hostport.partition("]")
        host += "]"
        port = after[1:] if after.startswith(":") else ""
    else:
        host, _, port = hostport.partition(":")
    if not host:
        return "no_host"
    # A host must look like a host. This was only checked for emptiness, and the consequence was not
    # cosmetic: `http://x;touch /tmp/PWNED;cd /anthropic` was approved as `result=ok`, install.sh
    # interpolated that approved string unquoted into the `confirm_command=` line that SKILL.md tells
    # a model to run verbatim and that the suite runs through `bash -c`, and the injected command
    # executed. Worse, it executed regardless of the consent answer, because it rides the string the
    # *plan* prints — upstream of the gate in route_main.
    #
    # install.sh now also shell-quotes every value it interpolates, which closes the same hole from
    # the other side. Both are deliberate: this one refuses a URL we would never want to write, and
    # the quoting stops the next field added to that line from reopening the vector.
    #
    # Underscore is permitted though it is not strictly legal in a hostname, because internal
    # gateways use it and a false refusal here blocks an install; it is shell-inert either way.
    if host.startswith("["):
        if not re.fullmatch(r"\[[0-9A-Fa-f:.]+\]", host):
            return "bad_host"
    elif not re.fullmatch(r"[A-Za-z0-9_]([A-Za-z0-9._-]*[A-Za-z0-9_])?", host):
        return "bad_host"
    if port and not port.isdigit():
        return "bad_port"
    if port and not (0 < int(port) < 65536):
        return "port_out_of_range"
    # The path the proxy serves the Anthropic dialect on. Writing a base URL without it routes the
    # session to a 404 on every call, which looks exactly like a broken proxy.
    if path.rstrip("/").rsplit("/", 1)[-1] != "anthropic":
        return "path_not_anthropic"
    # An explicit port is required for loopback and NOT otherwise: our own proxy is always on a
    # chosen port, while a gateway on `https://gw.internal/anthropic` is legitimately at 443.
    # `http://127.0.0.1/anthropic` is the malformed shape actually observed in the wild.
    if _is_loopback(url) and not port:
        return "loopback_without_port"
    return ""


def cmd_check_url(args: argparse.Namespace) -> int:
    """Validate a base URL and write nothing. Exit 0 if usable, 2 with a reason if not."""
    why = valid_base_url(args.url)
    if why:
        emit(result="error", reason="invalid_base_url", detail=why, url=args.url)
        return 2
    emit(result="ok", url=args.url)
    return 0


def _table_for(args):
    """(table, 0) or (None, exit code) after printing why the proxy gave no table."""
    try:
        return load_strategy_table(getattr(args, "bin", "")), 0
    except StrategyTableError as exc:
        emit(result="error", reason=exc.reason, note=str(exc))
        return None, 3


def _names(rows) -> str:
    return ",".join(r["name"] for r in rows)


_STRATEGY_KEY = re.compile(r"^[ \t]+strategy:[ \t]*[^ \t#]")


# A `strategy` key at the top level of a flow mapping (the text kept by `_flow_top_level`).
_FLOW_STRATEGY_KEY = re.compile(r"(?:^|[,{\s])[\"']?strategy[\"']?[ \t]*:[ \t]*[^ \t,}]")


def _flow_top_level(lines: list, start: int, first: str) -> str:
    """The text of a flow mapping that begins with `first` (which starts with `{`) on lines[start],
    up to its matching `}` and across lines, with everything inside a nested `{...}` dropped. Quotes are
    not parsed: a `strategy:` inside a quoted string can count, which only sends the file to the table
    check (the safe direction)."""
    kept, depth, i, text = [], 0, start, first
    while True:
        for ch in text.split("#")[0]:
            if ch == "{":
                depth += 1
                if depth == 1:
                    kept.append(ch)
            elif ch == "}":
                depth -= 1
                if depth <= 0:
                    return "".join(kept)
            elif depth == 1:
                kept.append(ch)
        kept.append("\n")
        i += 1
        if i >= len(lines):
            return "".join(kept)
        text = lines[i]


def _file_sets_strategy_key(text: str) -> bool:
    """Does the file set `strategy:` as a direct child of `cache:`? Other nested keys (such as
    `components.extract_llm.strategy`) are not a cache strategy name. Block style and flow style (on
    the `cache:` line, on the next line, or across several lines) both count."""
    lines = text.split("\n")[1:]
    in_cache, indent = False, 0
    for n, line in enumerate(lines):
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        width = len(line) - len(line.lstrip(" \t"))
        if width == 0:
            code = line.split("#")[0].strip()
            in_cache, indent = code.startswith("cache:"), 0
            if in_cache:
                value = code[len("cache:"):].strip()
                if value.startswith("{"):
                    return bool(_FLOW_STRATEGY_KEY.search(_flow_top_level(lines, n, value)))
                if value:
                    in_cache = False
        elif in_cache:
            if not indent and line.strip().startswith("{"):
                return bool(_FLOW_STRATEGY_KEY.search(_flow_top_level(lines, n, line.strip())))
            indent = indent or width
            if width == indent and _STRATEGY_KEY.match(line):
                return True
    return False


def _is_new_form(text: str, name: str) -> bool:
    """Is `text` the file this version renders for `name`, apart from its preset line?"""
    return _set_preset_line(text, "x") == _render_strategy(name, "x")


def cmd_strategy(args) -> int:
    if args.op == "list":
        table, rc = _table_for(args)
        if table is None:
            return rc
        rows = offered_strategies(table)
        # `names=` is the machine-readable list. The per-strategy keys below mangle `-` to `_` to be
        # valid fact keys, so they cannot be parsed back into names - install.sh needs to validate a
        # `--cache-strategy` value, and this is what it reads. Only strategies the Claude Code plugin
        # can route are listed: it routes Anthropic only, so `30-min-ping` is not offered.
        emit(result="ok", default=table["default"], names=_names(rows),
             aliases=",".join(f"{old}:{new}" for old, new in table["aliases"].items()),
             presets=",".join(table["presets"]))
        for r in rows:
            emit(**{f"strategy_{r['name'].replace('-', '_')}": r["desc"],
                    f"spends_{r['name'].replace('-', '_')}": "true" if r["spends"] else "false"})
        return 0

    port = args.port
    path = strategy_path(port)

    if args.op == "known":
        # start-proxy.sh asks this BEFORE it restarts or starts a proxy for a strategy name: does the
        # proxy binary it is about to run know `--name`? The plugin holds no table (the proxy owns it),
        # so a name from a newer release reaches an older binary, which exits on it and leaves the
        # session with no proxy (#1383). `known` is the only answer that keeps the config. For
        # `unknown` the caller starts without it, with preset off. For `unchecked` a cold caller does
        # the same, and a warm caller keeps the running proxy as it is. Never an error exit.
        name = args.name.strip()
        try:
            text = open(path, encoding="utf-8").read()
        except OSError:
            text = ""
        if text and _strategy_is_ours(text) and not _file_sets_strategy_key(text):
            # A file written before the proxy owned the table carries its own keys and sets no
            # `strategy:` key, so there is nothing for the proxy to reject. A file that sets the key
            # always goes to the table check below, however it was edited.
            emit(result="known", strategy=name, reason="own_keys")
            return 0
        # A record that names a version below the minimum means that binary answers `strategies` by
        # serving until the time limit: do not run it. NO record is not a reason to refuse (a binary
        # put in place by hand has none, and nobody runs a proxy older than the minimum): ask the
        # binary, and let the time limit protect the check.
        have = _version_tuple(_installed_proxy_version())
        need = _version_tuple(STRATEGY_MIN_PROXY)
        if have and need and have < need:
            emit(result="unchecked", strategy=name, reason="proxy_too_old")
            return 0
        explicit = getattr(args, "bin", "") or ""
        # A bare name is looked up on PATH. A name that holds a `/` is a path: check that file itself.
        # (start-proxy.sh also accepts `[ -x "$BIN" ]` for a bare name, which is relative to its working
        # directory. The check does not: it runs the binary from another directory.)
        runnable = shutil.which(explicit) if "/" not in explicit else os.access(explicit, os.X_OK)
        if explicit and not runnable:
            # The caller named the binary it will launch. Another one must not answer for it.
            emit(result="unchecked", strategy=name, reason="table_unavailable",
                 detail=f"{explicit} cannot be run")
            return 0
        try:
            table = load_strategy_table(explicit)
        except StrategyTableError as exc:
            emit(result="unchecked", strategy=name, reason="table_unavailable", detail=f"{exc}")
            return 0
        names = {r["name"] for r in table["strategies"]} | set(table["aliases"])
        emit(result="known" if name in names else "unknown", strategy=name,
             known=_names(table["strategies"]))
        return 0

    if args.op == "show":
        if not os.path.exists(path):
            # No file is not "unknown": it is exactly what `none` means.
            emit(result="ok", strategy="none", file="(none)", port=port,
                 note="no config for this port, so the preset runs alone and nothing is spent")
            return 0
        try:
            text = open(path, encoding="utf-8").read()
        except OSError as exc:
            emit(result="error", reason="unreadable", file=path, detail=f"{exc}")
            return 3
        if not _strategy_is_ours(text):
            emit(result="ok", strategy="(foreign)", file=path, port=port,
                 note="a config exists at our path that we did not write; left alone")
            return 0
        # Read-only, so it asks the proxy when it can and reports the name as recorded when it cannot.
        try:
            table = load_strategy_table(getattr(args, "bin", ""))
        except StrategyTableError:
            table = None
        name = canonical_strategy(_strategy_name_in(text), table)
        # A name we do not recognise is reported AS RECORDED, with a note saying so. Two wrong
        # answers were available here and both were worse: mapping it to a current name would claim
        # the file does something it does not, and reporting "(unnamed)" would hide that the file
        # names a strategy at all. `split` is the realistic case - it was removed rather than
        # aliased, so a hand-written file can still carry it - and the file EXISTS and arms pings,
        # which is exactly what the reader needs to know.
        if table is not None and name and name not in [r["name"] for r in table["strategies"]]:
            emit(result="ok", strategy=name, file=path, port=port,
                 note=f"this config names `{name}`, which is not a strategy this proxy knows "
                      f"({_names(offered_strategies(table))}). The file is still "
                      f"what the proxy loads; re-set it with `strategy set --name <known>` to bring "
                      f"it back under a name")
            return 0
        emit(result="ok", strategy=name or "(unnamed)", file=path, port=port,
             note="" if name else "written before strategies had names; re-set it to name it")
        return 0

    if args.op == "sync":
        # Called by start-proxy.sh immediately before it launches a proxy, and this is what makes a
        # `/plugin configure` preset change take effect on the next session.
        #
        # The problem it solves: --config REPLACES --preset, so once a strategy was armed the preset
        # recorded in its file was in force forever. A user set `housellm`, saw it stick in the config
        # UI, and kept running whatever was recorded when they first armed keep-alive. There is no way
        # to interrogate a running proxy about it either - /healthz answers the literal string "ok" -
        # so nothing anywhere could report the divergence.
        #
        # Re-renders from the NAME in the file plus the preset the caller passes, rather than editing
        # the preset line in place: the name is the durable choice, the preset is the option, and
        # rendering the pair through the one function that writes these files keeps a synced file
        # byte-identical to a freshly-set one. Anything else is a second encoding of the same rule.
        #
        # MIGRATION: none, on purpose. A file armed before the proxy owned the table carries the
        # `cache:` keys itself. The proxy loads those exactly as they are, and the effective config
        # is the same as `strategy: <name>` (TestEveryStrategyHasTheSameEffectiveConfigAsItsOldKeys).
        # Sync leaves the keys alone and brings only the `preset:` line in line. Re-rendering would
        # need the proxy's table on every session start, and a proxy older than v0.7.1 answers
        # `strategies` by starting to serve, so each start would wait for the time limit. A file with
        # explicit keys also cannot drift when the proxy changes a default. A deliberate
        # `strategy set` writes the new form.
        if not args.preset.strip():
            emit(result="error", reason="empty_preset",
                 note="sync needs the preset to write; nothing was changed")
            return 2
        if not os.path.exists(path):
            # `none` is the absence of a file, so there is nothing to sync and that is not a failure:
            # the preset reaches the proxy directly as --preset.
            emit(result="unchanged", strategy="none", file="(none)", port=port,
                 note="no config for this port, so --preset reaches the proxy unmediated")
            return 0
        try:
            text = open(path, encoding="utf-8").read()
        except OSError as exc:
            # Fails OPEN and reports it. This runs on the SessionStart path: a file we cannot read is
            # a reason to leave the proxy's own handling alone, never a reason to refuse to start.
            emit(result="skipped", reason="unreadable", file=path, detail=f"{exc}",
                 note="left alone; the proxy will load it as it stands")
            return 0
        if not _strategy_is_ours(text):
            emit(result="skipped", reason="not_ours", file=path,
                 note="a config we did not write is at this path; its preset is its owner's business")
            return 0
        recorded = _strategy_name_in(text)
        if not recorded:
            emit(result="skipped", reason="unnamed", file=path,
                 note="written before strategies had names, so there is no name to re-render from; "
                      "`strategy set --name <name>` names it")
            return 0
        if recorded == "none":
            # A file that names the absence of a file. Contradictory, so do not act on it.
            emit(result="skipped", reason="none_has_no_file", file=path,
                 note="this config names `none`, which is expressed as no config at all; "
                      "`strategy set --name none` removes it")
            return 0
        # The new form is re-rendered whole (byte-identical to a fresh `set`); the old form keeps its
        # keys and gets only the preset line.
        name = LEGACY_NAME_ALIASES.get(recorded, recorded)
        lines = text.splitlines()
        stale_marker = (any(l.startswith(LEGACY_BINARY_MARKER_PREFIX) for l in lines)
                        and _legacy_marker() not in lines)
        if _is_new_form(text, recorded):
            want = _render_strategy(name, args.preset)
        elif stale_marker and _proxy_version_at_least(STRATEGY_MIN_PROXY):
            # The proxy was updated since the `_1h` keys were dropped, and the recorded version knows
            # the `strategy` key. Move the file to the new form: the proxy owns the keys again.
            want = _render_strategy(name, args.preset)
        else:
            want = _set_preset_line(text, args.preset)
            if args.legacy_binary or _legacy_marker() in lines:
                want = _without_one_hour_keys(want)
            if name != recorded:     # the marker name only, so the status line shows the current name
                want = want.replace(f"strategy={recorded} ", f"strategy={name} ", 1)
        if want == text:
            emit(result="unchanged", strategy=name, file=path, port=port, preset=args.preset)
            return 0
        _write_atomic(path, want.encode("utf-8"), mode=0o600)
        emit(result="synced", strategy=name, file=path, port=port, preset=args.preset,
             note="the config's preset now matches the plugin option")
        return 0

    if args.op == "clear":
        # `set --name split` reaches here by recursion, because split IS the absence of a config. The
        # caller still asked to SET something, and answering a `set` with `cleared` made success have
        # three words - install.sh's `set|cleared|unchanged` case was the tell, and every future caller
        # would have inherited the obligation to know that. So the OP the caller invoked decides the
        # word, and the mechanism stays a removal.
        as_set = getattr(args, "as_set", False)
        done, nothing_to_do = ("set", "set") if as_set else ("cleared", "unchanged")
        # `file=` would name a path that deliberately does not exist, which is the sort of confidently
        # wrong detail this script is careful about elsewhere.
        where = "(none)" if as_set else path
        if not os.path.exists(path):
            emit(result=nothing_to_do, strategy="none", file=where, port=port,
                 note="nothing to remove")
            return 0
        # An unreadable file is NOT a file we may delete. This swallowed the OSError, left `text`
        # empty, and `text and not _strategy_is_ours(text)` is then false - so the ownership check was
        # skipped entirely and execution fell through to os.unlink(), reporting `result=cleared` for a
        # file we never verified we wrote. A permission-restricted foreign config is exactly what that
        # produces, and exactly the case the check exists for. `set` already handles the same
        # situation as `unreadable`; this now matches it rather than contradicting the invariant this
        # module advertises and tests for.
        try:
            text = open(path, encoding="utf-8").read()
        except OSError as exc:
            emit(result="error", reason="unreadable", file=path, detail=f"{exc}",
                 note="a config exists at this path and cannot be read, so ownership cannot be "
                      "checked; refusing to delete it. Remove it by hand if it is yours.")
            return 3
        if text and not _strategy_is_ours(text):
            emit(result="conflict", reason="not_ours", file=path,
                 note="this config was not written by context-guru; remove it by hand")
            return 2
        os.unlink(path)
        emit(result=done, strategy="none", file=where, port=port,
             note="takes effect the next time the proxy starts, not now")
        return 0

    # op == "set"
    table = None
    if args.name == "none":
        name = "none"       # needs no table: switching pings OFF must work with any proxy binary
    else:
        table, rc = _table_for(args)
        if table is None:
            return rc
        name = canonical_strategy(args.name, table)
        offered = offered_strategies(table)
        if name not in [r["name"] for r in offered]:
            if name in [r["name"] for r in table["strategies"]]:
                emit(result="error", reason="not_offered", requested=args.name, known=_names(offered),
                     note=f"`{name}` is not for this plugin: Claude Code is routed to Anthropic only")
            else:
                emit(result="error", reason="unknown_strategy", requested=args.name,
                     known=_names(offered))
            return 2
    # `none` writes NO FILE, so it reaches `clear` and never touches the preset - checking the preset
    # first refused `strategy set --name split` (with no --preset, which the parser does not require)
    # as `empty_preset`, whose note about silently disabling compaction describes a file that would
    # never be written. It also regressed the old keep-alive-off path, which was `rm -f "$CFG"` and
    # required no preset at all. Ordered before the guard for that reason.
    if name == "none":
        # Expressed as a removal, see the note above strategy_path - but reported as a `set`, because that is
        # the operation the caller asked for. See the clear branch.
        return cmd_strategy(argparse.Namespace(op="clear", port=port, as_set=True))

    # An unresolved preset is NOT a harmless default: written empty, the proxy loads a config with
    # no pipeline and reports success, so compaction is off while a strategy keeps running. The old
    # keepalive skill guarded this in shell; it is enforced here so every caller inherits it.
    if not args.preset.strip():
        emit(result="error", reason="empty_preset",
             note=f"pass --preset (option_preset= from `settings.py config`, else the plugin.json "
                  f"default `{DEFAULT_PRESET}`); an empty preset is not the same thing as `off` - "
                  f"it loads a config with no pipeline AND no name for what it is doing")
        return 2

    if os.path.exists(path):
        try:
            existing = open(path, encoding="utf-8").read()
        except OSError as exc:
            emit(result="error", reason="unreadable", file=path, detail=f"{exc}")
            return 3
        if not _strategy_is_ours(existing):
            emit(result="conflict", reason="not_ours", file=path,
                 note="a config we did not write is already at this path; edit or remove it by hand")
            return 2

    os.makedirs(os.path.dirname(path), mode=0o700, exist_ok=True)
    _write_atomic(path, _render_strategy(name, args.preset).encode("utf-8"), mode=0o600)
    emit(result="set", strategy=name, file=path, port=port, preset=args.preset,
         spends="true" if table and next(r for r in table["strategies"] if r["name"] == name)["spends"]
         else "false",
         note="takes effect the next time the proxy starts; a proxy already running keeps its "
              "current config until it is stopped and started again")
    return 0


# ---------------------------------------------------------------------------
# Preset — the plugin option, not a per-port file
# ---------------------------------------------------------------------------
#
# `/plugin configure` can set this too, but it is a generic options form with no per-option
# guidance: five fields, no validation, no "what does house actually do" a person can read before
# picking. `preset set --name <name>` is the same write — pluginConfigs[<plugin>].options.preset —
# made nameable and explainable, the same reason `strategy` exists for cache_strategy above.
PRESETS: dict[str, str] = {
    "off": "nothing runs; requests are forwarded exactly as they arrived",
    "conservative": "trims obvious waste from tool output (repeats, dead runs) — deterministic, "
                     "no model calls, the safe first step into carrying less",
    "medium": "conservative plus a cheap model that keeps only what looks relevant in recent "
              "tool output, and a summary prepared in the background that is used only if you "
              "come back after the cache expired — the first tier that can spend on its own",
    "high": "medium, but the summary of older turns is used as soon as the context window is "
            "nearly full",
    "xhigh": "high plus a periodic deep-adjudication sweep over turns whose prompt cache has "
             "already gone cold",
    "ultrahigh": "xhigh plus tool deferral: tools your own last sessions never used are sent as "
                 "names only and loaded through search when needed — experimental, opt-in",
}
DEFAULT_PRESET = "off"


def saved_preset(plugin: str = "context-guru@context-guru") -> tuple[str, str]:
    """(preset, file) as saved in the first settings file that names one; ("", "") when none does."""
    for path in _option_file_candidates(plugin):
        if not os.path.exists(path):
            continue
        data, _ = load(path)
        opts = (((data.get("pluginConfigs") or {}).get(plugin) or {}).get("options") or {})
        if isinstance(opts, dict) and "preset" in opts:
            return str(opts["preset"]), path
    return "", ""


def running_preset(port: str) -> str | None:
    """The preset the proxy on `port` runs, from its /stats. None when nothing answers; "" when it
    answers without a `preset` key (a proxy from before that field existed)."""
    import urllib.request
    try:
        with urllib.request.urlopen(f"http://127.0.0.1:{port}/stats", timeout=2) as resp:
            doc = json.loads(resp.read())
    except Exception:  # noqa: BLE001 - no proxy, or an unreadable answer: unknown, not an error
        return None
    got = doc.get("preset") if isinstance(doc, dict) else ""
    return got if isinstance(got, str) else ""


def preset_gap_note(saved: str, running: str | None) -> str:
    """`preset: xhigh (ultrahigh after a restart)` when the saved preset differs from the running
    one, else "". Nothing when the running preset is unknown: a guess would show a false gap."""
    if not saved or not running or saved == running:
        return ""
    return f"preset: {running} ({saved} after a restart)"


def _gap_facts(saved: str) -> dict:
    port, _src = resolve_routed_port()
    running = running_preset(port) if port else None
    facts: dict = {"running": running if running is not None else "no_proxy"}
    note = preset_gap_note(saved, running)
    if note:
        facts["gap"] = note
    return facts


def _presets_known_to_proxy(args) -> int:
    """0 when the proxy registers every preset of the picker list (PRESETS), or when no proxy can be
    asked. Then it prints a warning and the choice is saved unchecked, as before this check existed.
    A proxy that answers and lacks a preset is an error. The short list stays here."""
    try:
        table = load_strategy_table(getattr(args, "bin", ""))
    except StrategyTableError as exc:
        why = str(exc)
        if why.endswith("; nothing was changed"):
            why = why[: -len("; nothing was changed")]
        emit(warning="preset_unchecked",
             warning_note=f"the preset name is not checked against the proxy: {why}")
        return 0
    missing = [n for n in PRESETS if n not in table["presets"]]
    if missing:
        emit(result="error", reason="preset_unknown_to_proxy", missing=",".join(missing),
             note=f"this proxy does not register the preset(s) {', '.join(missing)}; "
                  f"{_update_hint()}")
        return 3
    return 0


def cmd_preset(args: argparse.Namespace) -> int:
    if args.op == "list":
        rc = _presets_known_to_proxy(args)
        if rc:
            return rc
        emit(result="ok", default=DEFAULT_PRESET, names=",".join(PRESETS))
        for name, desc in PRESETS.items():
            emit(**{f"preset_{name}": desc})
        return 0

    if args.op == "show":
        saved, path = saved_preset(args.plugin)
        if path:
            emit(result="ok", preset=saved, file=path, **_gap_facts(saved))
            return 0
        emit(result="ok", preset=DEFAULT_PRESET, file="(none)", **_gap_facts(DEFAULT_PRESET),
             note="no preset configured; the plugin default applies")
        return 0

    if args.op == "restart":
        return _preset_restart(args)

    # op == "set"
    name = args.name
    if name not in PRESETS:
        emit(result="error", reason="unknown_preset", requested=name,
             known=",".join(PRESETS))
        return 2
    rc = _presets_known_to_proxy(args)
    if rc:
        return rc

    target = None
    for path in _option_file_candidates(args.plugin):
        if not os.path.exists(path):
            continue
        data, _ = load(path)
        opts = (((data.get("pluginConfigs") or {}).get(args.plugin) or {}).get("options") or {})
        if isinstance(opts, dict) and opts:
            target = path
            break

    if target is None and args.user_scope:
        # Explicit override: write the machine-wide file regardless of what routing chose,
        # for someone who deliberately wants this preset on every project.
        target = os.path.join(os.environ.get("CLAUDE_CONFIG_DIR") or
                               os.path.join(os.path.expanduser("~"), ".claude"), "settings.json")
    if target is None:
        # Nobody has configured this plugin's options anywhere yet, and no override was given —
        # inherit whatever scope THIS project's routing already used, rather than guessing
        # project-local independently of that choice (see resolve_install_scope). Only a project
        # that was never routed at all (routing_scope is None) falls back to project-local, since
        # there is nothing yet to inherit.
        _scope, resolved_file, _source = resolve_install_scope()
        target = resolved_file or os.path.join(".claude", "settings.local.json")

    data, existed = load(target)
    plugins = data.setdefault("pluginConfigs", {})
    if not isinstance(plugins, dict):
        emit(result="error", reason="pluginConfigs_not_an_object", file=target)
        return 3
    entry = plugins.setdefault(args.plugin, {})
    if not isinstance(entry, dict):
        emit(result="error", reason="plugin_entry_not_an_object", file=target)
        return 3
    options = entry.setdefault("options", {})
    if not isinstance(options, dict):
        emit(result="error", reason="options_not_an_object", file=target)
        return 3

    if options.get("preset") == name:
        facts = _gap_facts(name)
        # The probe goes only to a proxy that runs the preset already.
        emit(result="unchanged", preset=name, file=target, **facts,
             **(_ask_defer_probe(name) if facts["running"] == name else {}))
        return 0

    if existed:
        backup(target)
    options["preset"] = name
    save(target, data)
    facts = _gap_facts(name)
    if facts["running"] == name:
        emit(result="set", preset=name, file=target, **facts, **_ask_defer_probe(name))
    elif facts["running"] == "no_proxy":
        emit(result="set", preset=name, file=target, **facts, restart_needed="false",
             note="no proxy answers on this port; the next proxy start runs this preset")
    else:
        # The probe waits: the running proxy would take it and do nothing with it (#887).
        emit(result="set", preset=name, file=target, **facts, restart_needed="true",
             note="saved, but the running proxy does not run it yet. A restart applies it, and every "
                  "open session on this port then pays one cache rewrite. Ask the user. On yes run "
                  f"`preset restart --name {name}`. On no, the old preset runs until the next session start.")
    return 0


def _preset_restart(args: argparse.Namespace) -> int:
    """Restart the proxy on this directory's port with preset `--name`, through start-proxy.sh.

    There is ONE restart path: start-proxy.sh runs `strategy sync`, compares the fingerprint, stops
    the proxy by its pidfile and starts a new one. This only hands it the values a Bash call does not
    carry (`CLAUDE_PLUGIN_OPTION_*` reaches hooks only), then reads /stats to confirm. Call it only
    after the user said yes: every open session on the port pays one cache rewrite.
    """
    name = args.name
    if name not in PRESETS:
        emit(result="error", reason="unknown_preset", requested=name, known=",".join(PRESETS))
        return 2
    rc = _presets_known_to_proxy(args)
    if rc:
        return rc
    port, why = resolve_routed_port(plugin=args.plugin)
    if not port:
        emit(result="error", reason="not_routed", why=why)
        return 3
    # --unrouted: the port was resolved just above, so start-proxy.sh's own routing gate (which reads
    # ANTHROPIC_BASE_URL, absent from some Bash calls) has nothing left to check.
    cmd = [os.path.join(os.path.dirname(os.path.abspath(__file__)), "start-proxy.sh"),
           "--unrouted", "--no-update-check", "--port", port, "--preset", name]
    for flag, key in (("--upstream", "upstream"), ("--idle-exit", "idle_exit")):
        value = _configured_option(args.plugin, key)
        if value:
            cmd += [flag, value]
    try:
        out = subprocess.run(cmd, capture_output=True, text=True, timeout=90).stdout
    except (OSError, subprocess.SubprocessError) as exc:
        emit(result="error", reason="start_failed", detail=str(exc))
        return 4
    for line in out.splitlines():
        if line.strip():
            emit(starter=line.strip())
    running = running_preset(port)
    if running == name:
        emit(result="restarted", preset=name, port=port, running=running, **_ask_defer_probe(name))
        return 0
    emit(result="not_applied", preset=name, port=port, running=running if running is not None else "no_proxy",
         note="the proxy does not run the new preset yet; the lines above say why. The saved preset "
              "applies at the next session start.")
    return 5


def _configured_option(plugin: str, key: str) -> str:
    for path in _option_file_candidates(plugin):
        if not os.path.exists(path):
            continue
        data, _ = load(path)
        opts = (((data.get("pluginConfigs") or {}).get(plugin) or {}).get("options") or {})
        if isinstance(opts, dict) and opts:
            return str(opts.get(key) or "")
    return ""


def _ask_defer_probe(preset: str) -> dict:
    """For `ultrahigh`: ask the routed proxy to run tool deferral's provider check (#485).

    POST /tool-defer/probe. The proxy runs the check in the background at this account's next
    request, with that request's own model and credential, so it has a verdict before the first
    session that could be deferred. Returns at once (1 s ceiling); any failure is reported as
    `probe=<reason>`, never raised. {} (no output line) for every other preset.
    """
    if preset != "ultrahigh":
        return {}
    return {"probe": _post_defer_probe()}


def _post_defer_probe() -> str:
    port, _src = resolve_routed_port()
    if not port:
        return "not_routed"
    import urllib.request
    req = urllib.request.Request(f"http://127.0.0.1:{port}/tool-defer/probe", data=b"{}", method="POST",
                                 headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=1) as resp:
            return "asked" if resp.status == 202 else f"status_{resp.status}"
    except Exception:  # noqa: BLE001 - an older proxy, or none running: the probe runs later anyway
        return "unavailable"


# ---------------------------------------------------------------------------
# The proxy BINARY's own release channel (v0.1.1 … v0.3.0 on GitHub) is separate from this
# PLUGIN's version in plugin.json, and updating the plugin through the marketplace does not touch
# the binary. This is the small state file that lets start-proxy.sh tell the user, at most once
# per released tag, that a newer binary exists — and remember what they said so it never nags
# again about a tag it already asked about.
#
# Modelled on the strategy file above: a marker on the first line, an ownership guard that
# refuses to touch a file it did not write, and one render function that is the only composer.
UPDATE_MARKER_PREFIX = "# context-guru:"
UPDATE_MARKER_TAIL = "written by"

# `ask` (default): show the notice once per released tag not yet in `skipped`. `auto`: the
# SessionStart hook upgrades in the background without asking again ("always"). `never`: the
# check is off. `skipped` is independent of `answer` — it mutes ONE tag, not every future one, so
# declining v0.3.0 does not hide a v0.4.0 that ships a real fix.
UPDATE_ANSWERS = ("always", "skip", "never")


def update_check_path() -> str:
    """One file, machine-wide: there is one proxy binary on PATH, not one per port."""
    return os.path.join(state_dir(), "update-check.yaml")


def _update_is_ours(text: str) -> bool:
    first = text.splitlines()[0] if text.splitlines() else ""
    return first.startswith(UPDATE_MARKER_PREFIX) and UPDATE_MARKER_TAIL in first


def _update_fields_in(text: str) -> dict[str, str]:
    fields = {"answer": "ask", "skipped": "", "notified": "", "latest": ""}
    for line in text.splitlines():
        m = re.match(r"^(answer|skipped|notified|latest):\s*(.*)$", line)
        if m:
            fields[m.group(1)] = m.group(2).strip()
    return fields


def _render_update_check(answer: str, skipped: str, notified: str, latest: str) -> str:
    return "\n".join([
        f"{UPDATE_MARKER_PREFIX} update_check=1 {UPDATE_MARKER_TAIL} /context-guru:update",
        "# Do not hand-edit: this file's ownership is decided by its first line, so an edit that",
        "# removes the marker also turns the update notice off for good.",
        f"answer: {answer or 'ask'}",
        # `skipped` is a REAL decision: the user explicitly said no to this tag, via
        # `update-check answer --answer skip`. `notified` is bookkeeping only: the notice was
        # PRINTED for this tag, so it does not repeat — it carries no claim about what the user
        # did with it. The two used to be the same field, written together at print time, which
        # meant a session start hook the user never saw (its output competing against an
        # unrelated first message) recorded a permanent "declined" the user never actually said.
        f"skipped: {skipped}",
        f"notified: {notified}",
        f"latest: {latest}",
    ]) + "\n"


def _read_update_check() -> tuple[dict[str, str] | None, str]:
    """(fields, "") normally — absent is a real, synthetic "ask" state, not an error. (None,
    reason) when the file exists but must not be touched: unreadable, or written by something
    else. Every caller must fail OPEN on the second case, since this runs on the SessionStart path.
    """
    path = update_check_path()
    if not os.path.exists(path):
        return {"answer": "ask", "skipped": "", "notified": "", "latest": ""}, ""
    try:
        text = open(path, encoding="utf-8").read()
    except OSError:
        return None, "unreadable"
    if not _update_is_ours(text):
        return None, "not_ours"
    return _update_fields_in(text), ""


def _write_update_check(fields: dict[str, str]) -> str:
    """Returns "" on success, else a reason. Never raises — a state write must never fail a
    session that only needs a proxy, not a notice."""
    try:
        ensure_state_dir(state_dir())
        _write_atomic(update_check_path(), _render_update_check(**fields).encode("utf-8"),
                       mode=0o600)
    except OSError as exc:
        return f"unwritable:{exc}"
    return ""


def installed_proxy_version() -> str:
    """The version install.sh last confirmed on disk, or "" if it never has.

    Read from a plain file, not from running the binary — the same reason start-proxy.sh reads
    it this way (see install.sh's record_installed_version): a caller that is not the hook is
    still better off not guessing at what invoking an arbitrary configured binary might do.
    """
    try:
        with open(os.path.join(state_dir(), "proxy-version"), encoding="utf-8") as fh:
            return fh.readline().strip()
    except OSError:
        return ""


_SEMVER = re.compile(r"^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$")


def _semver_key(text: str) -> tuple | None:
    """Sort key for a release tag in semantic-version order, or None if it does not parse.

    A leading `v` is allowed. A prerelease sorts below its release (`0.7.5-beta.1 < 0.7.5`).
    Prerelease parts compare as in semver: numbers by value, below words; fewer parts is lower."""
    m = _SEMVER.match((text or "").strip())
    if not m:
        return None
    core = tuple(int(x) for x in m.groups()[:3])
    pre = m.group(4)
    if pre is None:
        return core, (1,)
    parts = tuple((0, int(p), "") if p.isdigit() else (1, 0, p) for p in pre.split("."))
    return core, (0, parts)


def update_is_newer(latest: str, installed: str) -> bool:
    """Is release `latest` strictly newer than the installed `installed`?

    `releases/latest` never names a prerelease, so "different" is not "newer": an installed beta
    differs from the older stable (#1254). If either side does not parse, fall back to the old
    test (the tags differ, ignoring a leading `v`), so an odd version string still fails open."""
    a, b = _semver_key(latest), _semver_key(installed)
    if a is None or b is None:
        return (latest or "").strip().removeprefix("v") != (installed or "").strip().removeprefix("v")
    return a > b


def cmd_update_check(args) -> int:
    if args.op == "show":
        fields, reason = _read_update_check()
        if fields is None:
            emit(result="skipped", reason=reason)
            return 0
        # `installed=` is its OWN fact, not something a reader should infer from `skipped=` (the
        # tag a past notice was DECLINED for) or `latest=` (what the last check found). A prior
        # version of this surface omitted it entirely, and the gap was filled by a model
        # conflating "skipped" with "installed" and reporting a version that was simply wrong.
        emit(result="ok", answer=fields["answer"], skipped=fields["skipped"],
             notified=fields["notified"], latest=fields["latest"],
             installed=installed_proxy_version() or "unknown")
        return 0

    if args.op == "newer":
        # Pure: reads no file. start-proxy.sh asks it before it updates or tells the user.
        emit(result="ok", newer="true" if update_is_newer(args.latest, args.installed) else "false")
        return 0

    if args.op == "stamp":
        # Called by the release check after it resolves the latest tag (or fails to). The file's
        # mtime IS the 5-minute throttle: start-proxy.sh gates the next check on this file's age
        # with `find … -mmin -5` before it forks python at all, so no date arithmetic exists in
        # shell and a clock moving backwards only ever makes it check MORE, never less.
        fields, reason = _read_update_check()
        if fields is None:
            emit(result="skipped", reason=reason)
            return 0
        fields["latest"] = args.latest
        write_reason = _write_update_check(fields)
        path = update_check_path()
        try:
            os.utime(path, None)
        except OSError:
            pass
        if write_reason:
            emit(result="skipped", reason=write_reason)
            return 0
        emit(result="ok", latest=args.latest)
        return 0

    if args.op == "notify":
        # Called the moment the hook PRINTS the notice for a tag, so it does not repeat every
        # session. Deliberately separate from `answer --answer skip`: printing a note into a
        # SessionStart hook's output is not the same event as the user actually declining it, and
        # a real user hit exactly this gap — their first message that session was unrelated, the
        # note was never relayed, and the record still ended up saying "skipped" for an offer they
        # never saw. `notified` carries no claim about what the user did; it only suppresses a
        # repeat of the same tag's notice. `skipped` stays reserved for `answer --answer skip`.
        if not args.version:
            emit(result="error", reason="missing_value", note="notify needs --version")
            return 2
        fields, reason = _read_update_check()
        if fields is None:
            emit(result="skipped", reason=reason)
            return 0
        fields["notified"] = args.version
        write_reason = _write_update_check(fields)
        if write_reason:
            emit(result="skipped", reason=write_reason)
            return 0
        emit(result="recorded", notified=fields["notified"])
        return 0

    # op == "answer"
    if args.answer not in UPDATE_ANSWERS:
        emit(result="error", reason="unknown_answer", known=",".join(UPDATE_ANSWERS))
        return 2
    if args.answer == "skip" and not args.version:
        emit(result="error", reason="missing_value", note="skip needs --version: the tag it mutes")
        return 2
    fields, reason = _read_update_check()
    if fields is None:
        emit(result="skipped", reason=reason)
        return 0
    if args.answer == "always":
        fields["answer"] = "auto"
    elif args.answer == "never":
        fields["answer"] = "never"
    else:
        fields["skipped"] = args.version
    write_reason = _write_update_check(fields)
    if write_reason:
        emit(result="skipped", reason=write_reason)
        return 0
    emit(result="recorded", answer=fields["answer"], skipped=fields["skipped"])
    return 0


def main() -> int:
    # Python 3.9 or later. This script uses str.removeprefix and Path.is_relative_to (3.9).
    # An older interpreter fails with AttributeError part way through, so stop early with a clear line.
    if sys.version_info < (3, 9):
        sys.stderr.write(
            "context-guru needs Python 3.9 or later; this interpreter is %d.%d\n"
            % sys.version_info[:2])
        return 1
    ap = argparse.ArgumentParser(description=__doc__)
    sub = ap.add_subparsers(dest="cmd", required=True)
    for name in ("add", "remove", "show"):
        p = sub.add_parser(name)
        p.add_argument("--file", required=True)
        p.add_argument("--url", default="")
        p.add_argument("--force", action="store_true")
        p.add_argument("--bin", default="",
                       help="also write env.CONTEXT_GURU_BIN (absolute path to the proxy), for "
                            "machines where its directory is not on PATH")
        p.add_argument("--no-ping-header", action="store_true",
                       help="do not add `x-context-guru-ping: 1` to env.ANTHROPIC_CUSTOM_HEADERS (the opt-in "
                            "for manual pings when keep-alive is off)")
        p.add_argument("--upstream", default="",
                       help="also write env.ANTHROPIC_UPSTREAM, so the proxy chains behind an "
                            "existing gateway in LATER sessions too (the hook reads this block)")
        p.add_argument("--user-scope", action="store_true",
                       help="permit writing the machine-wide settings file "
                            "(~/.claude/settings.json), which routes EVERY project. Refused "
                            "without this on `add`. On `remove` it is needed only from inside a "
                            "project that routes through a file of its OWN: taking the "
                            "machine-wide routing down from there unroutes every other project "
                            "too, so it has to be asked for.")
        p.add_argument("--statusline", default="",
                       help="on add: also write the TOP-LEVEL statusLine key ({\"type\": "
                            "\"command\", \"command\": <this value>}), refusing to replace one "
                            "that is not ours unless --force. on remove: taken back only if it "
                            "is exactly what a previous --statusline install recorded writing.")
        p.add_argument("--no-backup", action="store_true",
                       help="on a statusline-only add: skip taking a timestamped backup. For a "
                            "follow-up call that runs seconds after another `add` already backed "
                            "up this file in the same install — never for a standalone change.")
    off = sub.add_parser("off",
        help="turn the status line off without touching routing — the counterpart to `add "
             "--statusline`, for when both were installed together and only the statusline "
             "should come back off")
    off.add_argument("--file", required=True)

    ep = sub.add_parser("ensure-ping-header",
        help="SessionStart: add the ping header to the settings file that holds our routing when an older "
             "install left it out. Skips --no-ping-header installs and files that are not ours.")
    ep.add_argument("--file", default="", help="check this file only, instead of the three scopes")
    ep.add_argument("--check", action="store_true", help="report only; write nothing")

    en = sub.add_parser("enable-plugin",
        help="set enabledPlugins[<plugin>] = true in --file when it is absent, recorded so `remove` "
             "takes back only what this added; an explicit false is the user's and is left alone")
    en.add_argument("--file", required=True)
    en.add_argument("--plugin", default=PLUGIN_ID)
    en.add_argument("--user-scope", action="store_true",
                    help="permit writing the machine-wide settings file, as on `add`")
    en.add_argument("--no-backup", action="store_true",
                    help="skip the backup, for install.sh's follow-up call after the routing `add`")

    cfg = sub.add_parser("config")
    cfg.add_argument("--plugin", default="context-guru@context-guru")

    # resolve-scope takes no arguments: it always resolves for the CURRENT directory, the same
    # cwd every routing `add` call already keys its own record on (see record_install_scope).
    sub.add_parser("resolve-scope")

    # project-key exists for start-proxy.sh, which has to write the OWNER of a proxy it starts and
    # must not re-implement project_key()'s git-worktree rule in bash — two encodings of one
    # identity rule is how a proxy ends up owned by a key nothing else ever looks up.
    pk = sub.add_parser("project-key")
    pk.add_argument("--user-scope", action="store_true",
                    help="print the key a MACHINE-WIDE install files itself under, instead of this "
                         "project's. For install.sh and the uninstall skill, which must not "
                         "re-derive it.")

    # scopes exists for install.sh's --scope user gate; read-only, no arguments — see cmd_scopes.
    sub.add_parser("scopes")

    # `strategy` is the named-cache-strategy surface: the one place that decides what a name means,
    # so the skills that use it carry a NAME rather than four tuning numbers in a heredoc.
    # check-url exists so a caller can validate a supplied base URL BEFORE acting on it. Without
    # it the only enforcement point was `add`, i.e. after a proxy had been started and a health
    # check spent — a typo cost real work and surfaced as `settings_write_failed`, which names the
    # wrong step.
    cu = sub.add_parser("check-url")
    cu.add_argument("--url", required=True)

    gi = sub.add_parser("gitignore-ensure",
        help="make sure the recovery folder beside --file is git-ignored, deterministically, "
             "with no question asked (see the module comment above cmd_gitignore_ensure)")
    gi.add_argument("--file", required=True)

    sub.add_parser("statusline-repoint",
                   help="SessionStart: point a status line we installed at the running plugin version")

    st = sub.add_parser("strategy")
    st.add_argument("op", choices=("list", "show", "set", "clear", "sync", "known"))
    st.add_argument("--name", default="",
                    help="strategy name for `set`; `strategy list` prints the names the proxy offers")
    st.add_argument("--port", default="",
                    help="the CONFIGURED port. Required for show/set/clear: the config file is "
                         "named after it, so a defaulted port writes a file nothing reads.")
    st.add_argument("--preset", default="",
                    help="the preset to state in the file. Required for `set` and `sync`, because "
                         "--config REPLACES --preset rather than layering over it.")

    st.add_argument("--legacy-binary", action="store_true",
                    help="`sync` only: drop the `_1h` keys from a file that carries its own keys, "
                         "for a proxy binary that rejected them")
    st.add_argument("--bin", default="",
                    help="the proxy binary that prints the strategy table; default: CONTEXT_GURU_BIN, "
                         "then context-guru-proxy on PATH, then ~/.local/bin")

    pr = sub.add_parser("preset")
    pr.add_argument("op", choices=("list", "show", "set", "restart"))
    pr.add_argument("--plugin", default="context-guru@context-guru")
    pr.add_argument("--bin", default="", help="the proxy binary that prints its preset list")
    pr.add_argument("--name", default="",
                    help="preset name for `set` and `restart`; one of " + ", ".join(PRESETS))
    pr.add_argument("--user-scope", action="store_true",
                    help="only used when no options file exists yet: write the machine-wide "
                         "settings file (~/.claude/settings.json) instead of the project-local "
                         "one. Ignored if the plugin's options already live somewhere — that "
                         "file is updated in place regardless of this flag.")

    # Per-project port allocation. `--file` lets a caller that already knows the scope (install.sh,
    # which derives it from --scope) name the settings file directly, the same way `add` does,
    # rather than making `alloc` re-resolve it; omitted, it falls back to `resolve_install_scope()`
    # exactly as `preset set` does when nothing is configured or routed yet.
    pt = sub.add_parser("port")
    pt.add_argument("op", choices=("alloc", "show", "release", "unset", "routed", "install"))
    pt.add_argument("--plugin", default="context-guru@context-guru")
    pt.add_argument("--file", default="",
                    help="for `alloc`: the settings file to write pluginConfigs.options.port "
                         "into, or for `unset`: the settings file to remove it FROM, where "
                         "it is required. For `show`: the file whose existing option value to "
                         "report as option_port=, for a caller that has to know what was there "
                         "BEFORE it wrote. Optional for `alloc`; defaults to "
                         "resolve_install_scope()'s answer.")
    pt.add_argument("--dry-run", action="store_true",
                    help="for `alloc`: report the port that would be used without recording or "
                         "writing anything. For install.sh's --plan, which must write nothing.")
    pt.add_argument("--promised-port", type=int, default=None,
                    help="for the REAL `alloc` that follows a `--dry-run`: the port that dry run "
                         "reported (and the user consented to, in whatever URL a plan showed). "
                         "If the real allocation would now pick a DIFFERENT port, refuse instead "
                         "of silently writing a URL nobody agreed to.")
    pt.add_argument("--key", default="",
                    help="the install-scope record to act on, when it is not this project's. For "
                         "`release`: the project to release, for a caller acting on a project it "
                         "is not running IN (install.sh's `adopt`) - a directory is resolved "
                         "through project_key(), anything else is taken as a key already. For "
                         "`alloc` and `show`: the record to allocate/report, taken literally - "
                         "how a machine-wide install reaches its own record "
                         "(`project-key --user-scope`) rather than the cwd project's. Omitted, "
                         "this project's record is used.")

    # Who owns the proxy on this port — see owner_token(). Its own command rather than a field of
    # `port show`, because start-proxy.sh asks it on every session start, before it has decided
    # whether it is allowed to touch anything at all.
    ot = sub.add_parser("owner-token")
    ot.add_argument("--observed", default="",
                    help="the contents of proxy-<port>.owner as read from disk. Given, the answer "
                         "carries verdict=ours|theirs; omitted, it is just this project's token, "
                         "for writing that file.")
    ot.add_argument("--port", default="",
                    help="the port the owner file belongs to. Given, the token is resolved from "
                         "whichever install's recorded port matches it, rather than from cwd — "
                         "see owner_token(). Omitted, cwd decides, which is wrong for a port that "
                         "is not the caller's own (see the cwd-vs-port docstring note).")

    # The proxy-binary release-notice surface: separate from `strategy`/`preset` because it is
    # machine-wide (one binary on PATH) rather than per-port or per-project.
    rr = sub.add_parser("record-run", help="note that a command the status line tip names just ran")
    rr.add_argument("name", choices=RECORDED_COMMANDS)

    uc = sub.add_parser("update-check")
    uc.add_argument("op", choices=("show", "stamp", "notify", "answer", "newer"))
    uc.add_argument("--latest", default="", help="tag the redirect resolved; for `stamp` and `newer`")
    uc.add_argument("--installed", default="", help="the installed tag; for `newer`")
    uc.add_argument("--answer", default="",
                    help="for `answer`: one of " + ", ".join(UPDATE_ANSWERS))
    uc.add_argument("--version", default="",
                    help="the tag `notify` shows or `answer --answer skip` mutes")

    args = ap.parse_args()
    if args.cmd == "add" and not args.url and not args.statusline:
        ap.error("add needs --url, or --statusline on its own for a statusline-only call")
    if args.cmd == "strategy":
        if args.op != "list" and not args.port:
            ap.error("strategy " + args.op + " needs --port: the config file is named after the "
                     "port, so a defaulted one writes a file nothing ever reads")
        if args.op == "set" and not args.name:
            ap.error("strategy set needs --name; `strategy list` prints the names")
    if args.cmd == "preset" and args.op == "set" and not args.name:
        ap.error("preset set needs --name; one of " + ", ".join(PRESETS))
    rc = {"statusline-repoint": cmd_statusline_repoint, "add": cmd_add, "remove": cmd_remove, "off": cmd_off, "show": cmd_show,
          "enable-plugin": cmd_enable_plugin, "ensure-ping-header": cmd_ensure_ping_header,
          "config": cmd_config, "resolve-scope": cmd_resolve_scope,
          "project-key": cmd_project_key, "scopes": cmd_scopes,
          "strategy": cmd_strategy, "preset": cmd_preset, "port": cmd_port,
          "owner-token": cmd_owner_token,
          "check-url": cmd_check_url, "update-check": cmd_update_check,
          "gitignore-ensure": cmd_gitignore_ensure, "record-run": cmd_record_run}[args.cmd](args)

    # The hatch facts are printed HERE rather than from inside save(), so the `result=` line the
    # caller keys on stays first, and so every writing path reports them without six call sites
    # having to remember to.
    #
    # The fallback matters as much as the facts: a re-run that changes nothing (`result=unchanged`)
    # never reaches save(), and the install skill would then have no path to hand the user. The
    # hatch is on disk from the first install, so report it whenever it is there.
    if HATCH_FACTS:
        emit(**HATCH_FACTS)
    elif args.cmd == "add" and rc == 0:
        # A successful `add` that wrote NOTHING — `result=unchanged`, i.e. the project is already
        # routed to this proxy. save() never ran, so without this branch the machines that most need
        # a hatch are exactly the ones that never get one: everybody who installed before the hatch
        # existed, whose re-run of /context-guru:install is a no-op. Re-running the install is also
        # the first thing anyone does when something looks wrong, so it is the natural repair moment.
        #
        # Gated on rc == 0, which is what makes it safe to record the file: `result=conflict` exits
        # 2, and that is somebody ELSE'S base URL we refused to touch — recording it here would tell
        # the hatch that context-guru edited a file it never wrote to.
        ensure_hatch(args.file)
        if HATCH_FACTS:
            emit(**HATCH_FACTS)
    return rc


if __name__ == "__main__":
    # Every failure is a key=value line, including the ones nobody planned for.
    #
    # The docstring promises "one key=value line per fact on stdout", and every failure path honoured
    # that EXCEPT genuine OS errors in backup()/save(): an unwritable directory produced a raw Python
    # traceback and no `result=` line at all. The calling skill is told to read these lines rather than
    # guess, so a traceback breaks the contract it depends on precisely when something is already wrong.
    #
    # Non-destructive in every case observed — the original file was untouched — but "it did not damage
    # anything" is not the same as "the caller can tell what happened".
    try:
        sys.exit(main())
    except OSError as exc:
        emit(result="error", reason="os_error", detail=f"{exc}")
        sys.exit(4)
