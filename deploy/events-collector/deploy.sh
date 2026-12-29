#!/usr/bin/env bash
# Deploy and manage the events-collector stack on a RHEL 9 server, from your laptop, over ssh.
#
#   ./deploy.sh [--dry-run] [--install-deps] USER@HOST deploy      validate, copy, install, status
#   ./deploy.sh USER@HOST stage                                    only copy the folder and move `current` (no install)
#   ./deploy.sh USER@HOST nginx                                    TLS front end (needs EVENTS_HOST, TLS_CERT, TLS_KEY)
#   ./deploy.sh USER@HOST status                                   containers, table row counts
#   ./deploy.sh USER@HOST account add|remove|list NAME               per-researcher ClickHouse accounts
#
#   (token add|revoke|list are OFF: the collector does not check tokens today. See README.md.)
#   ./deploy.sh USER@HOST check                                    from HERE: does https://EVENTS_HOST accept an empty export (expect 200)?
#   ./deploy.sh USER@HOST logs [collector|clickhouse]
#   ./deploy.sh USER@HOST remove                                   drop the containers, KEEP the data
#
# What it does on the server: install.sh does the work (see its header). This script only copies
# the folder to $HOME/events-collector-src/releases/<time>, points `current` at it, and runs
# install.sh with sudo. It never deletes data. A release folder holds config and scripts only.
#
# Settings (environment), all optional except for `nginx` and `check`:
#   EVENTS_HOST    the name both hosts use in their export URL, for example events.example.com
#   TLS_CERT       certificate chain ON THE SERVER, leaf first   (default /etc/ssl/events-collector/fullchain.pem)
#   TLS_KEY        private key ON THE SERVER                      (default /etc/ssl/events-collector/privkey.pem)
#   BIND, EVENTS_PORT, OTELCOL_IMAGE, CLICKHOUSE_IMAGE,
#   REQUEST_EVENTS_RETENTION_DAYS, PING_EVENTS_RETENTION_DAYS,
#   SIGNAL_EVENTS_RETENTION_DAYS, STATS_EVENTS_RETENTION_DAYS,
#   CALL_EVENTS_RETENTION_DAYS                                      passed to install.sh when set
#
# --dry-run prints every remote command and runs none of them.
# --install-deps lets `deploy` run `sudo dnf -y install podman` when no container runtime is found.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DRY=0; DEPS=0
# shellcheck disable=SC2016  # $HOME is meant to stay literal, expanded by the server's shell
SRC_ROOT='$HOME/events-collector-src'

die()  { printf '%s\n' "$*" >&2; exit 1; }
say()  { printf '\n\033[1m%s\033[0m\n' "$*"; }
ok()   { printf '  \033[32m✓\033[0m %s\n' "$*"; }

usage() { awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"; exit 2; }

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY=1; shift ;;
    --install-deps) DEPS=1; shift ;;
    -h|--help) usage ;;
    *) break ;;
  esac
