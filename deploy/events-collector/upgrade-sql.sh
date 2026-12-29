#!/usr/bin/env bash
# Print the SQL that brings a RUNNING events ClickHouse to the schema in this folder. It only
# prints SQL: pipe it into clickhouse-client. It never connects to a server itself.
#
#   upgrade-sql.sh [DIR]                       schema upgrade (idempotent; install.sh runs it)
#   upgrade-sql.sh --backfill-requests CUTOFF [DIR]
#                                              re-derive request_events rows from otel_logs
#   upgrade-sql.sh --backfill-calls CUTOFF [DIR]
#                                              re-derive call_events rows, and the ping_events
#                                              rows of keep-alive calls, from otel_logs
#
# DIR is the folder with the 00N_*.sql files and migrations/ (default: clickhouse/ next to this
# script). The script lives outside clickhouse/ on purpose: compose.yaml mounts that folder as
# ClickHouse's /docker-entrypoint-initdb.d, which runs every *.sh file in it.
#
# Why: the DDL files use CREATE ... IF NOT EXISTS, so a re-run skips a table or a materialized
# view (MV) that exists. A changed column or a changed MV query never reaches a running server by
# itself. The schema upgrade prints, in this order:
#   1. every migrations/*.sql file, in name order: ALTER TABLE statements that add or change
#      columns. Each one is idempotent. A migration runs before step 2, so it may only change a
#      table that an older server already has.
#   2. every 00[2-5]_*.sql file, whole. Each statement is CREATE ... IF NOT EXISTS, so this only
#      creates a table or an MV that a 00N file added after the server was installed (for
#      example call_events, call_events_mv and ping_events_call_mv, #1844 Phase 4). A new table
#      gets the retention of the file in DIR: 180 days, unless install.sh sed'd it.
#   3. for each MV in 002-005 (a file can hold more than one), `ALTER TABLE <mv> MODIFY QUERY
#      <the SELECT in its file>`. The SELECT comes from the 00N file itself, so the file stays
#      the one source of the MV query. MODIFY QUERY swaps the query in one step: no insert into
#      otel_logs is missed.
#   4. 006_curated_views.sql again. Its views are CREATE OR REPLACE, so this is idempotent. It is
#      needed because a view stores `*` (for example `ops`' `o.*`) as the columns that existed
#      when it was created: a new column or a new acct_ops member is not in the view until then.
#      A grant names the view, so a replaced view keeps its grants.
#
# Example (OpenShift, where install.sh does not run):
#   deploy/events-collector/upgrade-sql.sh \
#     | oc -n <ns> exec -i -c clickhouse <pod> -- clickhouse-client --multiquery
#
# The backfill: an MV does not re-read rows that are already stored. After an upgrade, the rows
# written before it keep the old extraction. --backfill-requests CUTOFF re-derives every
# request_events row whose event is still in otel_logs (7-day TTL) and whose time is before
# CUTOFF ('YYYY-MM-DD hh:mm:ss', UTC). It prints two statements:
#   1. DELETE the request_events rows before CUTOFF whose event_id is still in otel_logs;
#   2. INSERT those events again from otel_logs with the MV's own SELECT, one row per event_id
#      (`LIMIT 1 BY event_id`: otel_logs can hold an exporter retry twice).
# Choose CUTOFF AFTER the upgrade ran, so the new MV query wrote every row from CUTOFF on. A row
# older than the otel_logs TTL is not in otel_logs and stays as it is.
# A re-run gives the same table: it deletes and inserts the same set again. If step 2 fails, run
# both steps again. See README.md "Upgrade a running server" for the duplicate check.
#
# --backfill-calls CUTOFF does the same for the accountant.call events (#1844 Phase 4), in four
# statements: DELETE and INSERT for call_events (call_events_mv's SELECT), then DELETE and INSERT
# for the ping_events rows that ping_events_call_mv writes (event_name 'accountant.call'). Each
# call row gets the row that the MV gives it, also a row whose call.* fields the old collector
# allowlist dropped (it has no `call.detached`, which the sender writes on every call). That row
# keeps its envelope and identity, so its producer.seq is not a false gap in `gaps`. Every call_*
# column of it is NULL (call_detached false): it adds no cost and no call id. Its keep-alive row,
# if it was one, is not in ping_events, because its call.reason is gone. An inline call of such a
# row still counts once: the `calls` view takes the request's spend entry when call_events has no
# row with its call id.
set -euo pipefail

backfill=""
backfill_kind=""
case "${1:-}" in
  --backfill-requests|--backfill-calls)
    backfill_kind="$1"
    backfill="${2:-}"
    if ! [[ "$backfill" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}\ [0-9]{2}:[0-9]{2}:[0-9]{2}$ ]]; then
      echo "usage: $0 $backfill_kind 'YYYY-MM-DD hh:mm:ss' [DIR]  (UTC)" >&2
      exit 2
    fi
    shift 2
    ;;
