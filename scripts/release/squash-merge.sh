#!/usr/bin/env bash
# squash-merge.sh <pr> [--note-file <file>] [--assisted-by <text>] [--accept-carry-over <approved-sha>] [--accept-rebase <approved-sha>] [--rebase-max-lines <n>] [--dry-run]
#
# Build the squash message and merge the PR. Run it inside a clone, from a worktree at origin/main.
#
# Message:
#   subject  the PR title and " (#<pr>)"
#   body     the PR's commit subjects as bullets (merge commits left out), then the note file (its
#            Co-Authored-By and "Generated with" lines dropped), then the trailers
#   trailers every unique Signed-off-by of the PR's commits, then `Assisted-By: <text>`, then the
#            merger's own Signed-off-by (git config user.name and user.email)
# The Assisted-By text comes from --assisted-by or the ASSISTED_BY variable. It is required.
#
# It refuses to merge unless all of these hold:
#   - the head did not move: the head is read once, check-ready.sh names the same head, it is read
#     again before the merge, and `gh pr merge` gets --match-head-commit;
#   - check-ready.sh says READY. Or you pass --accept-carry-over <approved-sha>: then the only
#     failure may be "reviewer N approved <old>, not the head", and approval-still-valid.sh must
#     print SAME CHANGE, COMMENTS ONLY or LISTS ONLY;
#     Or you pass --accept-rebase <approved-sha> (needs --note-file with a line that starts with
#     "Rebase rule:" and says why the delta is small). The same failure is allowed. Any verdict of
#     approval-still-valid.sh is accepted and printed. The script then compares the PR's own net
#     diff at <approved-sha> with the net diff now, file by file. It refuses when a file was added
#     to or removed from the PR's diff, or when more than --rebase-max-lines (default 20) lines
#     differ. Blank lines, whole-line comments (`// ` in .go, `# ` in .sh) and docs/data-dependence.md do not count.
#     The squash body then gets the line "Approval at <sha> kept under the rebase rule: ...";
#   - `git merge-tree` finds no conflict with the base.
# --dry-run runs these checks, prints the message, and stops. Without it the script runs
# `gh pr merge <pr> --squash --admin --match-head-commit <sha> --subject ... --body-file ...` and prints
# the merge commit. Read the behavior-change and data-dependence lines of the PR first (pr-status.sh).
# The merge uses --admin. check-ready.sh has already checked the reviews, the checks, DCO and CodeQL.
# Exit 0: merged, or dry-run done. Exit 1: refused. Exit 2: wrong input, a gh call failed, or git is older than 2.38.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
usage='usage: squash-merge.sh <pr> [--note-file <file>] [--assisted-by <text>] [--accept-carry-over <approved-sha>] [--accept-rebase <approved-sha>] [--rebase-max-lines <n>] [--dry-run]'
case "${1:-}" in
  -h|--help) sed -n '2,32p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  ''|*[!0-9]*) echo "$usage" >&2; exit 2 ;;
esac
pr=$1; shift
note=; assisted=${ASSISTED_BY:-}; carry=; rebase=; maxlines=20; dry=0
while [ $# -gt 0 ]; do
  case $1 in
    --note-file) [ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }; note=$2; shift 2 ;;
    --assisted-by) [ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }; assisted=$2; shift 2 ;;
    --accept-carry-over) [ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }; carry=$2; shift 2 ;;
    --accept-rebase) [ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }; rebase=$2; shift 2 ;;
    --rebase-max-lines) [ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }; maxlines=$2; shift 2 ;;
    --dry-run) dry=1; shift ;;
    *) echo "$usage" >&2; exit 2 ;;
  esac
done
[ -n "$assisted" ] || { echo "ERROR: Assisted-By is required (--assisted-by or ASSISTED_BY)" >&2; exit 2; }
[ "$maxlines" = 20 ] || [ -n "$rebase" ] || { echo "ERROR: --rebase-max-lines needs --accept-rebase" >&2; exit 2; }
[ -z "$carry" ] || [ -z "$rebase" ] || { echo "ERROR: use --accept-carry-over or --accept-rebase, not both" >&2; exit 2; }
case "$maxlines" in ''|*[!0-9]*) echo "ERROR: --rebase-max-lines needs a number" >&2; exit 2 ;; esac
[ -z "$note" ] || [ -f "$note" ] || { echo "ERROR: no note file $note" >&2; exit 2; }
repo=${CG_REPO:-rossoctl/context-guru}
check_ready=${CG_CHECK_READY:-$here/check-ready.sh}
approval=${CG_APPROVAL_STILL_VALID:-$here/approval-still-valid.sh}
api() { local what=$1; shift; gh "$@" || { echo "ERROR: could not read $what from GitHub (gh $1 failed)" >&2; exit 2; }; }
refuse() { echo "REFUSED: $*" >&2; exit 1; }
if [ -n "$rebase" ]; then
  [ -n "$note" ] && grep -q '^Rebase rule:' "$note" || refuse "--accept-rebase needs --note-file with a line that starts with \"Rebase rule:\""
