#!/usr/bin/env python3
"""Check that otel-collector.yml's E3 allowlist regex matches every LogAttributes key the SQL
in this folder reads, AND that every LogAttributes/ResourceAttributes key the SQL reads is one
the sender actually emits.

The collector's `transform/e3_allowlist` processor and the materialized views in
002_request_events.sql / 003_ping_events.sql / 004_signal_events.sql / 005_stats_events.sql are
two independently maintained layers that must agree on every attribute name: a key the regex drops
silently produces an always-NULL/always-empty column, with no error anywhere. The round-5 review of
PR #1748 found that agreeing with EACH OTHER was not enough -- both layers had agreed on names the
real sender (github.com/rossoctl/accountant/events) never sends, so the columns were always empty
or wrong with a real proxy even though this script's first version passed. SENDER_LOG_KEY_RE and
SENDER_RESOURCE_KEYS below are the third, independent check: the sender's real wire names, read
from docs/events/events.md §6 and the emitter source (events/*.go) directly, not derived from
either of the two layers this script already compares.

Usage: python3 clickhouse/check_allowlist.py   (run from deploy/events-collector/, or anywhere --
paths are resolved relative to this file.)
"""
from __future__ import annotations

import re
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent

LOG_KEY_RE = re.compile(r"LogAttributes\['([^']+)'\]")
RESOURCE_KEY_RE = re.compile(r"ResourceAttributes\['([^']+)'\]")

# The real wire names a sender emits for every LogAttributes-sourced family this folder's SQL
# reads, derived from docs/events/events.md §6 and github.com/rossoctl/accountant/events (not from
# otel-collector.yml's allowlist or the SQL itself -- an independent third source, so a bug that
# makes the allowlist and the SQL agree with EACH OTHER but not with the sender still gets caught).
# A key outside every family below is assumed sender-defined elsewhere (envelope, identity,
# route/model/params, timing, trigger, tool decls, resp, limits, tokens/cost, acct/cache result,
# ops, cg.*, plugins, ping, stats, signal, x.* extras) and is not re-checked here: those names were
# not the round-5 defect and match 1:1 between the allowlist and the SQL already.
_BODY_SECTION = r"(?:tools|system|messages)\.(?:count|bytes|media_bytes|tokens|max_bytes)"
_BODY_MSG_SHAPE = (
    r"(?:msg\.(?:user|assistant)"
    r"|blk\.(?:text|tool_use|tool_result|thinking"
    r"|image\.(?:base64|url|file)|document\.(?:base64|url|file|text))"
    r"|tool_result\.(?:bytes|max_bytes)"
    r"|opaque_bytes)"
)
_BODY_CACHE_STRUCT = (
    r"(?:breakpoints|prefix_at_breakpoints|prefix_at_messages|common_prefix\.(?:section|index|bytes))"
)
SENDER_LOG_KEY_RE = re.compile(
    rf"^body\.(?:in|out)\.(?:{_BODY_SECTION}|tokens_basis|{_BODY_MSG_SHAPE}|{_BODY_CACHE_STRUCT})$"
    r"|^cache\.(?:boundary|shared_warm)\.(?:section|index)$"
)
# Only the families above are sender-checked; a key that matches neither this regex nor one of the
# "not re-checked" families above would need a human to extend this script, not a silent pass.
_NOT_SENDER_CHECKED_PREFIXES = (
    "schema_version", "event_id", "hash_key_id", "producer.", "cg.engine.config_hash",
    "user_hash", "session_hash", "request_hash", "provider_request_hash", "tenant_hash",
    "project_hash", "workload_hash", "thread.", "client.", "route.", "model.", "params.",
    "time.", "trigger.", "tools.decl", "resp.", "limit.", "tokens.", "cost.", "acct.",
    "cache.phase", "cache.host_phase", "cache.host_miss_reason", "cache.entry_ttl_s",
    "cache.lifetime", "cache.min_cacheable", "cache.effects", "cg.", "plugins",
    "stats.", "extras", "signal.", "x.", "call.",
)

# Keys that the sender emits, read from events/call.go (encodeCall) and events/errorclass.go
# (encodeErrorClass) of the pinned accountant module (events.md section 6.15 and 6.6.2). Two checks use them:
#   - the allowlist must keep each one, so the raw otel_logs rows hold the payload for a column
#     that is added later, or that 002_request_events.sql already reads (resp.error.*, #1914);
#   - each call.* key that the SQL reads (005_call_events.sql, 003's ping_events_call_mv) must be one of them,
#     so a typo in a call.* column source cannot pass.
SENDER_KEPT_KEYS = (
    "call.id", "call.parent_request_hash", "call.reason", "call.component", "call.purpose", "call.outcome",
    "call.model", "call.route.host_hash", "call.tokens", "call.detached", "call.status", "call.error_kind",
    "call.error.provider_type", "call.error.class", "call.error.prompt_tokens", "call.error.max_tokens",
    "call.error.limit_tokens", "call.latency_ms", "call.cost", "call.currency",
    "call.keepalive.window", "call.keepalive.kind", "call.keepalive.index", "call.keepalive.refuse_reason",
    "call.keepalive.scheduled_offset_ms", "call.keepalive.prefix_tokens", "call.keepalive.projected_cost",
    # call.keepalive.summary_refresh: the keeper's own refresh decision (context-guru #1910
    # follow-up; accountant#261, events.md §6.15), moved here from the request's cg.summary.refresh.
    "call.keepalive.summary_refresh",
    "resp.error.provider_type", "resp.error.class", "resp.error.prompt_tokens", "resp.error.max_tokens",
    "resp.error.limit_tokens",
)

