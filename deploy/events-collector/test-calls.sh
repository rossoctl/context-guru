#!/usr/bin/env bash
# SQL test of the accountant.call tables and views (context-guru #1844, Phase 4). It starts a
# throwaway ClickHouse container, applies clickhouse/*.sql and upgrade-sql.sh (twice), inserts
# sample otel_logs rows, and checks call_events, ping_events, calls, savings, ping_windows and
# gaps. Then it runs both backfills and checks the same numbers again. It removes the container
# at the end.
#
#   test-calls.sh            uses docker (or podman when docker is absent)
#   OCI=podman CLICKHOUSE_IMAGE=clickhouse/clickhouse-server:25.12 test-calls.sh
#
# It lives outside clickhouse/ on purpose: compose.yaml mounts that folder as ClickHouse's
# /docker-entrypoint-initdb.d, which runs every *.sh file in it.
#
# The sample, one producer, one run, one day, all in usd:
#   request R1: spend A (call.id hA, cost 1, has its own call event), spend B (no call.id,
#               cost 2, an older host), spend C (call.id hC, cost 4, its call event is lost),
#               a rewrite that applied the late call hL; booked_preset 100, booked_keepalive 50,
#               booked_manual 7, booked_defer 3
#   accountant.call: A (inline, 1), L (late, 8), K1 (keep-alive sent, plain, 16), K2 (keep-alive
#               refused), K3 (keep-alive sent, manual, 32), S (committed substitute, no cost),
#               X (a row whose call.* fields the old collector dropped)
#   accountant.ping: P1 (legacy keep-alive, sweep_question, 64)
# Each dollar counts once: calls total = 1+2+4+8+16+32+64 = 127.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
OCI="${OCI:-$(command -v docker >/dev/null 2>&1 && echo docker || echo podman)}"
IMAGE="${CLICKHOUSE_IMAGE:-clickhouse/clickhouse-server:25.12}"
name="ec-test-calls-$$"

cleanup() { "$OCI" rm -f "$name" >/dev/null 2>&1 || true; }
trap cleanup EXIT

"$OCI" run -d --name "$name" -e CLICKHOUSE_SKIP_USER_SETUP=1 "$IMAGE" >/dev/null
for _ in $(seq 1 60); do
  "$OCI" exec "$name" clickhouse-client -q 'SELECT 1' >/dev/null 2>&1 && break
  sleep 1
done

ch() { "$OCI" exec -i "$name" clickhouse-client --multiquery "$@"; }