done
[ $# -ge 2 ] || usage
TARGET="$1"; CMD="$2"; shift 2
[[ "$TARGET" =~ ^[A-Za-z0-9._@-]+$ ]] || die "'$TARGET' is not a user@host"

ENV_PASS=(EVENTS_HOST TLS_CERT TLS_KEY BIND EVENTS_PORT OTELCOL_IMAGE CLICKHOUSE_IMAGE
          REQUEST_EVENTS_RETENTION_DAYS PING_EVENTS_RETENTION_DAYS SIGNAL_EVENTS_RETENTION_DAYS
          STATS_EVENTS_RETENTION_DAYS CALL_EVENTS_RETENTION_DAYS EVENTS_DOWNLOAD_PORT GRAFANA_PORT PYTHON_IMAGE GRAFANA_IMAGE)
env_args() {
  local v out=()
  for v in "${ENV_PASS[@]}"; do
    if [ -n "${!v:-}" ]; then out+=("$(printf '%s=%q' "$v" "${!v}")"); fi
  done
  printf '%s ' "${out[@]+"${out[@]}"}"
}

run_remote() {
  if [ "$DRY" = 1 ]; then printf '  [dry-run] ssh -t %s %s\n' "$TARGET" "$1"; return 0; fi
  ssh -t -o ServerAliveInterval=30 "$TARGET" "$1"
}

install_sh() {
  local a; a=$(printf '%q ' "$@")
  run_remote "cd $SRC_ROOT/current && sudo env $(env_args)./install.sh $a"
}

validate_local() {
  say "Checking the folder here"
  bash -n "$HERE/install.sh" && ok "install.sh parses"
  bash -n "$HERE/deploy.sh" && ok "deploy.sh parses"
  if command -v shellcheck >/dev/null 2>&1; then
    shellcheck -x "$HERE/install.sh" && ok "shellcheck: install.sh is clean"
    shellcheck -x "$HERE/deploy.sh" && ok "shellcheck: deploy.sh is clean"
  fi
  if command -v xmllint >/dev/null 2>&1; then
    xmllint --noout "$HERE"/clickhouse-config/*.xml && ok "xmllint: the ClickHouse config files are well-formed"
  fi
  if command -v otelcol-contrib >/dev/null 2>&1; then
    otelcol-contrib validate --config="$HERE/otel-collector.yml" >/dev/null && ok "otelcol-contrib validate: config is valid"
  else
    printf '  - otelcol-contrib not found here: the collector config was not validated\n'
  fi
}

preflight_remote() {
  say "Checking the server"
  run_remote "set -e; . /etc/os-release; echo \"os: \$PRETTY_NAME\"; case \"\$ID \$ID_LIKE\" in *rhel*|*fedora*|*centos*) ;; *) echo 'not a RHEL family system' >&2; exit 1;; esac; sudo -n true 2>/dev/null || echo 'sudo will ask for a password'; if command -v podman >/dev/null || command -v docker >/dev/null; then echo 'container runtime: found'; else echo 'container runtime: MISSING'; exit 3; fi" || {
    local rc=$?
    if [ "$rc" = 3 ] && [ "$DEPS" = 1 ]; then
      run_remote "sudo dnf -y install podman"
    elif [ "$rc" = 3 ]; then
      die "no podman or docker on the server. Run again with --install-deps, or: ssh $TARGET sudo dnf -y install podman"
    else
      die "the server check failed (exit $rc)"
    fi
  }
}

stage_release() {
  say "Copying the folder"
  local ts; ts=$(date +%Y%m%d-%H%M%S)
  local rel="$SRC_ROOT/releases/$ts"
  if [ "$DRY" = 1 ]; then
    printf '  [dry-run] tar (%s, without compose.yaml) | ssh %s "mkdir -p %s && tar -xzf - -C %s"\n' "$HERE" "$TARGET" "$rel" "$rel"
  else
    # shellcheck disable=SC2029
    tar -C "$HERE" --exclude=./compose.yaml -czf - . \
      | ssh "$TARGET" "mkdir -p $rel && tar -xzf - -C $rel"
  fi
  run_remote "ln -sfn $rel $SRC_ROOT/current && cd $SRC_ROOT/releases && ls -1d ./* | sort -r | tail -n +6 | xargs -r rm -rf"
  ok "release $ts is current (the last 5 are kept)"
}

case "$CMD" in
  deploy)
    validate_local
    preflight_remote
    stage_release
    say "Installing"
    install_sh install
    say "Status"
    install_sh status
    if [ -z "${EVENTS_HOST:-}" ]; then
      printf '\nNext: set EVENTS_HOST, TLS_CERT and TLS_KEY, then run:  %s %s nginx\n' "$0" "$TARGET"
    fi
    ;;
  nginx)
    [ -n "${EVENTS_HOST:-}" ] || die "set EVENTS_HOST (and TLS_CERT, TLS_KEY: paths on the server)"
    install_sh nginx
    ;;
  stage) validate_local; stage_release ;;
  status) install_sh status ;;
  remove) install_sh remove ;;
  token) die "token commands are off: the collector does not check tokens today (see README.md)" ;;
  account)
    [ $# -ge 1 ] || die "usage: $0 $TARGET account add|remove|list [NAME]"
    install_sh account "$@"
    ;;
  logs)
    c="${1:-collector}"
    case "$c" in collector|clickhouse|download|grafana) ;; *) die "logs: one of collector, clickhouse, download, grafana" ;; esac
    run_remote "sudo \$(command -v podman || command -v docker) logs --tail 100 ec-$c"
    ;;
  check)
    [ -n "${EVENTS_HOST:-}" ] || die "set EVENTS_HOST"
    say "From this machine to https://$EVENTS_HOST"
    # An empty OTLP request carries no data, so it changes nothing; the collector answers 200
    # (same spirit as central's check -- authentication is off here too, so no token in this
    # laptop's argv).
    code=$(curl -sS -o /dev/null -w '%{http_code}' -m 10 -X POST -H 'content-type: application/json' -d '{}' "https://$EVENTS_HOST/v1/logs" 2>&1) || { printf '  ✗ %s\n' "$code"; exit 1; }
    if [ "$code" = 200 ]; then ok "accepts an export over TLS (answered 200)"; else printf '  ✗ answered %s (expected 200)\n' "$code"; fi
    ;;
  *) usage ;;
esac
