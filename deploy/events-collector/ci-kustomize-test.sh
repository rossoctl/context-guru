#!/usr/bin/env bash
# Prove the kustomize base (kustomization.yaml, context-guru#1887) renders, and that no file was
# left off it.
#
#   ./ci-kustomize-test.sh
#
# A configMapGenerator reads only the files it is told to -- a new clickhouse/*.sql file,
# clickhouse-config/*.xml file or dashboard JSON that nobody added to kustomization.yaml would
# otherwise go in silently unnoticed by the ConfigMap Cortex's own overlay (or any other
# consumer) builds from this base.
#
# This checks the RENDERED output (what `kubectl kustomize .` actually produces), not the
# kustomization.yaml source text: a file named only in a comment, or listed with a `key=path`
# form or a `./` prefix, would still pass a text grep of the source even if it were missing from
# the real ConfigMap data. Rendering and reading the ConfigMaps' own `data` keys catches that.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$HERE"

OUT="$(mktemp -t ci-kustomize-out.XXXXXX)"
trap 'rm -f "$OUT" "$KEYS"' EXIT

echo "Rendering the kustomize base..."
kubectl kustomize . > "$OUT"
echo "Rendered OK ($(wc -l < "$OUT") lines)."

KEYS="$(mktemp -t ci-kustomize-keys.XXXXXX)"
# Collect every ConfigMap's data key (each 2-space-indented key under its own `data:` map),
# across every ConfigMap in the render -- ConfigMap key names are basenames (or, for config.yml,
# the `key=path` form's key), and kustomize sorts apiVersion/data/kind alphabetically, so `data:`
# always precedes `kind: ConfigMap`.
awk '
  /^data:$/ { indata = 1; next }
  /^kind:/  { indata = 0 }
  indata && /^  [^ ]/ {
    line = $0
    sub(/^  /, "", line)
    sub(/:.*/, "", line)
    print line
  }
' "$OUT" | sort -u > "$KEYS"

fail=0
check_rendered() {
  local key="$1" path="$2"
  if ! grep -qxF -- "$key" "$KEYS"; then
    echo "MISSING from the rendered ConfigMaps: $path (expected data key '$key')" >&2
    fail=1
  fi
}

for f in clickhouse/*.sql; do check_rendered "$(basename "$f")" "$f"; done
for f in clickhouse-config/*.xml; do
  # download-url.xml is per-host (a localhost URL), deliberately not in the shared base -- see
  # kustomization.yaml's own header comment.
  [ "$(basename "$f")" = "download-url.xml" ] && continue
  check_rendered "$(basename "$f")" "$f"
done
for f in grafana/dashboards/*.json; do check_rendered "$(basename "$f")" "$f"; done
check_rendered "config.yml" "otel-collector.yml"
check_rendered "download-event.py" "download-event.py"

if [ "$fail" = 0 ]; then
  echo "Every top-level clickhouse/*.sql, clickhouse-config/*.xml (besides download-url.xml), dashboard JSON, otel-collector.yml and download-event.py is in the rendered ConfigMaps."
fi
exit "$fail"
