#!/usr/bin/env bash
# Prove upgrade-sql.sh brings an OLD schema to the SAME state as a fresh install of the
# CURRENT one.
#
#   ./ci-upgrade-test.sh OLD_CLICKHOUSE_DIR
#
# OLD_CLICKHOUSE_DIR holds the 00N_*.sql files (and a migrations/ folder) of an earlier commit,
# for example the merge base's clickhouse/ folder on a PR. This script never checks out that
# commit itself -- the caller does, with plain git, and passes the path.
#
# context-guru#1854 item 8: upgrade-sql.sh (#1852) was tested once, by hand, locally. This runs
# it in CI on every PR that touches clickhouse/*.sql or upgrade-sql.sh itself:
#   1. start ClickHouse A, apply OLD_CLICKHOUSE_DIR's *.sql in order (the same way install.sh's
#      apply_ddl does: one file at a time, over clickhouse-client --multiquery, not via
#      /docker-entrypoint-initdb.d -- that mechanism restarts the server when it is done, and a
#      script that only waits for the FIRST "ready" races that restart against the big DDL files
#      still loading, confirmed live: a ready check right after start saw 5 of the schema's 27
#      tables);
#   2. pipe THIS checkout's ./upgrade-sql.sh into A -- the real upgrade path (install.sh and the
#      OpenShift README section both just pipe its stdout into clickhouse-client);
#   3. start ClickHouse B, apply THIS checkout's clickhouse/*.sql the same way (a fresh install
#      of the new schema);
#   4. dump every table/view's `SHOW CREATE TABLE` from both and diff them.
# A real column, MV query or view difference between "upgraded" and "fresh" shows up as a diff.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
OLD_DIR="${1:?usage: ci-upgrade-test.sh OLD_CLICKHOUSE_DIR}"
OLD_DIR="$(cd "$OLD_DIR" && pwd)"
IMAGE="${CLICKHOUSE_IMAGE:-clickhouse/clickhouse-server:25.12}"

cleanup() { docker rm -f ci-ch-old ci-ch-fresh >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup

wait_ready() {
  local name="$1" i=0
  until docker exec "$name" clickhouse-client --query 'SELECT 1' >/dev/null 2>&1; do
    i=$((i + 1))
    if [ "$i" -ge 60 ]; then echo "$name did not become ready in 60s" >&2; docker logs "$name" >&2; exit 1; fi
    sleep 1
  done
}

apply_ddl() {
  local name="$1" dir="$2" f
  for f in "$dir"/*.sql; do
    if ! docker exec -i "$name" clickhouse-client --multiquery < "$f" >/tmp/ci-ddl-out 2>&1; then
      echo "$name: $(basename "$f") failed:" >&2
      cat /tmp/ci-ddl-out >&2
      exit 1
    fi
  done
}

dump_schema() {
  local name="$1"
  local t
  for t in $(docker exec "$name" clickhouse-client --query \
      "SELECT name FROM system.tables WHERE database = 'default' ORDER BY name"); do
    echo "-- $t"
    docker exec "$name" clickhouse-client --query "SHOW CREATE TABLE \`$t\`"
  done
}

echo "Starting ClickHouse A (old schema: $OLD_DIR)..."
docker run -d --name ci-ch-old -e CLICKHOUSE_SKIP_USER_SETUP=1 "$IMAGE" >/dev/null
wait_ready ci-ch-old
apply_ddl ci-ch-old "$OLD_DIR"

echo "Upgrading A with this checkout's upgrade-sql.sh..."
# A file, not a process substitution: `< <(...)` runs upgrade-sql.sh in the background and
# "set -e" never sees its exit status, so a partial print would apply partial SQL silently.
"$HERE/upgrade-sql.sh" >/tmp/ci-upgrade-sql.sql
docker exec -i ci-ch-old clickhouse-client --multiquery < /tmp/ci-upgrade-sql.sql

echo "Starting ClickHouse B (fresh install of this checkout's schema)..."
docker run -d --name ci-ch-fresh -e CLICKHOUSE_SKIP_USER_SETUP=1 "$IMAGE" >/dev/null
wait_ready ci-ch-fresh
apply_ddl ci-ch-fresh "$HERE/clickhouse"

dump_schema ci-ch-old > /tmp/ci-upgrade-old.sql
dump_schema ci-ch-fresh > /tmp/ci-upgrade-fresh.sql

if ! diff -u /tmp/ci-upgrade-fresh.sql /tmp/ci-upgrade-old.sql; then
  echo "FAIL: an upgraded schema differs from a fresh install of the same schema (fresh vs upgraded, above)." >&2
  exit 1
fi
echo "Upgraded schema matches a fresh install."
