#!/usr/bin/env bash
# Run every dashboard panel's SQL (grafana/gen_dashboards.py --emit-sql) against a fresh
# ClickHouse, on empty tables. Fails on the first query ClickHouse rejects.
#
#   ./ci-dashboard-sql-test.sh
#
# context-guru#1854 item 6: nothing ran these queries before a dashboard reload. A SQL mistake
# like ILLEGAL_AGGREGATION (sum inside sum) or UNKNOWN_IDENTIFIER reached a live dashboard twice
# (2026-12-27) before anyone saw it. Empty tables are enough: both error classes are caught at
# query planning, before ClickHouse reads a single row -- this is a SQL-validity check, not a
# check that each panel's numbers are right.
#
# Uses compose.yaml's own `clickhouse` service (same DDL, same clickhouse-config/, same dev
# accounts), not a hand-rolled container: this is the same stack "DDL applies" (README.md,
# "Tests") already brings up.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$HERE"

# shellcheck disable=SC2329  # invoked indirectly, by the EXIT trap below
cleanup() { docker compose -f compose.yaml down -v --remove-orphans >/dev/null 2>&1 || true; }
trap cleanup EXIT

docker compose -f compose.yaml up -d clickhouse

# Not just "SELECT 1": the DDL in clickhouse/ applies through ClickHouse's own
# /docker-entrypoint-initdb.d mechanism, which restarts the server once the *.sql files finish
# running. "SELECT 1" succeeds on the init-phase server too, while it is still partway through
# that DDL -- confirmed live, caught it with only 1 of 27 tables/views ready. `requests` is one
# of the LAST things 006_curated_views.sql creates, so waiting for it covers the whole DDL run,
# not just the restart.
echo "Waiting for ClickHouse (DDL applied)..."
for _ in $(seq 1 120); do
  n=$(docker compose -f compose.yaml exec -T clickhouse clickhouse-client --query \
      "SELECT count() FROM system.tables WHERE database = 'default' AND name = 'requests'" 2>/dev/null || true)
  [ "$n" = "1" ] && break
  sleep 1
done
docker compose -f compose.yaml exec -T clickhouse clickhouse-client --query \
  "SELECT count() FROM system.tables WHERE database = 'default' AND name = 'requests'" | grep -qx 1

n=0
fail=0
while IFS= read -r -d '' sql; do
  n=$((n + 1))
  # < /dev/null: without it, `exec`'s own stdin is the while loop's fd 0 -- the SAME process
  # substitution pipe `read` draws from -- and it eats the rest of that pipe. Confirmed live:
  # only 1 of 27 queries ran before `read` found the pipe already drained.
  if ! out=$(docker compose -f compose.yaml exec -T clickhouse clickhouse-client --query "$sql" < /dev/null 2>&1 >/dev/null); then
    printf 'FAIL (query %d): %s\n%s\n' "$n" "$sql" "$out" >&2
    fail=1
  fi
done < <(python3 grafana/gen_dashboards.py --emit-sql)

if [ "$n" = 0 ]; then
  echo "No queries emitted -- gen_dashboards.py --emit-sql found nothing. That is itself a bug." >&2
  exit 1
fi

echo "Ran $n dashboard queries."
exit "$fail"
