#!/usr/bin/env bash
# Print the SQL that brings a RUNNING events ClickHouse to the schema in this folder. It only
# prints SQL: pipe it into clickhouse-client. It never connects to a server itself.
#
#   upgrade-sql.sh [DIR]                       schema upgrade (idempotent; install.sh runs it)
#   upgrade-sql.sh --backfill-requests CUTOFF [DIR]
#                                              re-derive request_events rows from otel_logs
#
# DIR is the folder with the 00N_*.sql files and migrations/ (default: clickhouse/ next to this
# script). The script lives outside clickhouse/ on purpose: compose.yaml mounts that folder as
# ClickHouse's /docker-entrypoint-initdb.d, which runs every *.sh file in it.
#
# Why: the DDL files use CREATE ... IF NOT EXISTS, so a re-run skips a table or a materialized
# view (MV) that exists. A changed column or a changed MV query never reaches a running server by
# itself. The schema upgrade prints, in this order:
#   1. every migrations/*.sql file, in name order: ALTER TABLE statements that add or change
#      columns. Each one is idempotent.
#   2. for each MV in 002-005, `ALTER TABLE <mv> MODIFY QUERY <the SELECT in its file>`. The
#      SELECT comes from the 00N file itself, so the file stays the one source of the MV query.
#      MODIFY QUERY swaps the query in one step: no insert into otel_logs is missed.
#   3. 006_curated_views.sql again. Its views are CREATE OR REPLACE, so this is idempotent. It is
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
set -euo pipefail

backfill=""
if [ "${1:-}" = "--backfill-requests" ]; then
  backfill="${2:-}"
  if ! [[ "$backfill" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}\ [0-9]{2}:[0-9]{2}:[0-9]{2}$ ]]; then
    echo "usage: $0 --backfill-requests 'YYYY-MM-DD hh:mm:ss' [DIR]  (UTC)" >&2
    exit 2
  fi
  shift 2
fi
dir="${1:-$(cd "$(dirname "$0")" && pwd)/clickhouse}"

# mv_select FILE: print the SELECT of the one MV in FILE (everything after the line `AS` that
# follows `CREATE MATERIALIZED VIEW IF NOT EXISTS <name>`, up to the end of the file), without
# its final `;`. Fails when the layout differs, so a reshaped file cannot emit wrong SQL.
mv_select() {
  awk '
    found == 0 && /^CREATE MATERIALIZED VIEW IF NOT EXISTS [a-z_]+$/ { found = 1; next }
    found == 1 && /^TO [a-z_]+$/ { next }
    found == 1 && /^AS$/ { found = 2; next }
    found == 2 { print }
    END { if (found != 2) exit 1 }
  ' "$1" | sed '$ s/;[[:space:]]*$//'
}

mv_name() {
  sed -n 's/^CREATE MATERIALIZED VIEW IF NOT EXISTS \([a-z_]*\)$/\1/p' "$1"
}

if [ -n "$backfill" ]; then
  f="$dir/002_request_events.sql"
  sel=$(mv_select "$f") || { echo "$f: no MV in the expected layout" >&2; exit 1; }
  case "$sel" in
    *"WHERE EventName = 'accountant.request'") ;;
    *) echo "$f: the MV SELECT does not end with its EventName filter" >&2; exit 1 ;;
  esac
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
  name=$(mv_name "$f")
  [ -n "$name" ] || { echo "$f: no MV in the expected layout" >&2; exit 1; }
  sel=$(mv_select "$f") || { echo "$f: no MV in the expected layout" >&2; exit 1; }
  echo "-- $(basename "$f"): $name"
  echo "ALTER TABLE $name MODIFY QUERY"
  echo "$sel;"
  echo
done
v="$dir/006_curated_views.sql"
[ -f "$v" ] || { echo "$v: not found" >&2; exit 1; }
echo "-- $(basename "$v")"
cat "$v"
