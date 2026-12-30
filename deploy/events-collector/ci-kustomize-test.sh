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

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$HERE"

echo "Rendering the kustomize base..."
kubectl kustomize . > /tmp/ci-kustomize-out.yaml
echo "Rendered OK ($(wc -l < /tmp/ci-kustomize-out.yaml) lines)."

fail=0
check_listed() {
  local f="$1" base
  base="$(basename "$f")"
  if ! grep -qF -- "- ${f#./}" kustomization.yaml && ! grep -qF -- "- $base" kustomization.yaml \
      && ! grep -qF -- "=$base" kustomization.yaml; then
    echo "MISSING from kustomization.yaml: $f" >&2
    fail=1
  fi
}

for f in clickhouse/*.sql; do check_listed "$f"; done
for f in clickhouse-config/*.xml; do
  # download-url.xml is per-host (a localhost URL), deliberately not in the shared base -- see
  # kustomization.yaml's own header comment.
  [ "$(basename "$f")" = "download-url.xml" ] && continue
  check_listed "$f"
done
for f in grafana/dashboards/*.json; do check_listed "$f"; done

if [ "$fail" = 0 ]; then
  echo "Every top-level clickhouse/*.sql, clickhouse-config/*.xml (besides download-url.xml) and dashboard JSON is in kustomization.yaml."
fi
exit "$fail"
