#!/usr/bin/env bash
# squash-merge.sh <pr> [--note-file <file>] [--assisted-by <text>] [--accept-carry-over <approved-sha>] [--dry-run]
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
#   - `git merge-tree` finds no conflict with the base.
# --dry-run runs these checks, prints the message, and stops. Without it the script runs
# `gh pr merge <pr> --squash --admin --match-head-commit <sha> --subject ... --body-file ...` and prints
# the merge commit. Read the behavior-change and data-dependence lines of the PR first (pr-status.sh).
# The merge uses --admin. check-ready.sh has already checked the reviews, the checks, DCO and CodeQL.
# Exit 0: merged, or dry-run done. Exit 1: refused. Exit 2: wrong input, a gh call failed, or git is older than 2.38.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
usage='usage: squash-merge.sh <pr> [--note-file <file>] [--assisted-by <text>] [--accept-carry-over <approved-sha>] [--dry-run]'
case "${1:-}" in
  -h|--help) sed -n '2,26p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  ''|*[!0-9]*) echo "$usage" >&2; exit 2 ;;
esac
pr=$1; shift
note=; assisted=${ASSISTED_BY:-}; carry=; dry=0
while [ $# -gt 0 ]; do
  case $1 in
    --note-file) [ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }; note=$2; shift 2 ;;
    --assisted-by) [ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }; assisted=$2; shift 2 ;;
    --accept-carry-over) [ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }; carry=$2; shift 2 ;;
    --dry-run) dry=1; shift ;;
    *) echo "$usage" >&2; exit 2 ;;
  esac
done
[ -n "$assisted" ] || { echo "ERROR: Assisted-By is required (--assisted-by or ASSISTED_BY)" >&2; exit 2; }
[ -z "$note" ] || [ -f "$note" ] || { echo "ERROR: no note file $note" >&2; exit 2; }
repo=${CG_REPO:-rossoctl/context-guru}
check_ready=${CG_CHECK_READY:-$here/check-ready.sh}
approval=${CG_APPROVAL_STILL_VALID:-$here/approval-still-valid.sh}
api() { local what=$1; shift; gh "$@" || { echo "ERROR: could not read $what from GitHub (gh $1 failed)" >&2; exit 2; }; }
refuse() { echo "REFUSED: $*" >&2; exit 1; }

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
  [ -n "$carry" ] || { echo "$out"; refuse "check-ready.sh says not ready (use --accept-carry-over only for a head that moved after approval)"; }
  other=$(grep '^NOT READY' <<<"$out" | grep -v 'not the head (run approval-still-valid.sh)' || true)
  [ -z "$other" ] || { echo "$other"; refuse "a failure other than a moved head"; }
  # Each "reviewer N approved <sha>" line of check-ready must name the sha you pass.
  for named in $(grep -oE 'approved [0-9a-f]+, not the head' <<<"$out" | awk '{print $2}' | tr -d ,); do
    [[ $carry == "$named"* || $named == "$carry"* ]] || refuse "a reviewer approved $named, not $carry"
  done
  arc=0; aout=$("$approval" "$pr" "$carry" "$repo" 2>&1) || arc=$?
  grep -qE '^(SAME CHANGE|COMMENTS ONLY|LISTS ONLY)' <<<"$aout" || { echo "$aout" | tail -5; refuse "the approval of ${carry:0:12} does not carry over"; }
  echo "approval carries over: $(grep -E '^(SAME CHANGE|COMMENTS ONLY|LISTS ONLY)' <<<"$aout" | cut -d: -f1)"
fi

# 2. No conflict with the base.
git fetch -q origin "$base" && git fetch -q origin "pull/$pr/head" || { echo "ERROR: git fetch failed" >&2; exit 2; }
[ "$(git rev-parse FETCH_HEAD)" = "$sha" ] || refuse "the head moved: pull/$pr/head is not $sha"
mrc=0; git merge-tree --write-tree "origin/$base" "$sha" >/dev/null 2>&1 || mrc=$?
[ "$mrc" != 1 ] || refuse "the PR conflicts with origin/$base"
[ "$mrc" = 0 ] || { echo "ERROR: git merge-tree failed (exit $mrc). It needs git 2.38 or newer." >&2; exit 2; }
echo "merge-tree: clean"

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
