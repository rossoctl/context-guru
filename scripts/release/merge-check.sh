#!/usr/bin/env bash
# merge-check.sh <pr>: test a PR merged with origin/main, in a temporary worktree. Run it inside a clone.
#
# Steps:
#   1. fetch origin/main and pull/<pr>/head;
#   2. `git merge-tree --write-tree` says whether the merge has a conflict. A conflict ends the run: CONFLICT;
#   3. make a detached worktree, merge the PR into it, and remove it on any exit;
#   4. run scripts/dev/pr-hygiene.sh (main's copy): a pseudo-version on a go.mod line the PR adds,
#      a binary or LFS file in the diff, and a baseline raise with no "Baseline raise:" line in the PR body;
#   5. run `go build ./...`, `go vet ./...` and `go test` (no -race) on the packages that
#      scripts/ci/affected-packages.sh (main's copy) prints. When it prints none, no Go-relevant
#      file changed, and the Go steps are skipped.
#
# It prints CLEAN or CONFLICT, then each step. Set CG_REPO to use another repo (for the base branch).
# A failed step is named, with its last lines, in the output and again at the end.
# Exit 0: CLEAN, hygiene clean, Go steps pass or skipped. Exit 1: conflict or a failed step. Exit 2: wrong input,
# or git is older than 2.38.
set -euo pipefail
case "${1:-}" in
  -h|--help) sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  ''|*[!0-9]*) echo "usage: merge-check.sh <pr>  (--help)" >&2; exit 2 ;;
esac
pr=$1
repo=${CG_REPO:-rossoctl/context-guru}
base=$(gh pr view "$pr" --repo "$repo" --json baseRefName --jq .baseRefName) || { echo "ERROR: gh pr view failed" >&2; exit 2; }
git fetch -q origin "$base" && git fetch -q origin "pull/$pr/head" || { echo "ERROR: git fetch failed" >&2; exit 2; }
sha=$(git rev-parse FETCH_HEAD)
echo "PR #$pr head ${sha:0:8} onto origin/$base"
mrc=0; git merge-tree --write-tree "origin/$base" "$sha" >/dev/null 2>&1 || mrc=$?
if [ "$mrc" = 1 ]; then
  echo "CONFLICT: the PR does not merge cleanly with origin/$base"
  exit 1
elif [ "$mrc" != 0 ]; then
  echo "ERROR: git merge-tree failed (exit $mrc). It needs git 2.38 or newer." >&2
  exit 2
fi
echo "CLEAN: merge-tree finds no conflict"

tmp=$(mktemp -d)
wt=$tmp/wt
cleanup() { git worktree remove --force "$wt" >/dev/null 2>&1 || true; rm -rf "$tmp"; git worktree prune >/dev/null 2>&1 || true; }
trap cleanup EXIT
git worktree add -q --detach "$wt" "origin/$base"
git -C "$wt" -c user.name=merge-check -c user.email=merge-check@localhost merge -q --no-ff -m "merge-check" "$sha" >/dev/null
fail=0
failed=
# fail_step <name> <logfile>: record a failed step, with the last lines of its log.
fail_step() { fail=1; failed+="$1 "; { echo "--- $1: last 20 lines"; tail -20 "$2"; } >> "$tmp/failures.txt"; }

# Main's copies of the helper scripts, so a PR that edits them cannot change the check.
git show "origin/$base:scripts/dev/pr-hygiene.sh" > "$tmp/pr-hygiene.sh"
git show "origin/$base:scripts/ci/affected-packages.sh" > "$tmp/affected-packages.sh"
chmod +x "$tmp/pr-hygiene.sh" "$tmp/affected-packages.sh"

# The PR body is an input: a baseline raise needs a "Baseline raise:" line in it.
body=$(gh pr view "$pr" --repo "$repo" --json body --jq .body) || { echo "ERROR: gh pr view failed" >&2; exit 2; }
# An empty body is "null" in the JSON. The script must see an empty file, not the word.
[ "$body" = null ] && body=
printf '%s\n' "$body" > "$tmp/pr-body.md"
if (cd "$wt" && "$tmp/pr-hygiene.sh" "origin/$base" --body-file "$tmp/pr-body.md") >"$tmp/hygiene.log" 2>&1; then echo "hygiene: clean (no go.mod pseudo-version, no binary or LFS file, no baseline raise without a reason)"
else echo "hygiene: FAIL"; cat "$tmp/hygiene.log"; fail_step hygiene "$tmp/hygiene.log"; fi

pkgs=$(cd "$wt" && env -u GOFLAGS "$tmp/affected-packages.sh" "origin/$base")
if [ -z "$pkgs" ]; then
  echo "go: skipped (no Go-relevant file changed)"
else
  echo "go: $(wc -l <<<"$pkgs" | tr -d ' ') package(s) to test"
  step() { local n=$1; shift; if (cd "$wt" && env -u GOFLAGS "$@") >"$tmp/$n.log" 2>&1; then echo "go $n: pass"; else echo "go $n: FAIL"; fail_step "go $n" "$tmp/$n.log"; fi; }
  step build go build ./...
  step vet go vet ./...
  # shellcheck disable=SC2086
  step test go test $pkgs
fi
if [ "$fail" = 0 ]; then echo "RESULT: CLEAN, all steps pass"
else
  echo "RESULT: CLEAN merge, but a step failed: $failed"
  cat "$tmp/failures.txt"
fi
exit "$fail"
