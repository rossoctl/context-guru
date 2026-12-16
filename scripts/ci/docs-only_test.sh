#!/usr/bin/env bash
# Test for docs-only.sh. Run: scripts/ci/docs-only_test.sh
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
export WORKFLOW="$here/../../.github/workflows/ci.yaml"
fail=0
# check <expected> <name>...
check() {
  want=$1; shift
  got=$(printf '%s\n' "$@" | "$here/docs-only.sh")
  if [ "$got" != "docs_only=$want" ]; then
    echo "FAIL: [$*] want docs_only=$want, got $got" >&2
    fail=1
  fi
}
check true README.md
check true "docs/café.png"
check true docs/a/b.png
check true docs/design.md CONTRIBUTING.md theme/x.css mkdocs.yml requirements-docs.txt LICENSE
check true context-guru-plugin/skills/foo/SKILL.md
check true a/b/c/notes.md
check false main.go
check false README.md main.go
check false context-guru-plugin/skills/foo/run.sh
check false context-guru-plugin/other/run.go
check false .github/workflows/ci.yaml
check false docs.go
check false examples/x/README.txt
check false mkdocs.yml.bak
check false notes.mdx
check false other/LICENSE
# An empty list is false.
got=$(printf '' | "$here/docs-only.sh")
[ "$got" = "docs_only=false" ] || { echo "FAIL: empty list gave $got" >&2; fail=1; }
# A pattern the script does not support exits 2.
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
printf 'on:\n  push:\n    paths-ignore: ["a?.md"]\n' > "$tmp"
rc=0
echo x.md | WORKFLOW=$tmp "$here/docs-only.sh" >/dev/null 2>&1 || rc=$?
if [ "$rc" != 2 ]; then
  echo "FAIL: unsupported pattern: want exit 2, got $rc" >&2; fail=1
fi
[ "$fail" = 0 ] && echo "docs-only_test: ok"
exit "$fail"
