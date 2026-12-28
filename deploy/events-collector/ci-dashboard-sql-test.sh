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

echo "Waiting for ClickHouse..."
for _ in $(seq 1 60); do
  docker compose -f compose.yaml exec -T clickhouse clickhouse-client --query 'SELECT 1' >/dev/null 2>&1 && break
  sleep 1
done
docker compose -f compose.yaml exec -T clickhouse clickhouse-client --query 'SELECT 1' >/dev/null

n=0
fail=0
while IFS= read -r -d '' sql; do
  n=$((n + 1))
  if ! out=$(docker compose -f compose.yaml exec -T clickhouse clickhouse-client --query "$sql" 2>&1 >/dev/null); then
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
