#!/usr/bin/env python3
"""Check that otel-collector.yml's E3 allowlist regex matches every LogAttributes key the SQL
in this folder reads.

The collector's `transform/e3_allowlist` processor and the materialized views in
002_request_events.sql / 003_ping_events.sql / 004_signal_events.sql / 005_stats_events.sql are
two independently maintained layers that must agree on every attribute name: a key the regex drops
silently produces an always-NULL/always-empty column, with no error anywhere. This script makes
that drift a loud, committed check instead of a silent one.

Usage: python3 clickhouse/check_allowlist.py   (run from deploy/events-collector/, or anywhere --
paths are resolved relative to this file.)
"""
from __future__ import annotations

import re
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent

KEY_RE = re.compile(r"LogAttributes\['([^']+)'\]")

# These two literal keys were a past bug (the SQL used to look for literal `x_num`/`x_str` map
# blobs on the wire); the real wire format sends one attribute per extra, `x.<service.name>.<key>`,
# which the allowlist's `^x\..*$` alternative already covers. Keep them out of the per-key check:
# they are built by filtering LogAttributes for the `x.` prefix, not read as literal keys.
EXCLUDE = {"x_num", "x_str"}


def load_regex() -> re.Pattern:
    text = (HERE.parent / "otel-collector.yml").read_text()
    m = re.search(r'keep_matching_keys\(log\.attributes, "([^"]+)"\)', text)
    if not m:
        sys.exit("could not find keep_matching_keys(...) in otel-collector.yml")
    # The YAML string escapes backslashes as `\\.`; undo that one level to get the real regex.
    return re.compile(m.group(1).replace("\\\\", "\\"))


def load_keys() -> set[str]:
    keys: set[str] = set()
    for sql in sorted(HERE.glob("00[2-5]_*.sql")):
        for key in KEY_RE.findall(sql.read_text()):
            if key not in EXCLUDE:
                keys.add(key)
    return keys


def main() -> int:
    pattern = load_regex()
    keys = load_keys()
    missed = sorted(k for k in keys if not pattern.match(k))
    print(f"checked {len(keys)} LogAttributes key(s) read by clickhouse/002-005_*.sql")
    if missed:
        print(f"{len(missed)} key(s) the allowlist regex does NOT match:")
        for k in missed:
            print(f"  {k}")
        print(
            "\nEither add these to otel-collector.yml's transform/e3_allowlist regex, or fix the "
            "SQL if the key name itself is wrong."
        )
        return 1
    print("all keys match the allowlist regex")
    return 0


if __name__ == "__main__":
    sys.exit(main())
