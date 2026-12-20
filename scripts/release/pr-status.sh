#!/usr/bin/env bash
# pr-status.sh <pr>...: print one line per PR, from what GitHub holds now. It changes nothing.
#
# A line holds:
#   - the PR number, the head (8 characters), the base branch, the author, and mergeable;
#   - the offload-review markers of the last round that name the head: `rN/RR:verdict` for each reviewer N.
#     A marker is `<!-- offload-review reviewer=N round=R sha=S backend=B verdict=V -->`. It may stand in a
#     PR review or in a comment. A marker for an older head or an older round is not listed there;
#   - the last round (the highest R in any marker) and its sha, with `(head)` or `(stale)`;
#   - flags: `behavior`, `datadep` or `signoff` when the PR body names one. The words searched are
#     "Behavior change", "Data dependence", "sign-off" and "owner's yes". A line that says `none` or
#     `no feature change` after the colon does not count. A flag asks the integrator to read the body;
#   - the checks that fail or still run on the head (a skipped or neutral check is ignored).
#
# Set CG_REPO to read another repo. Exit 0: all PRs read. Exit 2: wrong input, or a gh call failed.
set -euo pipefail
usage='usage: pr-status.sh <pr>...  (--help)'
case "${1:-}" in
  -h|--help) sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  "") echo "$usage" >&2; exit 2 ;;
esac
repo=${CG_REPO:-rossoctl/context-guru}
api() { local what=$1; shift; gh "$@" || { echo "ERROR: could not read $what from GitHub (gh $1 failed)" >&2; exit 2; }; }
marker_re='<!-- offload-review reviewer=[12] round=[0-9]+ sha=[0-9a-f]+ backend=[a-z0-9_-]+ verdict=[a-z]+'

for pr in "$@"; do
  case $pr in ''|*[!0-9]*) echo "$usage" >&2; exit 2 ;; esac
  pj=$(api "the PR" pr view "$pr" --repo "$repo" --json number,headRefOid,baseRefName,author,mergeable,body,statusCheckRollup)
  head=$(jq -r .headRefOid <<<"$pj")
  # One assignment for each call, so a failed call stops the script (exit 2).
  rtext=$(api "the reviews" api --paginate "repos/$repo/pulls/$pr/reviews" --jq '.[].body')
  ctext=$(api "the comments" api --paginate "repos/$repo/issues/$pr/comments" --jq '.[].body')
  texts=$rtext$'\n'$ctext
  markers=$(grep -oE "$marker_re" <<<"$texts" | sort -u || true)

  at_head=; last=; lastsha=
  if [ -n "$markers" ]; then
    last=$(sed -E 's/.* round=([0-9]+) .*/\1/' <<<"$markers" | sort -n | tail -1)
    while IFS= read -r m; do
      r=$(sed -E 's/.* reviewer=([12]) .*/\1/' <<<"$m"); rd=$(sed -E 's/.* round=([0-9]+) .*/\1/' <<<"$m")
      s=$(sed -E 's/.* sha=([0-9a-f]+) .*/\1/' <<<"$m"); v=$(sed -E 's/.* verdict=([a-z]+)$/\1/' <<<"$m")
      # Same test as check-ready.sh: the marker sha equals the head. Only the last round is listed.
      if [ "$rd" = "$last" ]; then
        if [ "$s" = "$head" ]; then at_head+="r$r/R$rd:$v,"; lastsha="${s:0:8}(head)"; elif [ -z "$lastsha" ]; then lastsha="${s:0:8}(stale)"; fi
      fi
    done <<<"$markers"
  fi
  [ -n "$at_head" ] && at_head=${at_head%,} || at_head=none

  body=$(jq -r '.body // ""' <<<"$pj")
  flags=
  # flag <name> <regex>: set when a body line matches and does not say none / no feature change.
  flag() { local hit; hit=$(grep -iE "$2" <<<"$body" | grep -viE ':[[:space:]*]*(none|no feature change)\b' || true); [ -z "$hit" ] || flags+="$1,"; }
  flag behavior 'Behavior change'
  flag datadep 'Data dependence'
  flag signoff "sign-off|owner's yes"
  [ -n "$flags" ] && flags=${flags%,} || flags=none

  bad=$(jq -r '
    [.statusCheckRollup[]? |
      if .__typename == "StatusContext" then
        (if .state == "SUCCESS" then empty elif (.state == "PENDING" or .state == "EXPECTED") then "pending:\(.context)" else "failing:\(.context)" end)
      else
        (if .status != "COMPLETED" then "pending:\(.name)"
         elif (.conclusion == "SUCCESS" or .conclusion == "SKIPPED" or .conclusion == "NEUTRAL") then empty
         else "failing:\(.name)" end)
      end] | join(",")' <<<"$pj")
  [ -n "$bad" ] || bad=ok

  printf '#%s head=%s base=%s author=%s mergeable=%s reviews@head=%s last=R%s sha=%s flags=%s checks=%s\n' \
    "$pr" "${head:0:8}" "$(jq -r .baseRefName <<<"$pj")" "$(jq -r '.author.login // "?"' <<<"$pj")" \
    "$(jq -r .mergeable <<<"$pj")" "$at_head" "${last:-none}" "${lastsha:-none}" "$flags" "$bad"
done