esac
dir="${1:-$(cd "$(dirname "$0")" && pwd)/clickhouse}"

# mv_select FILE NAME: print the SELECT of the MV NAME in FILE (every line after the line `AS`
# that follows `CREATE MATERIALIZED VIEW IF NOT EXISTS NAME`, up to the first line that ends
# with `;`), without that final `;`. Fails when the layout differs, so a reshaped file cannot
# emit wrong SQL.
mv_select() {
  awk -v name="$2" '
    found == 0 && $0 == "CREATE MATERIALIZED VIEW IF NOT EXISTS " name { found = 1; next }
    found == 1 && /^TO [a-z_]+$/ { next }
    found == 1 && /^AS$/ { found = 2; next }
    found == 1 { exit 1 }
    found == 2 { print; if ($0 ~ /;[[:space:]]*$/) { found = 3; exit } }
    END { if (found != 3) exit 1 }
  ' "$1" | sed '$ s/;[[:space:]]*$//'
  # awk's exit status is lost in the pipe: check that the SELECT is there.
  [ "${PIPESTATUS[0]}" -eq 0 ]
}

# mv_names FILE: the name of each MV in FILE, in file order.
mv_names() {
  sed -n 's/^CREATE MATERIALIZED VIEW IF NOT EXISTS \([a-z_]*\)$/\1/p' "$1"
}

# backfill_select FILE NAME EVENT: the SELECT of the MV NAME, checked to end with its filter on
# EVENT, so that an appended `AND ...` narrows that filter.
backfill_select() {
  local sel
  sel=$(mv_select "$1" "$2") || { echo "$1: no MV $2 in the expected layout" >&2; return 1; }
  case "$(printf '%s\n' "$sel" | tail -1)" in
    "WHERE EventName = '$3'"*) ;;
    *) echo "$1: the SELECT of $2 does not end with its EventName filter" >&2; return 1 ;;
  esac
  printf '%s\n' "$sel"
}

if [ "$backfill_kind" = "--backfill-calls" ]; then
  cut="toDateTime64('$backfill', 3, 'UTC')"
  calls=$(backfill_select "$dir/005_call_events.sql" call_events_mv accountant.call) || exit 1
  pings=$(backfill_select "$dir/003_ping_events.sql" ping_events_call_mv accountant.call) || exit 1
  ids="SELECT LogAttributes['event_id'] FROM otel_logs
                   WHERE EventName = 'accountant.call' AND Timestamp < $cut"
  cat <<SQL
DELETE FROM call_events
WHERE at < $cut
  AND event_id IN ($ids);
INSERT INTO call_events
$calls
  AND Timestamp < $cut
LIMIT 1 BY event_id;
DELETE FROM ping_events
WHERE event_name = 'accountant.call' AND at < $cut
  AND event_id IN ($ids);
INSERT INTO ping_events
$pings
  AND Timestamp < $cut
LIMIT 1 BY event_id;
SQL
  exit 0
fi

if [ -n "$backfill" ]; then
  f="$dir/002_request_events.sql"
  sel=$(backfill_select "$f" request_events_mv accountant.request) || exit 1
  cut="toDateTime64('$backfill', 3, 'UTC')"
  cat <<SQL
DELETE FROM request_events
WHERE at < $cut
  AND event_id IN (SELECT LogAttributes['event_id'] FROM otel_logs
                   WHERE EventName = 'accountant.request' AND Timestamp < $cut);
INSERT INTO request_events
$sel
  AND Timestamp < $cut
LIMIT 1 BY event_id;
SQL
  exit 0
fi

shopt -s nullglob
[ -d "$dir/migrations" ] || { echo "$dir/migrations: no such folder" >&2; exit 1; }
for m in "$dir"/migrations/*.sql; do
  echo "-- $(basename "$m")"
  cat "$m"
  echo
done
for f in "$dir"/00[2-5]_*.sql; do
  echo "-- $(basename "$f"): create what is missing"
  cat "$f"
  echo
done
for f in "$dir"/00[2-5]_*.sql; do
  names=$(mv_names "$f")
  [ -n "$names" ] || { echo "$f: no MV in the expected layout" >&2; exit 1; }
  for name in $names; do
    sel=$(mv_select "$f" "$name") || { echo "$f: no MV $name in the expected layout" >&2; exit 1; }
    echo "-- $(basename "$f"): $name"
    echo "ALTER TABLE $name MODIFY QUERY"
    echo "$sel;"
    echo
  done
done
v="$dir/006_curated_views.sql"
[ -f "$v" ] || { echo "$v: not found" >&2; exit 1; }
echo "-- $(basename "$v")"
cat "$v"
