#!/usr/bin/env bash
# affected-packages_test.sh: tests for affected-packages.sh. A fixture module checks the rules. A
# clone of this repo checks the real import graph. It needs go and git. The CI job "purego" runs it.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
script=$here/affected-packages.sh
repo=$(cd "$here/../.." && pwd)
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
fails=0
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@t GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@t
export GOFLAGS=-json   # the script must clear it (#1546)

# expect <name> <want, one path per line, or "none"> <got>
expect() {
  local want=$2 got=$3
  [ "$want" = none ] && want=
  if [ "$got" = "$want" ]; then echo "ok   $1"; else echo "FAIL $1"; echo "  want: $(echo "$want" | tr '\n' ' ')"; echo "  got:  $(echo "$got" | tr '\n' ' ')"; fails=1; fi
}

# ---- a fixture module ----------------------------------------------------------------------
# a: leaf. b imports a. c: its test imports b. e: its external test imports a. f: unrelated.
fx=$d/fx; mkdir -p "$fx"/{a,b,c,e,f,docs} && cd "$fx" || exit 1
git init -q -b main .
printf 'module fx\n\ngo 1.21\n' > go.mod
printf 'package a\n\nfunc A() int { return 1 }\n' > a/a.go
printf 'package b\n\nimport "fx/a"\n\nfunc B() int { return a.A() }\n' > b/b.go
printf 'package c\n' > c/c.go
printf 'package c\n\nimport (\n\t"testing"\n\t"fx/b"\n)\n\nfunc TestC(t *testing.T) { _ = b.B() }\n' > c/c_test.go
printf 'package e\n' > e/e.go
printf 'package e_test\n\nimport (\n\t"testing"\n\t"fx/a"\n)\n\nfunc TestE(t *testing.T) { _ = a.A() }\n' > e/e_test.go
printf 'package f\n\nimport _ "embed"\n\n//go:embed f.txt\nvar T string\n' > f/f.go
echo hi > f/f.txt
echo x > docs/x.md
mkdir -p a/testdata; echo d > a/testdata/in.txt; printf 'package x\n' > a/testdata/x.go
git add -A && git commit -q -m base
# change <file...>: edit or create each file in a new commit. Prints the script output.
change() {
  git checkout -q -B work main
  local f; for f in "$@"; do mkdir -p "$(dirname "$f")"; echo "// $RANDOM" >> "$f"; done
  git add -A && git commit -q -m change
  bash "$script" main 2>&1 | tr '\n' ' ' | sed 's/ $//' | tr ' ' '\n'
}
expect fx-leaf-change-selects-importers "$(printf 'fx/a\nfx/b\nfx/c\nfx/e')" "$(change a/a.go)"
expect fx-middle-change-selects-test-importer "$(printf 'fx/b\nfx/c')" "$(change b/b.go)"
expect fx-test-file-change-selects-its-package "fx/c" "$(change c/c_test.go)"
expect fx-docs-only-selects-nothing none "$(change docs/x.md)"
expect fx-testdata-maps-to-package "$(printf 'fx/a\nfx/b\nfx/c\nfx/e')" "$(change a/testdata/in.txt)"
expect fx-testdata-go-file-maps-to-package "$(printf 'fx/a\nfx/b\nfx/c\nfx/e')" "$(change a/testdata/x.go)"
expect fx-embedded-file-maps-to-package "fx/f" "$(change f/f.txt)"
expect fx-go-mod-selects-all "$(printf 'fx/a\nfx/b\nfx/c\nfx/e\nfx/f')" "$(change go.mod)"
expect fx-makefile-selects-all "$(printf 'fx/a\nfx/b\nfx/c\nfx/e\nfx/f')" "$(change Makefile)"
expect fx-workflow-selects-all "$(printf 'fx/a\nfx/b\nfx/c\nfx/e\nfx/f')" "$(change .github/workflows/ci.yaml)"
git checkout -q main
expect fx-no-diff-selects-nothing none "$(bash "$script" main 2>&1)"
expect fx-bad-base-selects-all "$(printf 'fx/a\nfx/b\nfx/c\nfx/e\nfx/f')" "$(bash "$script" no-such-ref 2>&1)"

# ---- this repo -------------------------------------------------------------------------------
rp=$d/repo
GIT_LFS_SKIP_SMUDGE=1 git -c filter.lfs.smudge= -c filter.lfs.process= -c filter.lfs.required=false clone -q --shared "$repo" "$rp" && cd "$rp" || { echo "FAIL clone"; exit 1; }
git -c filter.lfs.smudge= -c filter.lfs.process= -c filter.lfs.required=false checkout -q --detach "$(git -C "$repo" rev-parse HEAD)"
git checkout -q -B base && git checkout -q -B work base
echo "// $RANDOM" >> accwire/envelope.go; git add -A; git commit -q -m accwire
got=$(bash "$script" base 2>&1)
m=github.com/rossoctl/context-guru
for p in accwire acadapter accrec proxy; do
  if grep -qxF "$m/$p" <<<"$got"; then echo "ok   repo-accwire-change-selects-$p"; else echo "FAIL repo-accwire-change-selects-$p"; fails=1; fi
