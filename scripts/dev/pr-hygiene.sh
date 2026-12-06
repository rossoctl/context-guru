#!/usr/bin/env bash
# pr-hygiene.sh <base-ref> [--body-file <file>]
# pr-hygiene.sh --body-only --body-file <file>
#   (the second form runs only item 4, with no git; scripts/release/check-ready.sh uses it): PR hygiene checks that the integrator did by hand.
# It reads the PR diff against its merge base with <base-ref>. A change that only comes in with a
# merge of main is not in that diff, so it does not count.
#
#   1. go.mod: a line the PR adds or changes must not pin a pseudo-version (v0.0.0-<date>-<sha>,
#      vX.Y.Z-0.<date>-<sha>, vX.Y.Z-pre.0.<date>-<sha>). Modules that publish no tags are allowed
#      (list below; CLAUDE.md, "Conventions").
#   2. No binary and no LFS file: a changed file with numstat "-", an added filter=lfs line in a
#      .gitattributes file, or an added LFS pointer file. Deleting a file is fine.
#   3. Commit trailers: each non-merge commit has Signed-off-by, and has no Co-Authored-By and no
#      "Generated with" line. The Signed-off-by rule is the same one the DCO check and
#      scripts/release/check-ready.sh apply (a "Signed-off-by: " line anywhere in the message).
#   4. Only with --body-file: the PR body has no close keyword in a negation ("does not close #N").
#      GitHub closes the issue anyway. Write "Refs #N".
#
# Items 1 to 3 read git only. Exit 0: clean. Exit 1: a finding (each one is printed). Exit 2: bad input
# (the reason goes to stderr).
#
# Known limits: a doc or a test fixture that adds a line with the LFS pointer header
# ("version https://git-lfs.github.com/spec/v1") is flagged as an LFS file. Accepted. Write the line
# in another form, or do not add it. The allowed-module list below is the one in CLAUDE.md
# ("Conventions"); pr-hygiene_test.sh keeps the two in step.
set -uo pipefail
usage='usage: pr-hygiene.sh <base-ref> [--body-file <file>] | --body-only --body-file <file>'
[ $# -ge 1 ] || { echo "$usage" >&2; exit 2; }
base=$1
shift
body=
while [ $# -gt 0 ]; do
  case $1 in
    --body-file) [ $# -ge 2 ] || { echo "--body-file needs a file" >&2; exit 2; }; body=$2; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done
fail=0
no() { echo "FAIL $*"; fail=1; }
if [ "$base" = --body-only ]; then
  [ -n "$body" ] || { echo "$usage" >&2; exit 2; }
else
mb=$(git merge-base "$base" HEAD) || { echo "no merge base between $base and HEAD (fetch more history)" >&2; exit 2; }

# 1. Pseudo-versions on added go.mod lines.
# Modules that publish no tags (a trailing * is a prefix match).
allowed_modules='go.starlark.net github.com/remyoudompheng/bigfft google.golang.org/genproto/googleapis/*'
allowed_mod() { local a; for a in $allowed_modules; do case $a in *'*') [[ $1 == "${a%\*}"* ]] && return 0 ;; *) [ "$1" = "$a" ] && return 0 ;; esac; done; return 1; }
pseudo='v[0-9]+\.[0-9]+\.[0-9]+-([0-9A-Za-z.-]*\.)?[0-9]{14}-[0-9a-f]{12}'
file=
while IFS= read -r line; do
  case $line in
    '+++ '*) file=${line#+++ b/} ;;
    '+++'*|'---'*) ;;
    +*)
      case $file in go.mod|*/go.mod) ;; *) continue ;; esac
      grep -Eq "$pseudo" <<<"$line" || continue
      # The module is the one that gets pinned: after "=>" in a replace, else the first field after an
      # optional require/exclude keyword. A retract line, or a version-only line inside a retract block,
      # names no module.
      mod=$(awk '{ for (i = 1; i <= NF; i++) if ($i == "=>") { print $(i + 1); exit }
                   if ($1 == "retract" || $1 ~ /^(v[0-9]|\[)/) exit
                   if ($1 == "require" || $1 == "replace" || $1 == "exclude") print $2; else print $1 }' <<<"${line#+}")
      [ -n "$mod" ] || continue
      allowed_mod "$mod" && continue
      no "go.mod pseudo-version ($file): ${line#+}  (pin a released tag)" ;;
  esac
done < <(git diff -U0 --no-color "$mb" HEAD -- go.mod '*/go.mod')

# 2. Binary and LFS files. Deleted files do not count.
while IFS=$'\t' read -r add del path; do
  [ "$add" = - ] && [ "$del" = - ] && no "binary file added or changed: $path"
done < <(git diff --numstat --no-renames --diff-filter=AMCR "$mb" HEAD)
git diff -U0 --no-color "$mb" HEAD -- .gitattributes '*/.gitattributes' | grep -E '^\+[^+].*filter=lfs' \
  | while IFS= read -r l; do echo "FAIL LFS path in .gitattributes: ${l#+}"; done | grep . && fail=1
lfs=$(git diff --name-only --no-renames --diff-filter=AMCR -G'^version https://git-lfs\.github\.com/spec/v1' "$mb" HEAD)
if [ -n "$lfs" ]; then
  while IFS= read -r p; do no "LFS pointer file added or changed: $p"; done <<<"$lfs"
fi

# 3. Commit trailers. Merge commits (a merge of main) are skipped, as the DCO check skips them.
for c in $(git rev-list --no-merges "$mb..HEAD"); do
  msg=$(git log -1 --format=%B "$c"); s=${c:0:12}
  grep -q 'Signed-off-by: ' <<<"$msg" || no "commit $s has no Signed-off-by"
  grep -qiE '^[[:space:]]*co-authored-by:' <<<"$msg" && no "commit $s has a Co-Authored-By line"
  grep -qiE '^[^[:alnum:]]*generated with' <<<"$msg" && no "commit $s has a \"Generated with\" line"
done

fi

# 4. Close keyword in a negation in the PR body.
if [ -n "$body" ]; then
  [ -r "$body" ] || { echo "cannot read $body" >&2; exit 2; }
  ref='(https://github\.com/[^[:space:]]+/issues/[0-9]+|([[:alnum:]_.-]+/[[:alnum:]_.-]+)?#[0-9]+)'
  neg="(not|n't|n’t|never|cannot|won't|won’t)"
  kw='(close[sd]?|fix(e[sd]|es)?|resolve[sd]?)'
  hits=$(grep -Ein "${neg}[[:space:]]+([[:alpha:]]+[[:space:]]+){0,2}${kw}[:[:space:]]+${ref}" "$body" || true)
  if [ -n "$hits" ]; then
    while IFS= read -r h; do no "PR body, line ${h%%:*}: close keyword in a negation: ${h#*:} (write \"Refs #N\")"; done <<<"$hits"
  fi
fi

[ "$fail" = 0 ] && echo "pr-hygiene: ok"
exit "$fail"