for f in "$here"/clickhouse/*.sql; do ch < "$f"; done
"$here/upgrade-sql.sh" | ch
"$here/upgrade-sql.sh" | ch

ch <<'SQL'
INSERT INTO otel_logs (Timestamp, EventName, ResourceAttributes, LogAttributes)
SELECT now64(9) - INTERVAL 1 HOUR + toIntervalSecond(n), ev, map('service.instance.id', 'p1', 'producer.run_id', 'run1', 'service.name', 'context-guru-proxy'), mapUpdate(attrs, map('producer.seq', toString(n), 'event_id', concat('e', toString(n))))
FROM (
  SELECT 1 AS n, 'accountant.request' AS ev, map('session_hash', 's1', 'thread.id', 'main', 'request_hash', 'r1', 'cost.currency', 'usd',
    'x.context-guru-proxy.booked_preset', '100', 'x.context-guru-proxy.booked_keepalive', '50',
    'x.context-guru-proxy.booked_manual', '7', 'x.context-guru-proxy.booked_defer', '3',
    'acct.ops', '[{"kind":"spend","operator":"summary","change":"cA","call":{"model":"m","cost":1.0,"id":"hA","reason":"inline","tokens":{"input":10,"output":1}}},{"kind":"spend","operator":"summary","change":"cB","call":{"model":"m","cost":2.0}},{"kind":"spend","operator":"summary","change":"cC","call":{"model":"m","cost":4.0,"id":"hC"}},{"kind":"rewrite","operator":"summary","change":"cR","applied_call":"hL"}]') AS attrs
  UNION ALL SELECT 2, 'accountant.call', map('session_hash', 's1', 'thread.id', 'main', 'call.id', 'hA', 'call.parent_request_hash', 'r1', 'call.reason', 'inline', 'call.component', 'summary', 'call.purpose', 'summary', 'call.outcome', 'sent', 'call.model', 'm', 'call.tokens', '{"input":10,"cache_read":0,"cache_write_5m":0,"cache_write_1h":0,"output":1}', 'call.detached', 'false', 'call.status', '200', 'call.latency_ms', '120', 'call.cost', '1', 'call.currency', 'usd')
  UNION ALL SELECT 3, 'accountant.call', map('session_hash', 's1', 'thread.id', 'main', 'call.id', 'hL', 'call.parent_request_hash', 'r1', 'call.reason', 'deferred', 'call.outcome', 'failed', 'call.detached', 'true', 'call.status', '400', 'call.error_kind', 'upstream_error', 'call.error.provider_type', 'invalid_request_error', 'call.error.class', 'prompt_too_long', 'call.error.prompt_tokens', '210000', 'call.error.limit_tokens', '200000', 'call.cost', '8', 'call.currency', 'usd')
  UNION ALL SELECT 4, 'accountant.call', map('session_hash', 's1', 'thread.id', 'main', 'tenant_hash', 't1', 'user_hash', 'u1', 'project_hash', 'p1h', 'thread.parent', 'main0', 'call.reason', 'keepalive', 'call.outcome', 'sent', 'call.tokens', '{"input":0,"cache_read":1000,"cache_write_5m":0,"cache_write_1h":0,"output":1}', 'call.detached', 'false', 'call.status', '200', 'call.latency_ms', '900', 'call.cost', '16', 'call.currency', 'usd', 'call.keepalive.window', 'w1', 'call.keepalive.kind', 'plain', 'call.keepalive.index', '1', 'call.keepalive.scheduled_offset_ms', '270000', 'call.keepalive.prefix_tokens', '1000', 'call.keepalive.projected_cost', '15')
  UNION ALL SELECT 5, 'accountant.call', map('session_hash', 's1', 'thread.id', 'main', 'call.reason', 'keepalive', 'call.outcome', 'refused', 'call.detached', 'false', 'call.keepalive.window', 'w1', 'call.keepalive.kind', 'plain', 'call.keepalive.index', '2', 'call.keepalive.refuse_reason', 'max_pings')
  UNION ALL SELECT 6, 'accountant.call', map('session_hash', 's1', 'thread.id', 'main', 'call.reason', 'keepalive', 'call.outcome', 'sent', 'call.detached', 'false', 'call.cost', '32', 'call.currency', 'usd', 'call.keepalive.window', 'w1', 'call.keepalive.kind', 'manual', 'call.keepalive.index', '3')
  UNION ALL SELECT 7, 'accountant.call', map('session_hash', 's1', 'thread.id', 'main', 'call.id', 'hS', 'call.reason', 'substitute', 'call.purpose', 'summary', 'call.outcome', 'sent', 'call.detached', 'true', 'call.tokens', '{"input":5,"cache_read":0,"cache_write_5m":0,"cache_write_1h":0,"output":50}')
  UNION ALL SELECT 8, 'accountant.call', map('session_hash', 's1', 'thread.id', 'main')
  UNION ALL SELECT 9, 'accountant.ping', map('session_hash', 's2', 'thread.id', 'main', 'tenant_hash', 't2', 'user_hash', 'u2', 'project_hash', 'p2h', 'thread.parent', 'main1', 'cg.ping.window', 'w2', 'cg.ping.kind', 'sweep_question', 'cg.ping.index', '1', 'cg.ping.outcome', 'sent', 'cg.ping.cost', '64', 'cg.ping.currency', 'usd', 'cg.ping.tokens', '{"input":0,"cache_read":500,"cache_write_5m":0,"cache_write_1h":0,"output":2}')
);
SQL

fails=0
expect() { # expect LABEL WANT SQL
  local got
  got=$(ch -q "$3" | tr '\t\n' ' ' | sed 's/ *$//')
  if [ "$got" = "$2" ]; then
    echo "ok    $1: $got"
  else
    echo "FAIL  $1: got '$got', want '$2'"
    fails=$((fails + 1))
  fi
}

checks() {
  expect "call_events rows" "7" "SELECT count() FROM call_events"
  expect "call_events fields of L" "hL r1 deferred failed 400 upstream_error invalid_request_error prompt_too_long 210000 200000 true 8 usd" \
    "SELECT call_id, call_parent_request_hash, call_reason, call_outcome, call_status, call_error_kind, call_error_provider_type, call_error_class, call_error_prompt_tokens, call_error_limit_tokens, call_detached, call_cost, call_currency FROM call_events WHERE call_id = 'hL'"
  expect "call_events keep-alive fields of K1" "w1 plain 1 270000 1000 15 1000" \
    "SELECT call_keepalive_window, call_keepalive_kind, call_keepalive_index, call_keepalive_scheduled_offset_ms, call_keepalive_prefix_tokens, call_keepalive_projected_cost, call_tokens_cache_read FROM call_events WHERE call_keepalive_index = 1"
  expect "ping_events rows by event name" "accountant.call 3 accountant.ping 1" \
    "SELECT event_name, count() FROM ping_events GROUP BY event_name ORDER BY event_name"
  expect "ping_events row of K2" "w1 plain 2 refused max_pings \\N" \
    "SELECT cg_ping_window, cg_ping_kind, cg_ping_index, cg_ping_outcome, cg_ping_refuse_reason, cg_ping_cost FROM ping_events WHERE cg_ping_index = 2"
  expect "ping_events row of K1" "sent 200 900 1000 16 usd 15 270000" \
    "SELECT cg_ping_outcome, cg_ping_status, cg_ping_latency_ms, cg_ping_tokens_cache_read, cg_ping_cost, cg_ping_currency, cg_ping_projected_cost, cg_ping_scheduled_offset_ms FROM ping_events WHERE cg_ping_window = 'w1' AND cg_ping_index = 1"
  # context-guru#1915: tenant_hash, user_hash, project_hash and thread_parent on a keep-alive
  # sent as accountant.call (K1, ping_events_call_mv) and on an accountant.ping row (P1,
  # ping_events_mv).
  expect "ping_events identity of K1 (accountant.call)" "t1 u1 p1h main0" \
    "SELECT tenant_hash, user_hash, project_hash, thread_parent FROM ping_events WHERE cg_ping_window = 'w1' AND cg_ping_index = 1"
  expect "ping_events identity of P1 (accountant.ping)" "t2 u2 p2h main1" \
    "SELECT tenant_hash, user_hash, project_hash, thread_parent FROM ping_events WHERE cg_ping_window = 'w2'"
  expect "calls ping row tenant_hash, project_hash" "t2 p2h" \
    "SELECT tenant_hash, project_hash FROM calls WHERE source = 'ping'"
  expect "acct_ops call_id, call_reason, applied_call" "[('hA','inline',NULL),(NULL,NULL,NULL),('hC',NULL,NULL),(NULL,NULL,'hL')]" \
    "SELECT arrayMap(o -> (o.call_id, o.call_reason, o.applied_call), acct_ops) FROM request_events"
  expect "calls rows by source" "call 7 op 2 ping 1" "SELECT source, count() FROM calls GROUP BY source ORDER BY source"
  expect "calls op rows: B (no call.id) and C (no call event), not A" "2 \\N r1 4 hC r1" \
    "SELECT cost, call_id, parent_request_hash FROM calls WHERE source = 'op' ORDER BY cost"
  expect "calls total cost, each dollar once" "127 usd" "SELECT sum(cost), any(currency) FROM calls WHERE cost IS NOT NULL"
  expect "calls cost by reason" "deferred 8 inline 1 keepalive 112 substitute 0 \\N 6" \
    "SELECT reason, sum(coalesce(cost, 0)) FROM calls WHERE reason IS NOT NULL OR source != 'call' GROUP BY reason ORDER BY reason NULLS LAST"
  expect "calls ping row purpose" "sweep_question keepalive w2" \
    "SELECT purpose, reason, keepalive_window FROM calls WHERE source = 'ping'"
  expect "savings" "p1 usd 100 50 15 80 85 -30 7 3 65" \
    "SELECT producer_id, currency, booked_preset, booked_keepalive, call_cost, keepalive_cost, saving_preset, saving_keepalive, saving_manual, saving_defer, total_saved FROM savings"
  expect "ping_windows" "w1 2 1 0 48 1 w2 1 0 0 64 0" \
    "SELECT window, sent, refused, failed, total_cost, manual FROM ping_windows ORDER BY window"
  expect "gaps (no false gap from a call or its ping_events copy)" "" "SELECT * FROM gaps"
  expect "pings view reads both event names" "4" "SELECT count() FROM pings"
}

echo "== live MVs"
checks

cut=$(ch -q "SELECT formatDateTime(now() + INTERVAL 1 MINUTE, '%Y-%m-%d %H:%i:%S', 'UTC')")
"$here/upgrade-sql.sh" --backfill-calls "$cut" | ch
"$here/upgrade-sql.sh" --backfill-requests "$cut" | ch
echo "== after --backfill-calls and --backfill-requests"
checks
for t in call_events ping_events request_events; do
  expect "no event has 2 rows in $t" "" "SELECT event_id FROM $t GROUP BY event_id HAVING count() > 1"
done

[ "$fails" -eq 0 ] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
