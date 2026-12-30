#!/usr/bin/env bash
# Install the events-collector stack on a server: an OpenTelemetry Collector, ClickHouse, a
# Grafana dashboard and a small event-download service, in containers. Idempotent: safe to
# re-run after a change to a config file. This is a DIFFERENT stack from deploy/central/
# (push-based metrics) -- it carries accountant#85 structural events (one record per
# request/ping/signal/stats), stored for research queries.
#
#   sudo ./install.sh install                       write the config, make the state, start the stack
#   sudo ./install.sh status                         containers, table row counts
#   sudo ./install.sh account add|remove|list NAME   per-researcher read-only ClickHouse accounts (events.md §9.1)
#   sudo ./install.sh remove                         drop the containers, KEEP the data
#   sudo EVENTS_HOST=events.example.com ./install.sh nginx
#                                                     install the TLS front end (needs nginx and a certificate)
#
# (token add|revoke|list are OFF: the collector does not check tokens today. See README.md.)
#
# Both hosts (Cortex and context-guru) export to this ONE collector, over OTLP/HTTP. Authentication
# is off (see otel-collector.yml and README.md, "Access"); the only protection is that the
# collector speaks plain HTTP on a private network, behind the TLS front end this script's `nginx`
# command installs for any remote host.
#
# NOTHING here is published except the collector's OTLP port, the download service's port and
# Grafana (loopback only, same as deploy/central/'s). ClickHouse itself sits on a private
# container network; a researcher reaches it through their own account's client, using an ssh
# tunnel or a VPN/SSO front end (see README.md, "Access" and "Dashboard and event download").
# Grafana's own ClickHouse account (read-only, the curated views only) is created and kept the
# same automatic way the collector's and the download service's accounts are -- no `account add`
# step needed for it.

set -euo pipefail

EC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ETC="${EVENTS_ETC:-/etc/events-collector}"
STATE="${EVENTS_STATE:-/var/lib/events-collector}"
NET=events-collector

OTELCOL_IMAGE="${OTELCOL_IMAGE:-docker.io/otel/opentelemetry-collector-contrib:0.165.0}"
# Must be >= 25.12: clickhouse/007's typed tables set `nullable_serialization_version =
# 'allow_sparse'` (events.md §9.1), a setting that does not exist before that version.
CLICKHOUSE_IMAGE="${CLICKHOUSE_IMAGE:-docker.io/clickhouse/clickhouse-server:25.12}"
# The collector's one OTLP port on the host. Change it if something else holds it. 4320 is chosen
# to not collide with deploy/central/'s 4318 (Cortex)/4319 (context-guru) on a shared machine.
EVENTS_PORT="${EVENTS_PORT:-4320}"
# The download-event service's port on the host (dashboard download link, see README.md). Not
# meant to be reached directly: nginx.example.conf's /events/download location is the real front
# door for a remote browser.
EVENTS_DOWNLOAD_PORT="${EVENTS_DOWNLOAD_PORT:-8124}"
PYTHON_IMAGE="${PYTHON_IMAGE:-docker.io/python:3.12-slim}"
GRAFANA_IMAGE="${GRAFANA_IMAGE:-docker.io/grafana/grafana:11.6.0}"
# deploy/central/'s own Grafana uses 3001 by default; this stack's default keeps the two apart on
# a machine that runs both.
GRAFANA_PORT="${GRAFANA_PORT:-3002}"
# Where the collector listens on the host. Loopback by default: a TLS front end on this host
# forwards to it. Set to 0.0.0.0 only if the front end is on another machine.
BIND="${BIND:-127.0.0.1}"
# The user the collector image runs as. It must be able to read the files replace_file writes
# (the collector config, certs, ...); also used by the dormant token code (cmd_token) for the
# token file, should authentication ever come back.
COLLECTOR_UID="${COLLECTOR_UID:-10001}"
# Retention (days) for each typed table. otel_logs' own TTL is fixed at 7 days in the DDL itself
# (events.md §9.1) and is never sed'd by this script.
REQUEST_EVENTS_RETENTION_DAYS="${REQUEST_EVENTS_RETENTION_DAYS:-180}"
PING_EVENTS_RETENTION_DAYS="${PING_EVENTS_RETENTION_DAYS:-180}"
SIGNAL_EVENTS_RETENTION_DAYS="${SIGNAL_EVENTS_RETENTION_DAYS:-180}"
STATS_EVENTS_RETENTION_DAYS="${STATS_EVENTS_RETENTION_DAYS:-180}"
CALL_EVENTS_RETENTION_DAYS="${CALL_EVENTS_RETENTION_DAYS:-180}"

say() { printf '\n\033[1m%s\033[0m\n' "$*"; }
ok()  { printf '  \033[32m✓\033[0m %s\n' "$*"; }
FAILS=0
no()  { printf '  \033[31m✗\033[0m %s\n' "$*"; FAILS=$((FAILS+1)); }
warn(){ printf '  \033[33m!\033[0m %s\n' "$*"; }
return_fails() {
  [ "$FAILS" -eq 0 ] && return 0
  printf '\n\033[31m%d check(s) failed above.\033[0m\n' "$FAILS" >&2
  return 1
}

need_root() { [ "$(id -u)" = 0 ] || { echo "run this with sudo" >&2; exit 1; }; }