done
git reset -q --hard base
echo "change" >> README.md; mkdir -p docs; echo "x" >> docs/design.md; git add -A; git commit -q -m docs
expect repo-docs-only-selects-nothing none "$(bash "$script" base 2>&1)"
git reset -q --hard base
echo "x" >> docs/reference/presets.md; git add -A; git commit -q -m presets
got=$(bash "$script" base 2>&1)
if grep -qxF "$m/config" <<<"$got"; then echo "ok   repo-presets-doc-selects-config"; else echo "FAIL repo-presets-doc-selects-config"; fails=1; fi
git reset -q --hard base
echo "// $RANDOM" >> proxyapp/main_run.go; git add -A; git commit -q -m main_run
got=$(bash "$script" base 2>&1)
if grep -qxF "$m/proxy" <<<"$got"; then echo "ok   repo-main_run-selects-proxy"; else echo "FAIL repo-main_run-selects-proxy"; fails=1; fi
git reset -q --hard base
echo "x" >> deploy/grafana/dashboards/$(ls deploy/grafana/dashboards | head -1); git add -A; git commit -q -m dash
got=$(bash "$script" base 2>&1)
if grep -qxF "$m/proxy" <<<"$got"; then echo "ok   repo-dashboard-json-selects-proxy"; else echo "FAIL repo-dashboard-json-selects-proxy"; fails=1; fi
git reset -q --hard base
echo "x" >> docs/data-dependence/components/$(ls docs/data-dependence/components | head -1); git add -A; git commit -q -m dd
got=$(bash "$script" base 2>&1)
if grep -qxF "$m/components/all" <<<"$got"; then echo "ok   repo-datadep-row-selects-components-all"; else echo "FAIL repo-datadep-row-selects-components-all"; fails=1; fi
git reset -q --hard base
echo "// $RANDOM" >> go.mod; git add -A; git commit -q -m gomod
got=$(bash "$script" base 2>&1); want=$(cd "$rp" && GOFLAGS= go list -e ./... | grep -v "/context-guru-plugin$")
expect repo-go-mod-selects-all "$want" "$got"

git reset -q --hard base
echo "// $RANDOM" >> schema/schema.go 2>/dev/null || echo "// $RANDOM" >> accwire/envelope.go
git add -A; git commit -q -m schema
ex=$d/excluded.txt
got=$(AFFECTED_EXCLUDED_OUT=$ex bash "$script" base 2>&1)
if grep -q 'context-guru-plugin' <<<"$got"; then echo "FAIL repo-plugin-left-out"; fails=1; else echo "ok   repo-plugin-left-out"; fi
if grep -q 'context-guru-plugin' "$ex"; then echo "ok   repo-plugin-reported-as-excluded"; else echo "FAIL repo-plugin-reported-as-excluded"; fails=1; fi

# ---- the read-by-test map ---------------------------------------------------------------------
# Every file that a *_test.go reads from another directory ("../x" or Join("..", "x")) must map to
# its reader in direct_map. A new read without a line fails here. Go files and testdata are left
# out: the import closure and the testdata rule cover them.
cd "$repo" || exit 1
probes=$(python3 -I - <<'PY'
import os, re, subprocess
files = subprocess.check_output(["git", "ls-files", "*_test.go"], text=True).split()
lit = re.compile(r'"((?:\.\./)+[^"\s]+)"')
join = re.compile(r'filepath\.Join\(\s*"\.\."((?:\s*,\s*"[^"]*")+)\s*\)')
seen = set()
for f in files:
    src = open(f, errors="replace").read()
    cands = [m.group(1) for m in lit.finditer(src)]
    for m in join.finditer(src):
        parts = re.findall(r'"([^"]*)"', m.group(1))
        cands.append("/".join([".."] + parts))
    for c in cands:
        rel = os.path.normpath(os.path.join(os.path.dirname(f), c))
        # internal/archcheck runs in lint-build on every PR. A package may read its own tree.
        if rel.startswith("..") or rel == "." or "testdata" in rel.split("/") \
                or f.startswith("internal/archcheck/") or (rel + "/").startswith(os.path.dirname(f) + "/"):
            continue
        pre = rel.split("*")[0]
        pre = pre if rel == pre else pre.rsplit("/", 1)[0]
        if not pre or not os.path.exists(pre):
            continue
        probe = rel.replace("*", "x")
        if os.path.isdir(rel):
            probe = rel + "/probe.x" if not rel.startswith(("apply", "accrec", "accwire")) else rel + "/probe.go"
        if probe.endswith(".go") and not probe.endswith("probe.go"):
            continue
        if (f, probe) not in seen:
            seen.add((f, probe)); print(os.path.dirname(f) + " " + probe)
PY
)
bad=0
while read -r reader probe; do
  [ -n "$reader" ] || continue
  if ! bash "$script" --map "$probe" | grep -qxF "$reader"; then echo "FAIL read-map: $reader reads $probe, no line in direct_map"; bad=1; fi
done <<<"$probes"
if [ "$bad" = 0 ]; then echo "ok   read-by-test-map-complete"; else fails=1; fi

[ "$fails" = 0 ] && echo "all ok"
exit "$fails"