# docs/events/events.md §6.1's resource table: the OTel-standard `service.*` names are used where
# OTel defines one, so a column must read the resource attribute under ITS name, never an
# accountant-specific one the sender never sets (round-5 review findings 3 and 4).
SENDER_RESOURCE_KEYS = {
    "producer.run_id",
    "service.instance.id",
    "service.name",
    "service.version",
    "producer.accountant.version",
    "cg.engine.version",
}


def load_regex() -> re.Pattern:
    text = (HERE.parent / "otel-collector.yml").read_text()
    m = re.search(r'keep_matching_keys\(log\.attributes, "([^"]+)"\)', text)
    if not m:
        sys.exit("could not find keep_matching_keys(...) in otel-collector.yml")
    # The YAML string escapes backslashes as `\\.`; undo that one level to get the real regex.
    return re.compile(m.group(1).replace("\\\\", "\\"))


def load_keys(pattern: re.Pattern) -> set[str]:
    keys: set[str] = set()
    for sql in sorted(HERE.glob("00[2-5]_*.sql")):
        keys.update(pattern.findall(sql.read_text()))
    return keys


def main() -> int:
    allowlist = load_regex()
    log_keys = load_keys(LOG_KEY_RE)
    resource_keys = load_keys(RESOURCE_KEY_RE)
    fail = False

    print(f"checked {len(log_keys)} LogAttributes key(s) read by clickhouse/002-005_*.sql")
    missed = sorted(k for k in log_keys if not allowlist.match(k))
    if missed:
        fail = True
        print(f"{len(missed)} key(s) the allowlist regex does NOT match:")
        for k in missed:
            print(f"  {k}")
        print(
            "\nEither add these to otel-collector.yml's transform/e3_allowlist regex, or fix the "
            "SQL if the key name itself is wrong."
        )
    else:
        print("all keys match the allowlist regex")

    sender_checked = sorted(
        k for k in log_keys
        if k.startswith("body.") or k.startswith("cache.boundary.") or k.startswith("cache.shared_warm.")
    )
    wrong_sender = sorted(k for k in sender_checked if not SENDER_LOG_KEY_RE.match(k))
    print(f"checked {len(sender_checked)} LogAttributes key(s) against the real sender's wire names")
    if wrong_sender:
        fail = True
        print(f"{len(wrong_sender)} key(s) the sender never emits under this name:")
        for k in wrong_sender:
            print(f"  {k}")
        print(
            "\nSee docs/events/events.md §6.5 / §6.8 and the events/structure.go, cacheacct.go "
            "encoders -- the SQL's column source does not match the real wire name."
        )

    dropped = sorted(k for k in SENDER_KEPT_KEYS if not allowlist.match(k))
    print(
        f"checked {len(SENDER_KEPT_KEYS)} sender key(s) the SQL reads "
        "(call.error.*, resp.error.*) or keeps on purpose, against the allowlist regex"
    )
    if dropped:
        fail = True
        print(f"{len(dropped)} key(s) the sender emits and the allowlist DROPS:")
        for k in dropped:
            print(f"  {k}")
        print("\nAdd them to otel-collector.yml's transform/e3_allowlist regex.")

    sql_call_keys = sorted(k for k in log_keys if k.startswith("call."))
    wrong_call = [k for k in sql_call_keys if k not in SENDER_KEPT_KEYS]
    print(f"checked {len(sql_call_keys)} call.* key(s) read by the SQL against the sender's call.* names")
    if wrong_call:
        fail = True
        print(f"{len(wrong_call)} call.* key(s) the sender never emits under this name:")
        for k in wrong_call:
            print(f"  {k}")
        print("\nSee events/call.go (encodeCall) in the accountant module.")

    print(f"checked {len(resource_keys)} ResourceAttributes key(s) read by clickhouse/002-005_*.sql")
    wrong_resource = sorted(k for k in resource_keys if k not in SENDER_RESOURCE_KEYS)
    if wrong_resource:
        fail = True
        print(f"{len(wrong_resource)} resource key(s) the sender never emits under this name:")
        for k in wrong_resource:
            print(f"  {k}")
        print(
            f"\nValid resource attribute names (events.md §6.1): {sorted(SENDER_RESOURCE_KEYS)}"
        )
    else:
        print("all resource keys match the sender's real resource-attribute names")

    return 1 if fail else 0


if __name__ == "__main__":
    sys.exit(main())