fi
approved=$carry${rebase}

pj=$(api "the PR" pr view "$pr" --repo "$repo" --json headRefOid,baseRefName,title)
sha=$(jq -r .headRefOid <<<"$pj"); base=$(jq -r .baseRefName <<<"$pj"); title=$(jq -r .title <<<"$pj")
echo "PR #$pr head $sha"

# 1. Ready, or an approval that carries over.
rc=0; out=$("$check_ready" "$pr" "$repo" 2>&1) || rc=$?
[ "$rc" != 2 ] || { echo "$out" >&2; echo "ERROR: check-ready.sh failed" >&2; exit 2; }
seen=$(sed -n 's/^head: //p' <<<"$out" | head -1)
[ "$seen" = "$sha" ] || refuse "the head moved: check-ready saw ${seen:0:12}, the PR read ${sha:0:12}"
if [ "$rc" = 0 ]; then
  echo "check-ready: READY"
else
  [ -n "$approved" ] || { echo "$out"; refuse "check-ready.sh says not ready (use --accept-carry-over or --accept-rebase only for a head that moved after approval)"; }
  other=$(grep '^NOT READY' <<<"$out" | grep -v 'not the head (run approval-still-valid.sh)' || true)
  [ -z "$other" ] || { echo "$other"; refuse "a failure other than a moved head"; }
  # Each "reviewer N approved <sha>" line of check-ready must name the sha you pass.
  for named in $(grep -oE 'approved [0-9a-f]+, not the head' <<<"$out" | awk '{print $2}' | tr -d ,); do
    [[ $approved == "$named"* || $named == "$approved"* ]] || refuse "a reviewer approved $named, not $approved"
  done
  arc=0; aout=$("$approval" "$pr" "$approved" "$repo" 2>&1) || arc=$?
  if [ -n "$rebase" ]; then
    verdict=$(grep -E '^(SAME CHANGE|COMMENTS ONLY|LISTS ONLY|CHANGED)' <<<"$aout" | cut -d: -f1 | head -1 || true)
    [ -n "$verdict" ] || { echo "$aout" | tail -5; refuse "approval-still-valid.sh gave no verdict for ${rebase:0:12}"; }
    echo "approval-still-valid: $verdict"
  else
    grep -qE '^(SAME CHANGE|COMMENTS ONLY|LISTS ONLY)' <<<"$aout" || { echo "$aout" | tail -5; refuse "the approval of ${carry:0:12} does not carry over"; }
    echo "approval carries over: $(grep -E '^(SAME CHANGE|COMMENTS ONLY|LISTS ONLY)' <<<"$aout" | cut -d: -f1)"
  fi
fi

# 2. No conflict with the base.
git fetch -q origin "$base" && git fetch -q origin "pull/$pr/head" || { echo "ERROR: git fetch failed" >&2; exit 2; }
[ "$(git rev-parse FETCH_HEAD)" = "$sha" ] || refuse "the head moved: pull/$pr/head is not $sha"
mrc=0; git merge-tree --write-tree "origin/$base" "$sha" >/dev/null 2>&1 || mrc=$?
[ "$mrc" != 1 ] || refuse "the PR conflicts with origin/$base"
[ "$mrc" = 0 ] || { echo "ERROR: git merge-tree failed (exit $mrc). It needs git 2.38 or newer." >&2; exit 2; }
echo "merge-tree: clean"

