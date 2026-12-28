#!/usr/bin/env bash
# affected-packages.sh <base-ref>: print the Go import paths that a PR must test, one per line.
# The CI job "purego" runs "go test" on them.
#
# The set is:
#   1. the packages with a changed .go file, since the merge base of <base-ref> and HEAD. A changed
#      testdata file (a .go file there too), or a file named by a //go:embed line, counts for the
#      nearest package above it. A few files that tests read by path map to a package (docs/reference,
#      docs/data-dependence and others, see the case list below);
#   2. plus every package of the module that imports one of them, directly or through other
#      packages. Test imports count (a package whose test imports X is hit when X changes).
#
# Special cases:
#   - go.mod, go.sum, a Makefile, the CI workflow ci.yaml, or a file under internal/testutil
#     changed: every package.
#   - no such change: nothing. The script prints nothing and exits 0.
#   - no merge base (shallow clone): every package. A wrong guess must never hide a test.
#
# GOFLAGS is cleared: GOFLAGS=-json makes "go list" print JSON (#1546). CGO_ENABLED and tags
# from the caller stay, so the import graph matches the "go test" run that follows.
set -euo pipefail

# Files that a test reads by path, outside its own package. The import graph cannot see them, so a
# change to one of these files selects the package that reads it (and not that package's importers).
# Add a line here when a test reads a new file. affected-packages_test.sh scans the *_test.go files
# for such reads and fails when a read has no line here.
# direct_map <path>: print the packages (relative to the module root), one per line.
direct_map() {
  case $1 in
    docs/reference/*) echo config ;;
    docs/data-dependence/*) echo components/all ;;
    docs/data-dependence.md) echo components/all; echo internal/datadep ;;
    docs/client-coverage.md) echo agent/all ;;
    docs/how-to/*|docs/plugin/*|README.md|codex-marketplace/*) echo context-guru-plugin ;;
    context-guru-plugin/scripts/*) echo dash ;;
    deploy/service/*) echo proxyapp; echo internal/modelinfo ;;
    deploy/grafana/*) echo proxy ;;
    deploy/harbor/cfg-*) echo components/all ;;
    deploy/harbor/*) echo deploy/harbor ;;
    examples/*) echo config ;;
    bob-plugin/*) echo proxy ;;
    scripts/campaign/engine_calibration.json) echo campaign ;;
    scripts/analysis/cc_replay_sweep.py) echo deploy/harbor ;;
    # Go source that a test in a package outside the import closure reads.
    proxyapp/main_run.go) echo proxy ;;
    proxy/*|proxyapp/*|dash/*|cmd/*|adapters/*) echo accrec ;;
    accwire/operators.go) echo accrec ;;
    apply/*.go|accrec/*.go) echo accwire ;;
  esac
}
if [ "${1:-}" = --map ]; then direct_map "${2:?usage: affected-packages.sh --map <path>}"; exit 0; fi

base_ref=${1:?usage: affected-packages.sh <base-ref>}

# Packages that the PR job leaves out. They are too slow for a PR. Tier 3 (heavy CI on main) runs
# them. Add a path relative to the module root, one per line. If AFFECTED_EXCLUDED_OUT names a file,
# the script writes the excluded packages that a PR selected to it.
EXCLUDED_TIER3='
context-guru-plugin
'
if [ -z "${AFFECTED_RAW:-}" ]; then
  raw=$(AFFECTED_RAW=1 "$0" "$@")
  [ -z "${AFFECTED_EXCLUDED_OUT:-}" ] || : > "$AFFECTED_EXCLUDED_OUT"
  [ -n "$raw" ] || exit 0
  mod=$(cd "$(git rev-parse --show-toplevel)" && GOFLAGS= go list -m)
  skip=$(printf '%s' "$EXCLUDED_TIER3" | awk -v m="$mod" 'NF { print m "/" $1 }')
  grep -vxF -f <(printf '%s\n' "$skip") <<<"$raw" || true
  if [ -n "${AFFECTED_EXCLUDED_OUT:-}" ]; then
    grep -xF -f <(printf '%s\n' "$skip") <<<"$raw" > "$AFFECTED_EXCLUDED_OUT" || true
  fi
  exit 0
fi
root=$(git rev-parse --show-toplevel)
cd "$root"
export GOFLAGS=

modpath=$(go list -m)
all() { go list -e ./... ; }

base=$(git merge-base "$base_ref" HEAD 2>/dev/null) || { all; exit 0; }
files=$(git diff --name-only --no-renames "$base" HEAD)
[ -n "$files" ] || exit 0

# Whole-module triggers.
while IFS= read -r f; do
  case $f in
    go.mod|go.sum|*/go.mod|*/go.sum|Makefile|*/Makefile|.github/workflows/ci.yaml|internal/testutil/*)
      # A go.mod under testdata is a fixture, not the module.
      case $f in */testdata/*) continue ;; esac
      all; exit 0 ;;
  esac
done <<<"$files"

# Embedded files: every //go:embed pattern, as a path from the repo root.
EMB=()
while IFS= read -r line; do
  f=${line%%:*}; rest=${line#*//go:embed}; d=$(dirname "$f")
  set -f
  for pat in $rest; do
    pat=${pat#all:}; pat=${pat//\"/}
    [ "$d" = . ] && EMB+=("$pat") || EMB+=("$d/$pat")
  done
  set +f
done < <(git grep -n -H '^//go:embed ' HEAD -- '*.go' | sed -E 's/^[^:]+:([^:]+):[0-9]+:/\1:/')
is_embedded() { local f=$1 e; for e in "${EMB[@]+"${EMB[@]}"}"; do
  # shellcheck disable=SC2053 # $e is a glob on purpose
  [[ $f == $e || $f == "$e"/* ]] && return 0; done; return 1; }

# Directories that hold a Go file at HEAD (as "go list ./...": no testdata, no _dir, no .dir).
GODIRS=$(git ls-tree -r --name-only HEAD | grep '\.go$' | awk -F/ '{ d="."; ok=1
    for (i=1;i<NF;i++) { if ($i=="testdata" || $i ~ /^[_.]/) ok=0; d = (d=="." ? $i : d "/" $i) }
    if (ok) print d }' | sort -u)
has_go() { grep -qxF -- "$1" <<<"$GODIRS"; }

seeds=()
direct=()
while IFS= read -r f; do
  d=; walk=0
  while IFS= read -r q; do [ -z "$q" ] || direct+=("$modpath/$q"); done < <(direct_map "$f")
  case $f in
    testdata/*) d=.; walk=1 ;;
    */testdata/*) d=${f%%/testdata/*}; walk=1 ;;
    *.go) d=$(dirname "$f") ;;
    *) if is_embedded "$f"; then d=$(dirname "$f"); walk=1; else continue; fi ;;
  esac
  if [ "$walk" = 1 ]; then while [ "$d" != . ] && ! has_go "$d"; do d=$(dirname "$d"); done; fi
  # A deleted package has no Go file left: its importers changed in the same PR.
  has_go "$d" || continue
  # internal/boundary scans every non-test .go file of the repo.
  direct+=("$modpath/internal/boundary")
  if [ "$d" = . ]; then seeds+=("$modpath"); else seeds+=("$modpath/$d"); fi
done <<<"$files"
[ "${#seeds[@]}" -gt 0 ] || [ "${#direct[@]}" -gt 0 ] || exit 0
[ "${#seeds[@]}" -gt 0 ] || seeds=("$modpath/__none__")

# The reverse import map, then the closure.
go list -e -f '{{.ImportPath}} {{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}' ./... |
  awk -v seeds="${seeds[*]}" '
    BEGIN { n = split(seeds, s, " "); for (i = 1; i <= n; i++) if (s[i] != "") { want[s[i]] = 1; queue[++qt] = s[i] } }
    { for (i = 2; i <= NF; i++) if ($i != $1) { rev[$i] = rev[$i] " " $1 }; known[$1] = 1 }
    END {
      for (qh = 1; qh <= qt; qh++) {
        m = split(rev[queue[qh]], r, " ")
        for (j = 1; j <= m; j++) if (!(r[j] in want)) { want[r[j]] = 1; queue[++qt] = r[j] }
      }
      for (p in want) if (p in known) print p
    }' | { cat; printf '%s\n' "${direct[@]+"${direct[@]}"}"; } | awk 'NF' | sort -u |
  { grep -xF -f <(go list -e ./...) || true; }
