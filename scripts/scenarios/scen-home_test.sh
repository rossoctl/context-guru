#!/usr/bin/env bash
# scen-home_test.sh: scen_home drops the proxy and CA variables from the copied settings.json, keeps
# the others, prints key names only, and SCEN_UNSET covers the same list. No network, no model call.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
fails=0
mkdir -p "$d/src" "$d/root/t"
cat > "$d/src/settings.json" <<'J'
{"env":{"ANTHROPIC_BASE_URL":"https://x","ANTHROPIC_CUSTOM_HEADERS":"h",
"HTTPS_PROXY":"http://secret-proxy:1","HTTP_PROXY":"a","https_proxy":"a","http_proxy":"a",
"ALL_PROXY":"a","all_proxy":"a","SSL_CERT_FILE":"/secret/ca","SSL_CERT_DIR":"/secret/d",
"NODE_EXTRA_CA_CERTS":"/secret/ca","REQUESTS_CA_BUNDLE":"a","CURL_CA_BUNDLE":"a","GIT_SSL_CAINFO":"a","KEEP_ME":"1"}}
J
out=$(CG_SCEN_ROOT="$d/root" CG_SCEN_UPSTREAM=https://gw.example CG_SCEN_HOME_SRC="$d/src" bash -c '
  . "$1/lib.sh"; scen_home t 8124; printf "UNSET=%s\n" "${SCEN_UNSET[*]}"' _ "$here" 2>&1) || { echo "FAIL scen_home exited non-zero: $out"; exit 1; }
has() { printf "%s\n" "$1" | grep -q -e "$2"; }
dropline=$(printf "%s\n" "$out" | grep "dropped proxy and CA keys")
check() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; fails=1; fi; }
s="$d/root/t/claude-home/settings.json"
keys=$(python3 -I -c 'import json,sys;print(" ".join(json.load(open(sys.argv[1]))["env"]))' "$s")
for k in $(grep -v "^#" "$here/../proxy-ca-vars.txt"); do
  check "drops $k" '! has "$keys" "$k"'
  check "prints $k" 'has "$dropline" "$k"'
  check "unsets $k" 'has "$out" "-u $k"'
done
check "keeps KEEP_ME" 'has "$keys" KEEP_ME'
check "sets the test proxy URL" 'grep -q "127.0.0.1:8124/anthropic" "$s"'
check "prints no value" '! has "$out" secret'
exit $fails
