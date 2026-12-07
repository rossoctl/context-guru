#!/usr/bin/env bash
# part-b-setup_test.sh: part-b-setup.sh drops the proxy and CA variables from the copied env, keeps
# the others, and prints key names only. No network. It needs python3.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
fails=0
cat > "$d/s.json" <<'J'
{"env":{"ANTHROPIC_UPSTREAM":"https://gw.example/","ANTHROPIC_BASE_URL":"https://x","ANTHROPIC_CUSTOM_HEADERS":"h",
"HTTPS_PROXY":"http://secret-proxy:1","HTTP_PROXY":"http://secret-proxy:1","https_proxy":"a","http_proxy":"a",
"ALL_PROXY":"a","all_proxy":"a","SSL_CERT_FILE":"/secret/ca","SSL_CERT_DIR":"/secret/d","NODE_EXTRA_CA_CERTS":"/secret/ca",
"REQUESTS_CA_BUNDLE":"a","CURL_CA_BUNDLE":"a","GIT_SSL_CAINFO":"a","KEEP_ME":"1"}}
J
out=$("$here/part-b-setup.sh" "$d/s.json" "$d/o" 8123 ANTHROPIC_UPSTREAM 2>&1) || { echo "FAIL script exited non-zero: $out"; exit 1; }
check() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; fails=1; fi; }
keys=$(python3 -I -c 'import json,sys;print(" ".join(json.load(open(sys.argv[1]))["env"]))' "$d/o/cc/settings.json")
list="$here/../proxy-ca-vars.txt"
for k in $(grep -v "^#" "$list"); do
  check "drops $k" '! grep -qw "$k" <<<"$keys"'
  check "prints $k" 'grep -qw "$k" <<<"$out"'
done
check "list has SSL_CERT_DIR" 'grep -qx SSL_CERT_DIR "$list"'
check "list has 12 names" '[ "$(grep -vcE "^(#|$)" "$list")" = 12 ]'
check "keeps KEEP_ME" 'grep -qw KEEP_ME <<<"$keys"'
check "sets the test proxy URL" 'grep -q "127.0.0.1:8123/anthropic" "$d/o/cc/settings.json"'
check "prints no value" '! grep -q -e secret <<<"$out"'
exit $fails
