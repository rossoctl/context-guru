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
#
# context-guru#1887: after the panel queries above (run as the superuser), it ALSO runs every
# templating VARIABLE's own query (gen_dashboards.py --emit-variable-sql: producer_id,
# download_url) as the dashboard's real, read-only `events_grafana` account -- proving
# getMacro('events_download_url') (and every other variable query) actually works under that
# account's settings profile, not just under the superuser.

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
# that DDL -- confirmed live, caught it with only 1 of 27 tables/views ready. An earlier version
# of this wait broke on `requests`, but that is the FIRST view 006_curated_views.sql creates, not
# the last -- it does not cover the rest of 006, 007_access.sql, the three 999_dev_*_account.sql
# files, or the restart itself, so the query loop below could still race ahead of all of that.
# Two signals, confirmed live to land together: `component_mix` is the LAST view 006 creates, and
# the entrypoint only `exec`s the real clickhouse-server (replacing its own PID 1) after every
# init script, including the 999_dev_*_account.sql files, has finished -- so PID 1's name inside
# the container is "entrypoint.sh" throughout init and "clickhouse-serv" only once the real
# server has taken over.
echo "Waiting for ClickHouse (DDL applied)..."
for _ in $(seq 1 120); do
  comm=$(docker compose -f compose.yaml exec -T clickhouse cat /proc/1/comm 2>/dev/null || true)
  n=$(docker compose -f compose.yaml exec -T clickhouse clickhouse-client --query \
      "SELECT count() FROM system.tables WHERE database = 'default' AND name = 'component_mix'" 2>/dev/null || true)
  [ "$comm" = "clickhouse-serv" ] && [ "$n" = "1" ] && break
  sleep 1
done
[ "$comm" = "clickhouse-serv" ] && [ "$n" = "1" ] || {
  echo "ClickHouse did not finish DDL and restart in time (comm=$comm, component_mix=$n)" >&2
  docker compose -f compose.yaml logs clickhouse >&2
  exit 1
}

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

# context-guru#1887: run every templating VARIABLE's own query (producer_id, download_url) as the
# dashboard's OWN read-only account (events_grafana via `grafana`, compose.yaml's/
# dev-grafana-account.sql's fixed dev password), not the superuser above -- a grant or a profile
# setting (readonly=2, clickhouse/007_access.sql) that works for the superuser can still fail for
# that account. getMacro('events_download_url') (download_url_var()) is the one this proves on
# purpose: a settings-profile mismatch (readonly=1 vs. readonly=2) was exactly the kind of bug
# that only shows up under the real account.
vn=0
vfail=0
while IFS= read -r -d '' sql; do
  vn=$((vn + 1))
  if ! out=$(docker compose -f compose.yaml exec -T clickhouse clickhouse-client \
      --user grafana --password dev-only-not-a-secret-grafana-password \
      --query "$sql" < /dev/null 2>&1 >/dev/null); then
    printf 'FAIL (variable query %d, as events_grafana): %s\n%s\n' "$vn" "$sql" "$out" >&2
    vfail=1
  fi
done < <(python3 grafana/gen_dashboards.py --emit-variable-sql)

if [ "$vn" = 0 ]; then
  echo "No variable queries emitted -- gen_dashboards.py --emit-variable-sql found nothing. That is itself a bug." >&2
  exit 1
fi

echo "Ran $vn templating-variable queries as events_grafana."
if [ "$fail" = 0 ] && [ "$vfail" = 0 ]; then
  exit 0
fi
exit 1
