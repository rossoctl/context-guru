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

# The rebase rule. A = approved head (base M0). The base moves to M1. Each new head sits on M1.
reset
g checkout -q -b appr main; seq 1 10 | sed 's/^/line /' > "$d/work/b"; g add -A; g commit -q -m appr
appr=$(g rev-parse HEAD); g checkout -q main
echo m > "$d/work/m"; g add -A; g commit -q -m moved; g push -q origin main
newhead() { # name, then file contents of b on stdin; extra files by a hook in $extra
  g checkout -q -b "$1" main; cat > "$d/work/b"; [ -z "${extra:-}" ] || echo x > "$d/work/$extra"
  g add -A; g commit -q -m "$1"; head=$(g rev-parse HEAD); g push -q -f origin "HEAD:refs/pull/1/head"; g checkout -q main
}
rebase_reset() {
  reset; echo "$head" > "$d/head"; echo "$head" > "$d/head2"; echo "$head" > "$d/ready-head"
  echo 1 > "$d/ready-rc"
  echo "NOT READY: reviewer 1 approved ${appr:0:12}, not the head (run approval-still-valid.sh)" > "$d/ready-out"
  echo "CHANGED: new code" > "$d/approval-out"
  printf 'Why: small fix.\nRebase rule: 2 lines in b differ, both sides kept.\n' > "$d/note-rule"
  printf 'Why: small fix.\n' > "$d/note-norule"
}
extra= newhead small < <(seq 1 10 | sed 's/^/line /; 3s/.*/line 3 fixed/; 7s/.*/line 7 fixed/')
rebase_reset
out=$(run --assisted-by X --accept-rebase "$appr"); rc=$?
ok "rebase without a note is refused" "$rc" 1; check "names the note" 'needs --note-file with a line that starts with "Rebase rule:"'
out=$(run --assisted-by X --accept-rebase "$appr" --note-file "$d/note-norule"); rc=$?
ok "rebase with a note without the line is refused" "$rc" 1
out=$(run --assisted-by X --accept-rebase "$appr" --accept-carry-over "$appr" --note-file "$d/note-rule"); rc=$?
ok "both flags exit 2" "$rc" 2
out=$(run --assisted-by X --note-file "$d/note-rule"); rc=$?
ok "CHANGED without a rebase flag is refused" "$rc" 1
out=$(run --assisted-by X --accept-rebase "$appr" --note-file "$d/note-rule"); rc=$?
ok "small conflict fix is accepted" "$rc" 0
check "prints the verdict" 'approval-still-valid: CHANGED'
check "prints the file" 'differs: b \(4 lines\)'
grep -q "^Approval at ${appr:0:12} kept under the rebase rule: 4 lines differ in b\.\$" "$d/merge-body" && echo "ok   body carries the rebase-rule line" || { echo "FAIL body rebase-rule line: $(cat "$d/merge-body" 2>&1)"; fails=1; }
grep -q '^Rebase rule:' "$d/merge-body" && echo "ok   body keeps the note" || { echo "FAIL note missing"; fails=1; }
rebase_reset
out=$(run --assisted-by X --accept-rebase "$appr" --note-file "$d/note-rule" --rebase-max-lines 3); rc=$?
ok "over a custom limit is refused" "$rc" 1; check "names the limit" 'REFUSED: 4 lines differ .* \(limit 3\)'
[ ! -e "$d/merge-args" ] && echo "ok   no merge over the limit" || { echo "FAIL merged over the limit"; fails=1; }
extra= newhead big < <(seq 1 40 | sed 's/^/other /'); rebase_reset
out=$(run --assisted-by X --accept-rebase "$appr" --note-file "$d/note-rule"); rc=$?
ok "over the default limit is refused" "$rc" 1; check "names the count" 'REFUSED: [0-9]+ lines differ'
extra=c newhead added < <(seq 1 10 | sed 's/^/line /'); rebase_reset
out=$(run --assisted-by X --accept-rebase "$appr" --note-file "$d/note-rule"); rc=$?
ok "a file added to the PR is refused" "$rc" 1; check "names the file rule" 'added to or removed from'
extra= newhead cmt < <(seq 1 10 | sed 's/^/line /'); rebase_reset
out=$(run --assisted-by X --accept-rebase "$appr" --note-file "$d/note-rule" --dry-run); rc=$?
ok "identical net diff is accepted" "$rc" 0; check "zero lines" 'Approval at .* 0 lines differ in no files'
# Line classes: blank lines and whole-line comments in a .sh file do not count. A directive counts.
# The generated page does not count.
mkh() { # name, then contents of t.sh on stdin
  g checkout -q -b "$1" main; seq 1 10 | sed 's/^/line /' > "$d/work/b"; cat > "$d/work/t.sh"
  mkdir -p "$d/work/docs"; echo "$1" > "$d/work/docs/data-dependence.md"
  g add -A; g commit -q -m "$1"; head=$(g rev-parse HEAD); g push -q -f origin "HEAD:refs/pull/1/head"; g checkout -q main
}
g checkout -q -b appr2 main; seq 1 10 | sed 's/^/line /' > "$d/work/b"; printf 'echo hi\n' > "$d/work/t.sh"
mkdir -p "$d/work/docs"; echo old > "$d/work/docs/data-dependence.md"; g add -A; g commit -q -m appr2; appr=$(g rev-parse HEAD); g checkout -q main
mkh cmts < <(printf 'echo hi\n\n# a note\n#\n# another note\n')
rebase_reset
out=$(run --assisted-by X --accept-rebase "$appr" --note-file "$d/note-rule" --dry-run); rc=$?
ok "blank lines, # comments and the generated page count 0" "$rc" 0; check "zero lines for comments" 'Approval at .* 0 lines differ in no files'
mkh dirs < <(printf '#!/bin/sh\necho hi\n# shellcheck disable=SC2086\n')
rebase_reset
out=$(run --assisted-by X --accept-rebase "$appr" --note-file "$d/note-rule" --rebase-max-lines 1 --dry-run); rc=$?
ok "#! and shellcheck lines count" "$rc" 1; check "two directive lines" 'REFUSED: 2 lines differ'
out=$(run --assisted-by X --rebase-max-lines 3 --dry-run); rc=$?; ok "--rebase-max-lines without --accept-rebase exits 2" "$rc" 2
rebase_reset; echo "" > "$d/approval-out"
out=$(run --assisted-by X --accept-rebase "$appr" --note-file "$d/note-rule" --dry-run); rc=$?
ok "no verdict is refused" "$rc" 1; check "names the missing verdict" 'gave no verdict'
# restore the PR head for the conflict test below
head=$(g rev-parse pr); g push -q -f origin "pr:refs/pull/1/head"

# A conflict with the base is refused.
reset
g checkout -q -b clash main; echo other > "$d/work/b"; g add -A; g commit -q -m clash; g push -q origin HEAD:main; g checkout -q main
out=$(run --assisted-by X); rc=$?
ok "conflict exits 1" "$rc" 1; check "names the conflict" 'REFUSED: the PR conflicts'

"$script" --help | grep -q 'squash message' && echo "ok   --help" || { echo "FAIL --help"; fails=1; }
exit "$fails"