oci_runtime() {
  if command -v podman >/dev/null 2>&1; then echo podman
  elif command -v docker >/dev/null 2>&1; then echo docker
  else return 1; fi
}

require_oci() {
  if ! OCI=$(oci_runtime); then
    no "no container runtime. Install one: sudo dnf -y install podman"
    exit 1
  fi
}

# A name is used in a file name, a ClickHouse identifier and a log line. Allow only what is safe
# in all three.
valid_name() { [[ "$1" =~ ^[A-Za-z][A-Za-z0-9_]{0,62}$ ]]; }

# replace_file SRC DEST MODE: put SRC at DEST so that DEST is always either the old file or the
# whole new one (see deploy/central/install.sh for the full rationale -- same function here).
replace_file() {
  local src="$1" dest="$2" mode="$3" new
  new=$(mktemp "$dest.XXXXXX") || return 1
  if ! { cat "$src" > "$new" && chmod "$mode" "$new" && chown "$COLLECTOR_UID:$COLLECTOR_UID" "$new"; }; then
    rm -f "$new"
    echo "could not write $dest; the old file is unchanged" >&2
    return 1
  fi
  mv -f "$new" "$dest"
}

tokens_file() { echo "$ETC/tokens/events.txt"; }

# Render the per-table retention into a scratch copy of the DDL, the same sed-at-apply idiom
# deploy/central/install.sh's cmd_nginx uses for the host/cert paths. The DDL ships with
# `INTERVAL 180 DAY` as its literal default; this only changes it when the operator's setting
# differs from that default.
render_ddl() {
  local dst="$1"
  install -d -m0755 "$dst"
  install -m0644 "$EC_DIR"/clickhouse/*.sql "$dst/"
  install -d -m0755 "$dst/migrations"
  install -m0644 "$EC_DIR"/clickhouse/migrations/*.sql "$dst/migrations/"
  sed -i "s/INTERVAL 180 DAY  -- REQUEST_EVENTS_RETENTION_DAYS.*/INTERVAL ${REQUEST_EVENTS_RETENTION_DAYS} DAY/" "$dst/002_request_events.sql"
  sed -i "s/INTERVAL 180 DAY  -- PING_EVENTS_RETENTION_DAYS.*/INTERVAL ${PING_EVENTS_RETENTION_DAYS} DAY/" "$dst/003_ping_events.sql"
  sed -i "s/INTERVAL 180 DAY  -- SIGNAL_EVENTS_RETENTION_DAYS.*/INTERVAL ${SIGNAL_EVENTS_RETENTION_DAYS} DAY/" "$dst/004_signal_events.sql"
  sed -i "s/INTERVAL 180 DAY  -- STATS_EVENTS_RETENTION_DAYS.*/INTERVAL ${STATS_EVENTS_RETENTION_DAYS} DAY/" "$dst/005_stats_events.sql"
  sed -i "s/INTERVAL 180 DAY  -- CALL_EVENTS_RETENTION_DAYS.*/INTERVAL ${CALL_EVENTS_RETENTION_DAYS} DAY/" "$dst/005_call_events.sql"
}

# Render clickhouse-config/download-url.xml's committed macro value (http://localhost:8124) into
# a scratch copy that carries the REAL EVENTS_DOWNLOAD_PORT, the same sed-at-apply idiom
# render_ddl uses above. This is what makes the dashboard's download link (context-guru#1887,
# grafana/gen_dashboards.py's download_url_var()) track a changed EVENTS_DOWNLOAD_PORT instead of
# breaking -- see that file's own header comment.
render_download_url_macro() {
  local dst="$1"
  install -d -m0755 "$dst"
  install -m0644 "$EC_DIR/clickhouse-config/download-url.xml" "$dst/download-url.xml"
  sed -i "s#http://localhost:8124#http://localhost:${EVENTS_DOWNLOAD_PORT}#" "$dst/download-url.xml"
}

# --- install ---------------------------------------------------------------------------------

