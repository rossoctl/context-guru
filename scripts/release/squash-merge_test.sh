#!/usr/bin/env bash
# squash-merge_test.sh: tests for squash-merge.sh in a throw-away git repo. A stub gh serves canned
# JSON and records the merge call. check-ready.sh and approval-still-valid.sh are stubs. No network.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
script=$here/squash-merge.sh
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
fails=0
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@t GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@t
git init -q --bare -b main "$d/origin.git"
git init -q -b main "$d/work"; g() { git -C "$d/work" "$@"; }
g remote add origin "$d/origin.git"
echo a > "$d/work/a"; g add -A; g commit -q -m base; g push -q origin main
g checkout -q -b pr; echo b > "$d/work/b"; g add -A; g commit -q -m x; g push -q origin HEAD:refs/pull/1/head
g checkout -q main
head=$(g rev-parse pr)
git config --global --get user.name >/dev/null 2>&1 || true
g config user.name "Merger Person"; g config user.email merger@example.com

cat > "$d/gh" <<'STUB'
#!/usr/bin/env bash
dir=$(dirname "$0")
case "$1 $2" in
  "pr view")
    if grep -q mergeCommit <<<"$*"; then echo mergecommit0000; exit 0; fi
    # "--json headRefOid --jq .headRefOid" (the second read) gets the moved head when asked.
    if grep -q -- '--jq' <<<"$*"; then cat "$dir/head2"; exit 0; fi
    jq -n --arg h "$(cat "$dir/head")" '{headRefOid:$h,baseRefName:"main",title:"feat: add b"}' ;;
  "api --paginate")
    if grep -q 'select(startswith' <<<"$*"; then cat "$dir/signoffs"; else cat "$dir/subjects"; fi ;;
  "pr merge") printf '%s\n' "$@" > "$dir/merge-args"; while [ $# -gt 0 ]; do [ "$1" = --body-file ] && cp "$2" "$dir/merge-body"; shift; done ;;
esac
STUB
cat > "$d/check-ready.sh" <<'STUB'
#!/usr/bin/env bash
dir=$(dirname "$0")
echo "head: $(cat "$dir/ready-head")"; cat "$dir/ready-out"; exit "$(cat "$dir/ready-rc")"
STUB
cat > "$d/approval.sh" <<'STUB'
#!/usr/bin/env bash
dir=$(dirname "$0"); cat "$dir/approval-out"; exit 0
STUB
chmod +x "$d/gh" "$d/check-ready.sh" "$d/approval.sh"
export PATH="$d:$PATH" CG_CHECK_READY="$d/check-ready.sh" CG_APPROVAL_STILL_VALID="$d/approval.sh"

reset() {
  echo "$head" > "$d/head"; echo "$head" > "$d/head2"; echo "$head" > "$d/ready-head"
  echo "READY (now read the diff)" > "$d/ready-out"; echo 0 > "$d/ready-rc"; echo "SAME CHANGE: x" > "$d/approval-out"
  printf 'feat: add b\nfix: a thing\n' > "$d/subjects"
  printf 'Signed-off-by: Ann <ann@example.com>\nSigned-off-by: Ann <ann@example.com>\nSigned-off-by: Bob <bob@example.com>\n' > "$d/signoffs"
  rm -f "$d/merge-args" "$d/merge-body"
}
run() { (cd "$d/work" && "$script" 1 "$@" 2>&1); }
check() { if grep -qE -- "$2" <<<"$out"; then echo "ok   $1"; else echo "FAIL $1 (want /$2/ in: $out)"; fails=1; fi; }
ok() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1 (got $2, want $3)"; fails=1; fi; }

# Dry run: message and trailer order. The Co-Authored-By line in the note is dropped.
reset
printf 'Approved by 2 reviews at the head.\nCo-Authored-By: Claude <x@y>\nGenerated with Claude Code\nOwner said yes.\n' > "$d/note"
out=$(run --dry-run --note-file "$d/note" --assisted-by "Claude Test"); rc=$?
ok "dry run exits 0" "$rc" 0
check "subject is title and number" '^feat: add b \(#1\)$'
check "commit subjects as bullets" '^- feat: add b$'
check "note kept" 'Owner said yes'
if grep -qiE 'Co-Authored-By|Generated with' <<<"$out"; then echo "FAIL Co-Authored-By or Generated with kept"; fails=1; else echo "ok   Co-Authored-By and Generated with dropped"; fi
trailers=$(grep -E '^(Signed-off-by|Assisted-By):' <<<"$out")
want=$'Signed-off-by: Ann <ann@example.com>\nSigned-off-by: Bob <bob@example.com>\nAssisted-By: Claude Test\nSigned-off-by: Merger Person <merger@example.com>'
ok "trailer order, unique" "$trailers" "$want"
[ ! -e "$d/merge-args" ] && echo "ok   dry run does not merge" || { echo "FAIL dry run merged"; fails=1; }

# Assisted-By is required.
out=$(run --dry-run); rc=$?; ok "no Assisted-By exits 2" "$rc" 2

# Real merge: flags, and the body goes through a file.
reset
out=$(run --assisted-by "Claude Test"); rc=$?
ok "merge exits 0" "$rc" 0
check "prints the merge commit" 'merged: mergecommit0000'
args=$(tr '\n' ' ' < "$d/merge-args")
for want in '--squash' '--admin' "--match-head-commit $head" '--subject feat: add b \(#1\)' '--body-file'; do
  if grep -qE -- "$want" <<<"$args"; then echo "ok   merge arg $want"; else echo "FAIL merge arg $want in: $args"; fails=1; fi
done
grep -q '^Signed-off-by: Merger Person' "$d/merge-body" && echo "ok   body file holds the trailers" || { echo "FAIL body file"; fails=1; }

# The head moved: check-ready saw another head.
reset; echo cccccccc00000000000000000000000000000000 > "$d/ready-head"
out=$(run --assisted-by X); rc=$?
ok "moved head (check-ready) exits 1" "$rc" 1; check "REFUSED names the head" 'REFUSED: the head moved'
[ ! -e "$d/merge-args" ] && echo "ok   no merge on a moved head" || { echo "FAIL merged on a moved head"; fails=1; }

# The head moved after the message was built.
reset; echo cccccccc00000000000000000000000000000000 > "$d/head2"
out=$(run --assisted-by X); rc=$?
ok "moved head (second read) exits 1" "$rc" 1
[ ! -e "$d/merge-args" ] && echo "ok   no merge after a late move" || { echo "FAIL merged after a late move"; fails=1; }

# Not ready: refused. With a carry-over and only the moved-head failure: allowed.
reset; echo 1 > "$d/ready-rc"; echo "NOT READY: check lint: failure" > "$d/ready-out"
out=$(run --assisted-by X --accept-carry-over abc123); rc=$?
ok "other failure is refused even with carry-over" "$rc" 1; check "names it" 'REFUSED: a failure other than a moved head'
reset; echo 1 > "$d/ready-rc"; echo "NOT READY: reviewer 1 approved abc123def456, not the head (run approval-still-valid.sh)" > "$d/ready-out"
out=$(run --assisted-by X); rc=$?; ok "moved approval without the flag is refused" "$rc" 1
out=$(run --assisted-by X --accept-carry-over abc123); rc=$?; ok "carry-over merges" "$rc" 0
check "says which carry-over" 'approval carries over: SAME CHANGE'
reset; echo 1 > "$d/ready-rc"; echo "NOT READY: reviewer 1 approved abc123def456, not the head (run approval-still-valid.sh)" > "$d/ready-out"
echo "CHANGED: new code" > "$d/approval-out"
out=$(run --assisted-by X --accept-carry-over abc123); rc=$?; ok "CHANGED approval is refused" "$rc" 1

# Two reviewers name different heads: a carry-over sha that matches only one is refused.
reset; echo 1 > "$d/ready-rc"
printf 'NOT READY: reviewer 1 approved abc123def456, not the head (run approval-still-valid.sh)\nNOT READY: reviewer 2 approved fff999aaa000, not the head (run approval-still-valid.sh)\n' > "$d/ready-out"
out=$(run --assisted-by X --accept-carry-over abc123); rc=$?
ok "carry-over sha that one reviewer did not name is refused" "$rc" 1
# A missing flag value exits 2.
out=$(run --note-file); rc=$?; ok "missing flag value exits 2" "$rc" 2
reset
out=$(run --assisted-by X); check "reminder to read the rule results" 'rule results'

# A conflict with the base is refused.
reset
g checkout -q -b clash main; echo other > "$d/work/b"; g add -A; g commit -q -m clash; g push -q origin HEAD:main; g checkout -q main
out=$(run --assisted-by X); rc=$?
ok "conflict exits 1" "$rc" 1; check "names the conflict" 'REFUSED: the PR conflicts'

"$script" --help | grep -q 'squash message' && echo "ok   --help" || { echo "FAIL --help"; fails=1; }
exit "$fails"