# 2b. The rebase rule: the PR's own net diff may differ only a little from the approved one.
rebase_line=
if [ -n "$rebase" ] && [ "$rc" != 0 ]; then
  git cat-file -e "$rebase^{commit}" 2>/dev/null || git fetch -q origin "$rebase" || { echo "ERROR: cannot fetch the approved head $rebase" >&2; exit 2; }
  ob=$(git merge-base "origin/$base" "$rebase"); nb=$(git merge-base "origin/$base" "$sha")
  generated=docs/data-dependence.md
  # A whole-line comment or a blank line does not count (.go and .sh only; other files count every line).
  countable() {
    local f=$1 t=${2#?}
    t=${t#"${t%%[![:space:]]*}"}
    [ -n "$t" ] || return 1
    case "$f" in
      *.go) case "$t" in "//go:"*|"//line"*|"//export"*|"// +build"*|"//+build"*) return 0 ;; "//"|"// "*) return 1 ;; esac ;;
      *.sh) case "$t" in "#!"*|"# shellcheck"*) return 0 ;; "#"|"# "*) return 1 ;; esac ;;
    esac
    return 0
  }
  changed() { git -c core.quotePath=false diff -U0 --no-color "$1" "$2" -- "$3" | grep -E '^[+-]' | grep -vE '^(\+\+\+|---) ' | LC_ALL=C sort || true; }
  oldf=$(git -c core.quotePath=false diff --name-only "$ob" "$rebase" | grep -vxF "$generated" || true)
  newf=$(git -c core.quotePath=false diff --name-only "$nb" "$sha" | grep -vxF "$generated" || true)
  [ "$oldf" = "$newf" ] || { diff <(echo "$oldf") <(echo "$newf") || true; refuse "a file was added to or removed from the PR's own diff since ${rebase:0:12}"; }
  total=0; differ=
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    n=0
    while IFS= read -r line; do
      [ -n "$line" ] || continue
      if countable "$f" "$line"; then n=$((n + 1)); fi
    done < <(LC_ALL=C comm -3 <(changed "$ob" "$rebase" "$f") <(changed "$nb" "$sha" "$f") | sed 's/^\t//')
    if [ "$n" -gt 0 ]; then echo "differs: $f ($n lines)"; total=$((total + n)); differ="${differ:+$differ, }$f"; fi
  done <<<"$newf"
  echo "rebase rule: $total lines differ (limit $maxlines)"
  [ "$total" -le "$maxlines" ] || refuse "$total lines differ from the approved diff (limit $maxlines)"
  rebase_line="Approval at ${rebase:0:12} kept under the rebase rule: $total lines differ in ${differ:-no files}."
fi

# 3. The message.
msg=$(mktemp "${TMPDIR:-/tmp}/squash-merge-$pr-XXXXXX"); trap 'rm -f "$msg"' EXIT
subjects=$(api "the commits" api --paginate "repos/$repo/pulls/$pr/commits" --jq '.[] | select((.parents | length) < 2) | .commit.message | split("\n")[0]')
signoffs=$(api "the commits" api --paginate "repos/$repo/pulls/$pr/commits" --jq '.[] | select((.parents | length) < 2) | .commit.message | split("\n")[] | select(startswith("Signed-off-by: "))')
name=$(git config user.name || true); email=$(git config user.email || true)
[ -n "$name" ] && [ -n "$email" ] || { echo "ERROR: git config user.name and user.email are needed for the merger's Signed-off-by" >&2; exit 2; }
mine="Signed-off-by: $name <$email>"
subject="$title (#$pr)"
{
  while IFS= read -r s; do [ -z "$s" ] || printf -- '- %s\n' "$s"; done <<<"$subjects"
  if [ -n "$note" ]; then printf '\n'; grep -viE '^[[:space:]]*(Co-Authored-By:|.*Generated with)' "$note" || true; fi
  if [ -n "$rebase_line" ]; then printf '\n%s\n' "$rebase_line"; fi
  printf '\n'
  grep -vxF "$mine" <<<"$signoffs" | awk 'NF && !seen[$0]++' || true
  printf 'Assisted-By: %s\n' "$assisted"
  printf '%s\n' "$mine"
} > "$msg"

if [ "$dry" = 1 ]; then
  echo "--- subject"; echo "$subject"; echo "--- body"; cat "$msg"; echo "--- dry run: nothing merged"
  exit 0
fi

# 4. Read the head once more, then merge at that head.
now=$(api "the PR" pr view "$pr" --repo "$repo" --json headRefOid --jq .headRefOid)
[ "$now" = "$sha" ] || refuse "the head moved to ${now:0:12} while the message was built"
gh pr merge "$pr" --repo "$repo" --squash --admin --match-head-commit "$sha" --subject "$subject" --body-file "$msg" \
  || { echo "ERROR: gh pr merge failed (if it is a GraphQL error, see RELEASING.md, Merge)" >&2; exit 2; }
echo "merged: $(gh pr view "$pr" --repo "$repo" --json mergeCommit --jq .mergeCommit.oid 2>/dev/null || echo "(merge commit not read)")"
echo "Next: read the merge's rule results (RELEASING.md, a merge that bypasses the branch rules). Tell the owner if a rule other than the review rule failed."