cmd_install() {
  need_root
  require_oci
  say "Container runtime"
  ok "$OCI ($($OCI --version 2>/dev/null | head -1))"

  say "Configuration"
  install -d -m0755 "$ETC" "$ETC/grafana/dashboards" \
    "$ETC/grafana/provisioning/datasources" "$ETC/grafana/provisioning/dashboards"
  install -m0644 "$EC_DIR/otel-collector.yml" "$ETC/otel-collector.yml"
  render_ddl "$ETC/clickhouse"
  # ClickHouse server config that limits its own system logs (README.md, "ClickHouse system logs")
  # and sizes it for a small pod (README.md, "Sizing for a small pod").
  install -d -m0755 "$ETC/clickhouse-config"
  install -m0644 "$EC_DIR/clickhouse-config/system-logs.xml" "$EC_DIR/clickhouse-config/no-query-profiler.xml" \
    "$EC_DIR/clickhouse-config/small-pod.xml" "$EC_DIR/clickhouse-config/small-pod-profile.xml" \
    "$ETC/clickhouse-config/"
  render_download_url_macro "$ETC/clickhouse-config"
  install -m0644 "$EC_DIR"/grafana/provisioning/datasources/*.yml "$ETC/grafana/provisioning/datasources/"
  install -m0644 "$EC_DIR"/grafana/provisioning/dashboards/*.yml "$ETC/grafana/provisioning/dashboards/"
  install -m0644 "$EC_DIR"/grafana/dashboards/*.json "$ETC/grafana/dashboards/"
  install -m0644 "$EC_DIR/download-event.py" "$ETC/download-event.py"
  ok "$ETC"

  say "Authentication"
  # OFF on purpose, to keep the first deployment simple -- the same choice deploy/central/ already
  # made. The collector accepts any push that reaches it, so the protection is TLS and the private
  # network only. See README.md for what this means and for the issue that tracks real
  # authentication.
  warn "authentication is OFF: the collector accepts any push that reaches it"

  say "State"
  install -d -m0755 "$STATE"
  # The ClickHouse image's own entrypoint chowns its data dir; no fixed uid needed here.
  install -d -m0755 "$STATE/clickhouse"
  # Grafana's image does not chown its own volume (same as deploy/central/'s): 472:0 is its
  # own image's fixed uid/gid.
  install -d -m0755 -o 472 -g 0 "$STATE/grafana"
  # The collector's disk-backed sending_queue (otel-collector.yml's file_storage/events_queue):
  # queued batches survive ec-collector restarting while ClickHouse is down (context-guru#1854
  # item 7), not just a live retry loop. The collector image runs as $COLLECTOR_UID (see its own
  # comment, above), not root: the bbolt file the extension opens here needs that uid to own the
  # directory, or the collector fails to start.
  install -d -m0755 -o "$COLLECTOR_UID" -g "$COLLECTOR_UID" "$STATE/collector-queue"
  ok "$STATE/clickhouse, $STATE/grafana, $STATE/collector-queue"

  say "Network"
  $OCI network inspect "$NET" >/dev/null 2>&1 || $OCI network create "$NET" >/dev/null
  ok "$NET (private)"

  start_clickhouse
  wait_for_clickhouse
  upgrade_existing_schema
  apply_ddl
  upgrade_schema
  add_missing_indexes
  create_collector_account
  start_collector
  create_download_account
  start_download
  create_grafana_account
  start_grafana

  say "Next"
  echo "  sudo $0 status"
  echo "  Authentication is off today: the stack does not check a token (see README.md)."
  echo "  sudo $0 account add <researcher-name>"
  echo "  Reach the dashboard at $BIND:$GRAFANA_PORT (ssh -L, or your own VPN/SSO front end)."
  echo "  Tunnel $BIND:$EVENTS_DOWNLOAD_PORT too, to local port $EVENTS_DOWNLOAD_PORT: the dashboard's"
  echo "  download link reads http://localhost:$EVENTS_DOWNLOAD_PORT from ClickHouse's events_download_url"
  echo "  macro (see README.md, \"Dashboard and event download\")."
  echo "  Put TLS in front of $BIND:$EVENTS_PORT and $BIND:$EVENTS_DOWNLOAD_PORT (nginx.example.conf)."
  return_fails
}

start_clickhouse() {
  say "ClickHouse"
  $OCI rm -f ec-clickhouse >/dev/null 2>&1 || true
  $OCI run -d --name ec-clickhouse --network "$NET" --network-alias clickhouse --restart=unless-stopped \
    -e CLICKHOUSE_SKIP_USER_SETUP=1 \
    -v "$STATE/clickhouse:/var/lib/clickhouse:Z" \
    -v "$ETC/clickhouse-config/system-logs.xml:/etc/clickhouse-server/config.d/system-logs.xml:ro,Z" \
    -v "$ETC/clickhouse-config/no-query-profiler.xml:/etc/clickhouse-server/users.d/no-query-profiler.xml:ro,Z" \
    -v "$ETC/clickhouse-config/small-pod.xml:/etc/clickhouse-server/config.d/small-pod.xml:ro,Z" \
    -v "$ETC/clickhouse-config/small-pod-profile.xml:/etc/clickhouse-server/users.d/small-pod-profile.xml:ro,Z" \
    -v "$ETC/clickhouse-config/download-url.xml:/etc/clickhouse-server/config.d/download-url.xml:ro,Z" \
    "$CLICKHOUSE_IMAGE" >/dev/null
  ok "ec-clickhouse (private)"
}

wait_for_clickhouse() {
  say "Waiting for ClickHouse"
  local i=0
  until $OCI exec ec-clickhouse clickhouse-client --query 'SELECT 1' >/dev/null 2>&1; do
    i=$((i+1))
    if [ "$i" -ge 60 ]; then no "ClickHouse did not become ready in 60s: $OCI logs ec-clickhouse"; exit 1; fi
    sleep 1
  done
  ok "ClickHouse answers queries"
}

# The DDL's own CREATE TABLE/VIEW ... IF NOT EXISTS makes this safe to re-run: a re-install only
# re-applies statements that already match, and a changed file applies its new definition (a
# VIEW's CREATE OR REPLACE would be needed for a column-shape change to an existing MV target --
# noted in README.md's "Not built yet", since a real migration tool is out of scope here).
apply_ddl() {
  say "Schema"
  local f
  for f in "$ETC"/clickhouse/*.sql; do
    if $OCI exec -i ec-clickhouse clickhouse-client --multiquery < "$f" >/dev/null 2>/tmp/ec-ddl-err; then
      ok "$(basename "$f")"
    else
      no "$(basename "$f") failed: $(tail -5 /tmp/ec-ddl-err)"
    fi
  done
  rm -f /tmp/ec-ddl-err
  return_fails
}

# apply_ddl's CREATE ... IF NOT EXISTS skips a table or a materialized view that exists, so a
# changed column or MV query does not reach a server installed earlier. upgrade-sql.sh
# prints the idempotent upgrade: the migrations/*.sql column changes, `ALTER TABLE <mv> MODIFY
# QUERY` from each 00[2-5] file, and 006's views again. On a fresh install each step is a no-op.
# It does not backfill old rows: that is a manual step (README.md, "Upgrade a running server").
# On a server installed earlier, a 00N file can need a migration first: for example 003's
# ping_events_call_mv writes the column event_name that migration 0002 adds, and 006's views read
# new acct_ops members. So run the upgrade BEFORE apply_ddl when the schema exists. upgrade-sql.sh
# runs the migrations first and then creates what is missing. On a fresh server this step does
# nothing: the migrations need the tables that apply_ddl creates.
upgrade_existing_schema() {
  if [ "$($OCI exec ec-clickhouse clickhouse-client --query 'EXISTS TABLE request_events' 2>/dev/null)" = "1" ]; then
    upgrade_schema
  fi
}

upgrade_schema() {
  say "Schema upgrade"
  if "$EC_DIR/upgrade-sql.sh" "$ETC/clickhouse" \
      | $OCI exec -i ec-clickhouse clickhouse-client --multiquery >/dev/null 2>/tmp/ec-up-err; then
    ok "columns, materialized views, curated views"
  else
    no "schema upgrade failed: $(tail -5 /tmp/ec-up-err)"
  fi
  rm -f /tmp/ec-up-err
  return_fails
}

# idx_event_id (clickhouse/001_otel_logs.sql) lives inside CREATE TABLE IF NOT EXISTS, so
# apply_ddl's re-run is a no-op for it on a server that already has otel_logs -- any install from
# before this index existed. ADD INDEX IF NOT EXISTS makes the first statement idempotent; MATERIALIZE
# INDEX has no IF NOT EXISTS of its own (ClickHouse's grammar refuses it -- confirmed against a real
# 25.12 server), but re-materializing an index that is already current is itself a cheap no-op, so
# running it unconditionally on every install, fresh or upgraded, is still safe.
add_missing_indexes() {
  say "Indexes"
  if $OCI exec -i ec-clickhouse clickhouse-client --multiquery >/dev/null 2>/tmp/ec-idx-err <<'SQL'
ALTER TABLE otel_logs ADD INDEX IF NOT EXISTS idx_event_id LogAttributes['event_id'] TYPE bloom_filter(0.01) GRANULARITY 1;
ALTER TABLE otel_logs MATERIALIZE INDEX idx_event_id;
SQL
  then
    ok "otel_logs.idx_event_id"
  else
    no "could not add/materialize idx_event_id: $(tail -5 /tmp/ec-idx-err)"
  fi
  rm -f /tmp/ec-idx-err
  return_fails
}

# The collector's own ClickHouse account: INSERT-only on otel_logs (clickhouse/007_access.sql),
# never the all-privileged `default` user the image starts with (CLICKHOUSE_SKIP_USER_SETUP=1
# above leaves `default` with an empty password and full rights). The password is generated ONCE
# and persisted at $ETC/clickhouse-collector-credentials (0600, root-only): a reinstall re-reads
# it rather than regenerating, so the collector's own container (started fresh every reinstall via
# start_collector, further down) always gets a password that still matches the account ClickHouse
# already has on disk.
collector_credentials_file() { echo "$ETC/clickhouse-collector-credentials"; }

create_collector_account() {
  say "Collector's ClickHouse account"
  local f; f=$(collector_credentials_file)
  local pw
  if [ -s "$f" ]; then
    pw=$(cat "$f")
    ok "reusing the existing password at $f"
  else
    pw=$(head -c 32 /dev/urandom | base64 | tr -d '/+=\n')
    local new; new=$(mktemp "$f.XXXXXX")
    printf '%s' "$pw" > "$new" && chmod 0600 "$new" && mv -f "$new" "$f"
    ok "generated a new password, saved at $f"
  fi
  # The query goes in through stdin, not --query: a password in argv is visible in
  # /proc/<pid>/cmdline to any local user while the exec runs (same rationale as the env-file
  # password below). clickhouse-client reads one statement from stdin when run with no --query.
  printf '%s' "CREATE USER IF NOT EXISTS events_collector IDENTIFIED WITH sha256_password BY '$pw'" \
    | $OCI exec -i ec-clickhouse clickhouse-client
  $OCI exec ec-clickhouse clickhouse-client --query "GRANT INSERT ON default.otel_logs TO events_collector"
  # SELECT too, not INSERT-only: each materialized view in 002-005 (6 today) pushes by running its
  # own SELECT against the just-inserted block, AS THE INSERTING USER -- confirmed live (the
  # collector's own INSERT failed with "Not enough privileges ... SELECT(...) ON default.otel_logs"
  # until this was added). Still no SELECT anywhere else: not on the typed tables, not on the
  # curated views, and no INSERT anywhere else either.
  $OCI exec ec-clickhouse clickhouse-client --query "GRANT SELECT ON default.otel_logs TO events_collector"
  ok "events_collector: INSERT + SELECT on otel_logs only (SELECT is required for the MVs' own push)"
}

# The collector reads its ClickHouse password once, at start. A change needs a restart.
start_collector() {
  say "Collector"
  $OCI rm -f ec-collector >/dev/null 2>&1 || true
  # The password goes in through an env FILE on the /run tmpfs, not `-e`: `docker run -e` puts a
  # value in /proc/<pid>/cmdline, which any local user can read (same rationale as deploy/central/
  # install.sh's Grafana admin password).
  local envfile; envfile=$(mktemp /run/ec-collector-env.XXXXXX)
  chmod 0600 "$envfile"
  printf 'CLICKHOUSE_COLLECTOR_PASSWORD=%s\n' "$(cat "$(collector_credentials_file)")" > "$envfile"
  if ! $OCI run -d --name ec-collector --network "$NET" --network-alias otel-collector --restart=unless-stopped \
    -p "$BIND:$EVENTS_PORT:4320" --env-file "$envfile" \
    -v "$ETC/otel-collector.yml:/etc/otelcol/config.yml:ro,Z" \
    -v "$STATE/collector-queue:/var/lib/otelcol/file_storage:Z" \
    "$OTELCOL_IMAGE" --config=/etc/otelcol/config.yml >/dev/null; then
    rm -f "$envfile"
    no "ec-collector failed to start: $OCI logs ec-collector"
    return_fails
    exit 1
  fi
  rm -f "$envfile"
  ok "ec-collector on $BIND:$EVENTS_PORT"
}

restart_collector_if_running() {
  if $OCI inspect ec-collector >/dev/null 2>&1; then
    start_collector
    echo "  collector restarted to load the token list" >&2
  fi
}

# The download-event service's own ClickHouse account: SELECT-only on otel_logs (never the
# curated views, never INSERT anywhere) -- a THIRD credential, separate from both
# events_collector (write-only) and events_researcher (the curated views only, never otel_logs).
# Same persisted-password idiom as create_collector_account, above. SETTINGS PROFILE
# events_download_profile caps execution time/memory/rows (clickhouse/007_access.sql); the quota
# there is `TO NONE` for the same reason -- events_download doesn't exist yet when 007 runs, so
# the ALTER QUOTA below attaches it here instead, once the user does exist.
download_credentials_file() { echo "$ETC/clickhouse-download-credentials"; }

create_download_account() {
  say "Download service's ClickHouse account"
  local f; f=$(download_credentials_file)
  local pw
  if [ -s "$f" ]; then
    pw=$(cat "$f")
    ok "reusing the existing password at $f"
  else
    pw=$(head -c 32 /dev/urandom | base64 | tr -d '/+=\n')
    local new; new=$(mktemp "$f.XXXXXX")
    printf '%s' "$pw" > "$new" && chmod 0600 "$new" && mv -f "$new" "$f"
    ok "generated a new password, saved at $f"
  fi
  printf '%s' "CREATE USER IF NOT EXISTS events_download IDENTIFIED WITH sha256_password BY '$pw' SETTINGS PROFILE events_download_profile" \
    | $OCI exec -i ec-clickhouse clickhouse-client
  $OCI exec ec-clickhouse clickhouse-client --query "GRANT SELECT ON default.otel_logs TO events_download"
  $OCI exec ec-clickhouse clickhouse-client --query "ALTER QUOTA events_download_quota TO events_download"
  ok "events_download: SELECT on otel_logs only, capped profile and quota"
}

# The download service reads its ClickHouse password once, at start. A change needs a restart,
# same as start_collector. download-event.py is mounted from $ETC (installed by cmd_install),
# not $EC_DIR (the repo checkout): deploy.sh's release staging/pruning can make an $EC_DIR-sourced
# bind mount point at a release directory that no longer exists.
start_download() {
  say "Download service"
  $OCI rm -f ec-download >/dev/null 2>&1 || true
  local envfile; envfile=$(mktemp /run/ec-download-env.XXXXXX)
  chmod 0600 "$envfile"
  {
    printf 'EVENTS_DOWNLOAD_PASSWORD=%s\n' "$(cat "$(download_credentials_file)")"
    printf 'CLICKHOUSE_URL=http://clickhouse:8123\n'
    printf 'CLICKHOUSE_USER=events_download\n'
  } > "$envfile"
  if ! $OCI run -d --name ec-download --network "$NET" --restart=unless-stopped \
    -p "$BIND:$EVENTS_DOWNLOAD_PORT:8124" --env-file "$envfile" \
    -v "$ETC/download-event.py:/app/download-event.py:ro,Z" \
    "$PYTHON_IMAGE" python3 /app/download-event.py >/dev/null; then
    rm -f "$envfile"
    no "ec-download failed to start: $OCI logs ec-download"
    return_fails
    exit 1
  fi
  rm -f "$envfile"
  ok "ec-download on $BIND:$EVENTS_DOWNLOAD_PORT"
}

# The dashboard's own ClickHouse account: read-only, the curated views only -- events_grafana
# (clickhouse/007_access.sql), the exact same SELECT grants any human researcher's events_researcher
# account gets, never otel_logs or the 4 typed tables. A SEPARATE role from events_researcher, not
# a difference in access: events_grafana carries its own quota (events_grafana_quota), so the
# dashboard's own refresh traffic cannot starve a human researcher's query, and a human researcher
# opening many sessions cannot starve the dashboard either. A FOURTH credential overall
# (events_collector write-only, events_download otel_logs-only, one per human researcher, and this
# one), kept separate from a human researcher's own account so revoking one dashboard does not
# touch anyone's own access. Persisted the same way as the collector's and the download service's
# passwords.
grafana_credentials_file() { echo "$ETC/clickhouse-grafana-credentials"; }

create_grafana_account() {
  say "Dashboard's ClickHouse account"
  local f; f=$(grafana_credentials_file)
  local pw
  if [ -s "$f" ]; then
    pw=$(cat "$f")
    ok "reusing the existing password at $f"
  else
    pw=$(head -c 32 /dev/urandom | base64 | tr -d '/+=\n')
    local new; new=$(mktemp "$f.XXXXXX")
    printf '%s' "$pw" > "$new" && chmod 0600 "$new" && mv -f "$new" "$f"
    ok "generated a new password, saved at $f"
  fi
  printf '%s' "CREATE USER IF NOT EXISTS \`grafana\` IDENTIFIED WITH sha256_password BY '$pw' SETTINGS PROFILE events_grafana_profile" \
    | $OCI exec -i ec-clickhouse clickhouse-client
  $OCI exec ec-clickhouse clickhouse-client --query "GRANT events_grafana TO \`grafana\`"
  ok "grafana: events_grafana (the curated views only, its own quota)"
}

# Same idiom as deploy/central/install.sh's own Grafana admin password: a first install seeds the
# built-in admin with a random value that is never printed and never written down (see
# README.md). Passed in an env FILE, not `-e`: argv is visible in /proc/<pid>/cmdline.
start_grafana() {
  say "Grafana"
  local pw="${GRAFANA_ADMIN_PASSWORD:-}"
  if [ -z "$pw" ] && [ ! -f "$STATE/grafana/grafana.db" ]; then
    pw=$(head -c 32 /dev/urandom | base64 | tr -d '/+=')
  fi
  local envfile; envfile=$(mktemp /run/ec-grafana-env.XXXXXX)
  chmod 0600 "$envfile"
  {
    echo "GF_SERVER_HTTP_ADDR=0.0.0.0"
    echo "GF_AUTH_ANONYMOUS_ENABLED=false"
    echo "GF_USERS_ALLOW_SIGN_UP=false"
    echo "GF_ANALYTICS_REPORTING_ENABLED=false"
    echo "GF_INSTALL_PLUGINS=grafana-clickhouse-datasource"
    echo "EVENTS_GRAFANA_PASSWORD=$(cat "$(grafana_credentials_file)")"
    [ -z "$pw" ] || echo "GF_SECURITY_ADMIN_PASSWORD=$pw"
  } > "$envfile"
  $OCI rm -f ec-grafana >/dev/null 2>&1 || true
  if ! $OCI run -d --name ec-grafana --network "$NET" --network-alias grafana --restart=unless-stopped \
    -p "$BIND:$GRAFANA_PORT:3000" --env-file "$envfile" \
    -v "$ETC/grafana/provisioning:/etc/grafana/provisioning:ro,Z" \
    -v "$ETC/grafana/dashboards:/var/lib/grafana/dashboards/events-collector:ro,Z" \
    -v "$STATE/grafana:/var/lib/grafana:Z" \
    "$GRAFANA_IMAGE" >/dev/null; then
    rm -f "$envfile"
    no "ec-grafana failed to start: $OCI logs ec-grafana"
    return_fails
    exit 1
  fi
  rm -f "$envfile"
  ok "ec-grafana on $BIND:$GRAFANA_PORT"
  if [ -z "${GRAFANA_ADMIN_PASSWORD:-}" ] && [ -n "$pw" ]; then
    warn "the built-in 'admin' account has a random password that was NOT saved."
    warn "Set your own: $OCI exec ec-grafana grafana cli admin reset-admin-password '<new>'"
  fi
}

# --- token (dormant: kept for the authentication issue; the dispatcher does not call this) ---

# One token list, one name side-file, the same shape as central's own dormant token code --
# adapted to a single namespace ("events") instead of one list per proxy, since this collector
# has one receiver, not one per proxy.
cmd_token() {
  need_root
  local action="${1:-}" name
  local f; f=$(tokens_file)
  local names="${f%.txt}.names"
  case "$action" in
    add)
      name="${2:-}"
      [ -n "$name" ] || { echo "usage: $0 token add NAME" >&2; exit 2; }
      valid_name "$name" || { echo "NAME may hold letters, digits, underscore, starting with a letter" >&2; exit 2; }
      [ -f "$f" ] || { echo "run install first" >&2; exit 1; }
      if awk -v n="$name" '$1 == n {f=1} END {exit !f}' "$names" 2>/dev/null; then
        echo "a token named '$name' exists; revoke it first" >&2; exit 1
      fi
      local tok; tok=$(head -c 32 /dev/urandom | base64 | tr -d '/+=\n')
      printf '%s %s\n' "$name" "$(printf '%s' "$tok" | sha256sum | cut -d' ' -f1)" >> "$names"
      if ! printf '%s\n' "$tok" >> "$f"; then
        awk -v n="$name" '$1 != n' "$names" > "$names.new" && mv -f "$names.new" "$names"
        echo "could not write the token; nothing was added" >&2; exit 1
      fi
      chown "$COLLECTOR_UID:$COLLECTOR_UID" "$f"; chmod 0600 "$f" "$names"
      require_oci
      restart_collector_if_running
      echo "$tok"          # the ONLY time it is shown
      echo "  token for export '$name'. Store it now; it is not shown again." >&2
      ;;
    revoke)
      name="${2:-}"
      [ -n "$name" ] || { echo "usage: $0 token revoke NAME" >&2; exit 2; }
      local h; h=$(awk -v n="$name" '$1==n {print $2}' "$names" 2>/dev/null)
      [ -n "$h" ] || { echo "no token named '$name'" >&2; exit 1; }
      local tmp; tmp=$(mktemp)
      while IFS= read -r line; do
        [ "$(printf '%s' "$line" | sha256sum | cut -d' ' -f1)" = "$h" ] || printf '%s\n' "$line"
      done < "$f" > "$tmp"
      replace_file "$tmp" "$f" 0600 || { rm -f "$tmp"; exit 1; }
      rm -f "$tmp"
      awk -v n="$name" '$1 != n' "$names" > "$names.new"
      mv -f "$names.new" "$names"; chmod 0600 "$names"
      require_oci
      restart_collector_if_running
      echo "revoked '$name'"
      ;;
    list)
      if [ -s "$names" ]; then awk '{print "  " $1}' "$names"; else echo "  (none)"; fi
      ;;
    *) echo "usage: $0 token add|revoke|list ..." >&2; exit 2 ;;
  esac
}

# --- account (per-researcher read-only ClickHouse accounts, events.md §9.1) -------------------

cmd_account() {
  need_root
  require_oci
  local action="${1:-}" name
  case "$action" in
    add)
      name="${2:-}"
      [ -n "$name" ] || { echo "usage: $0 account add NAME" >&2; exit 2; }
      valid_name "$name" || { echo "NAME may hold letters, digits, underscore, starting with a letter" >&2; exit 2; }
      local pw; pw=$(head -c 32 /dev/urandom | base64 | tr -d '/+=\n')
      # Stdin, not --query: see create_collector_account's comment above for why.
      printf '%s' "CREATE USER \`$name\` IDENTIFIED WITH sha256_password BY '$pw' SETTINGS PROFILE events_researcher_profile" \
        | $OCI exec -i ec-clickhouse clickhouse-client
      $OCI exec ec-clickhouse clickhouse-client --query "GRANT events_researcher TO \`$name\`"
      echo "$pw"   # the ONLY time it is shown
      echo "  password for researcher account '$name'. Store it now; it is not shown again." >&2
      echo "  reaches ClickHouse read-only, SELECT on the curated views only (007_access.sql)." >&2
      ;;
    remove)
      name="${2:-}"
      [ -n "$name" ] || { echo "usage: $0 account remove NAME" >&2; exit 2; }
      $OCI exec ec-clickhouse clickhouse-client --query "DROP USER IF EXISTS \`$name\`"
      echo "removed '$name'"
      ;;
    list)
      $OCI exec ec-clickhouse clickhouse-client --query \
        "SELECT name FROM system.users WHERE name != 'default' FORMAT TSV" | sed 's/^/  /'
      ;;
    *) echo "usage: $0 account add|remove|list NAME" >&2; exit 2 ;;
  esac
}

# --- status ----------------------------------------------------------------------------------

cmd_status() {
  need_root
  require_oci
  say "Containers"
  for c in ec-collector ec-clickhouse ec-download ec-grafana; do
    if [ "$($OCI inspect -f '{{.State.Running}}' "$c" 2>/dev/null)" = true ]; then ok "$c running"; else no "$c is not running: $OCI logs $c"; fi
  done

  say "ClickHouse"
  if $OCI exec ec-clickhouse clickhouse-client --query 'SELECT 1' >/dev/null 2>&1; then
    ok "answers queries"
    for t in otel_logs request_events ping_events signal_events stats_events call_events; do
      local n
      n=$($OCI exec ec-clickhouse clickhouse-client --query "SELECT count() FROM $t" 2>/dev/null) || { no "table $t is missing"; continue; }
      ok "$t: $n row(s)"
    done
  else
    no "ClickHouse does not answer"
  fi

  return_fails
}

# --- nginx (the TLS front end) -----------------------------------------------------------------

# Same validate-render-rollback idiom as deploy/central/install.sh's cmd_nginx. Settings:
#   EVENTS_HOST   the name both hosts use in their export URL. Required.
#   TLS_CERT      the certificate chain, leaf first. Default /etc/ssl/events-collector/fullchain.pem
#   TLS_KEY       its private key.                    Default /etc/ssl/events-collector/privkey.pem
cmd_nginx() {
  need_root
  local host="${EVENTS_HOST:-}" cert="${TLS_CERT:-/etc/ssl/events-collector/fullchain.pem}" key="${TLS_KEY:-/etc/ssl/events-collector/privkey.pem}"
  local nx="${NGINX_ETC:-/etc/nginx}"
  [ -n "$host" ] || { no "set EVENTS_HOST to the name both hosts will use, for example events.example.com"; exit 1; }
  [[ "$host" =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ ]] || { no "EVENTS_HOST '$host' is not a host name"; exit 1; }
  if ! command -v nginx >/dev/null 2>&1; then
    no "nginx is not installed: sudo dnf -y install nginx"
    exit 1
  fi

  say "Certificate"
  [ -r "$cert" ] && [ -r "$key" ] || { no "cannot read $cert and $key"; exit 1; }
  if ! openssl x509 -in "$cert" -noout -checkend 0 >/dev/null 2>&1; then
    no "$cert is not a valid certificate, or it has expired"; exit 1
  fi
  local a b
  a=$(openssl x509 -in "$cert" -noout -pubkey 2>/dev/null | openssl sha256)
  b=$(openssl pkey -in "$key" -pubout 2>/dev/null | openssl sha256)
  if [ -n "$a" ] && [ "$a" = "$b" ]; then ok "the certificate and the private key match"; else no "the certificate and the private key do NOT match"; exit 1; fi
  if [ "$(grep -c 'BEGIN CERTIFICATE' "$cert")" -lt 2 ]; then
    warn "$cert holds ONE certificate. If a CA signed it, the intermediate is missing."
  else
    ok "the chain holds the intermediate"
  fi
  if openssl x509 -in "$cert" -noout -checkend $((21*86400)) >/dev/null 2>&1; then
    ok "valid for more than 21 days"
  else
    warn "expires within 21 days: $(openssl x509 -in "$cert" -noout -enddate | cut -d= -f2)"
  fi
  if ! openssl x509 -in "$cert" -noout -checkhost "$host" 2>/dev/null | grep -q "does match"; then
    warn "the certificate does not name $host. A host that checks the name will refuse it."
  fi

  say "nginx"
  install -d -m0755 "$nx/conf.d" "$nx/backups"
  local live="$nx/conf.d/events-collector.conf" inc="$nx/events-proxy.inc" prev="" previnc=""
  local new; new=$(mktemp)
  sed -e "s#server_name events.example.com;#server_name $host;#" \
      -e "s#ssl_certificate     /etc/ssl/events-collector/fullchain.pem;#ssl_certificate     $cert;#" \
      -e "s#ssl_certificate_key /etc/ssl/events-collector/privkey.pem;#ssl_certificate_key $key;#" \
      "$EC_DIR/nginx.example.conf" > "$new"
  if ! grep -q "server_name $host;" "$new" || ! grep -q "ssl_certificate     $cert;" "$new"; then
    rm -f "$new"; no "could not render nginx.example.conf (did its lines change?)"; exit 1
  fi
  if [ -f "$live" ]; then prev="$nx/backups/events-collector.conf.$(date +%Y%m%d-%H%M%S)"; cp -a "$live" "$prev"; fi
  if [ -f "$inc" ]; then previnc="$nx/backups/events-proxy.inc.$(date +%Y%m%d-%H%M%S)"; cp -a "$inc" "$previnc"; fi
  install -m0644 "$new" "$live"; rm -f "$new"
  install -m0644 "$EC_DIR/events-proxy.inc" "$inc"
  if ! nginx -t >/dev/null 2>&1; then
    no "nginx -t refused the new configuration. The old files are put back:"
    nginx -t 2>&1 | sed 's/^/    /' || true
    if [ -n "$prev" ]; then cp -a "$prev" "$live"; else rm -f "$live"; fi
    if [ -n "$previnc" ]; then cp -a "$previnc" "$inc"; else rm -f "$inc"; fi
    exit 1
  fi
  ok "$live (valid)${prev:+, the old one is in $prev}"

  if command -v getenforce >/dev/null 2>&1 && [ "$(getenforce)" != Disabled ] && command -v setsebool >/dev/null 2>&1; then
    setsebool -P httpd_can_network_connect on && ok "SELinux: httpd_can_network_connect is on"
  fi
  if command -v firewall-cmd >/dev/null 2>&1 && systemctl is-active --quiet firewalld 2>/dev/null; then
    firewall-cmd --permanent --add-service=https >/dev/null && firewall-cmd --reload >/dev/null && ok "firewalld: https is open"
  fi
  if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    systemctl enable --now nginx >/dev/null 2>&1 || true
    systemctl reload nginx && ok "nginx reloaded"
  else
    warn "no systemd here: start or reload nginx yourself"
  fi
  if ss -ltn 2>/dev/null | grep -qE '(^|[^0-9.]):80\s'; then
    warn "something listens on port 80. Comment out the default server in $nx/nginx.conf."
  else
    ok "nothing listens on port 80"
  fi
  say "Next"
  printf '  curl -sS -o /dev/null -w "%%{http_code}\\n" -X POST -H "content-type: application/json" -d "{}" https://%s/v1/logs   # expect 200 (an empty export)\n' "$host"
  printf '  Authentication is off today: the stack does not check a token (see README.md).\n'
  return_fails
}

# --- remove ----------------------------------------------------------------------------------

cmd_remove() {
  need_root
  require_oci
  for c in ec-collector ec-clickhouse ec-download ec-grafana; do $OCI rm -f "$c" >/dev/null 2>&1 || true; done
  $OCI network rm "$NET" >/dev/null 2>&1 || true
  ok "containers dropped. The data in $STATE and the config in $ETC are kept."
}

case "${1:-}" in
  install)  cmd_install ;;
  status)   cmd_status ;;
  token)    echo "token commands are off: the collector does not check tokens today (see README.md)." >&2; exit 1 ;;
  account)  shift; cmd_account "$@" ;;
  nginx)    cmd_nginx ;;
  remove)   cmd_remove ;;
  *) awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit 2 ;;
esac
