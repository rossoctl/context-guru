#!/usr/bin/env bash
# merge-check_test.sh: tests for merge-check.sh in a throw-away git repo. A stub gh names the base.
# No network. It needs git, jq and go.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
script=$here/merge-check.sh
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
fails=0
# The stub answers "pr view --json body" from $GH_BODY_FILE (or fails when $GH_BODY_FAIL exists), and names
# the base for every other call.
cat > "$d/gh" <<'STUB'
#!/usr/bin/env bash
case "$*" in
  *"--json body"*) [ -e "$GH_BODY_FAIL" ] && exit 1; cat "$GH_BODY_FILE" ;;
  *) echo main ;;
esac
STUB
chmod +x "$d/gh"; export PATH="$d:$PATH"
export GH_BODY_FILE=$d/ghbody GH_BODY_FAIL=$d/ghfail
: > "$GH_BODY_FILE"
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@t GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@t
g() { git -C "$d/work" "$@"; }

git init -q --bare -b main "$d/origin.git"
git init -q -b main "$d/work"
g remote add origin "$d/origin.git"
mkdir -p "$d/work/scripts/ci" "$d/work/scripts/dev"
cp "$root/scripts/ci/affected-packages.sh" "$d/work/scripts/ci/"
cp "$root/scripts/dev/pr-hygiene.sh" "$d/work/scripts/dev/"
printf 'module example.com/m\n\ngo 1.21\n' > "$d/work/go.mod"
printf 'package m\n\nfunc F() int { return 1 }\n' > "$d/work/m.go"
printf 'package m\n\nimport "testing"\n\nfunc TestF(t *testing.T) { if F() != 1 { t.Fatal("bad") } }\n' > "$d/work/m_test.go"
echo one > "$d/work/notes.txt"
g add -A; g commit -q -m base; g push -q origin main
# pr <n> <file> <content> <message>: a PR branch from the first commit, kept as pull/<n>/head.
pr() {
  g checkout -q -B "pr$1" "$base"
  printf '%s\n' "$3" > "$d/work/$2"
  g add -A; g commit -q -s -m "$4"
  git -C "$d/work" push -q origin "HEAD:refs/pull/$1/head"
  g checkout -q main
}
base=$(g rev-parse HEAD)

# main moves: it edits notes.txt.
echo two > "$d/work/notes.txt"; g commit -q -am "main moves"; g push -q origin main

run() { (cd "$d/work" && "$script" "$@" 2>&1); }
check() { if grep -qE -- "$2" <<<"$out"; then echo "ok   $1"; else echo "FAIL $1 (want /$2/ in: $out)"; fails=1; fi; }

pr 1 other.txt hello "docs only"
out=$(run 1); rc=$?
check "clean, no Go file: Go steps skipped" 'CLEAN: merge-tree.*'; check "skip line" 'go: skipped'
[ "$rc" = 0 ] && echo "ok   exit 0" || { echo "FAIL exit $rc"; fails=1; }

pr 2 m.go $'package m\n\nfunc F() int { return 1 }\n\nfunc G() int { return 2 }' "go change"
out=$(run 2); rc=$?
check "Go file: build, vet and test run" 'go build: pass'; check "vet" 'go vet: pass'; check "test" 'go test: pass'
[ "$rc" = 0 ] && echo "ok   Go PR exit 0" || { echo "FAIL Go PR exit $rc"; fails=1; }

pr 3 m.go $'package m\n\nfunc F() int { return 2 }' "breaks the test"
out=$(run 3); rc=$?
check "a failing test is reported" 'go test: FAIL'
check "the result names the failed step" 'RESULT: CLEAN merge, but a step failed: go test'
check "the end repeats the last lines" '--- go test: last 20 lines'
[ "$rc" = 1 ] && echo "ok   failing test exit 1" || { echo "FAIL failing test exit $rc"; fails=1; }

pr 4 notes.txt three "conflict"
out=$(run 4); rc=$?
check "conflict" '^CONFLICT'
[ "$rc" = 1 ] && echo "ok   conflict exit 1" || { echo "FAIL conflict exit $rc"; fails=1; }

pr 5 go.mod $'module example.com/m\n\ngo 1.21\n\nrequire example.com/dep v0.0.0-20260101120000-0123456789ab' "pseudo-version"
out=$(run 5); rc=$?
check "pseudo-version flagged" 'hygiene: FAIL'
[ "$rc" = 1 ] && echo "ok   hygiene exit 1" || { echo "FAIL hygiene exit $rc"; fails=1; }

# A baseline raise needs a "Baseline raise:" line in the PR body, which the stub gh serves.
mkdir -p "$d/work/internal/archcheck/baseline"
pr 6 internal/archcheck/baseline/h7.txt $'# header\nproxy/proxy.go 1' "baseline raise"
printf 'a body with no reason line\n' > "$GH_BODY_FILE"
out=$(run 6); rc=$?
check "raise without a reason line: hygiene fails" 'hygiene: FAIL'; check "it names the raised line" 'h7 proxy/proxy.go 0 -> 1'
[ "$rc" = 1 ] && echo "ok   raise without a reason exit 1" || { echo "FAIL raise without a reason exit $rc"; fails=1; }
printf 'Baseline raise: h7 proxy/proxy.go: a pair, not a sequence\n' > "$GH_BODY_FILE"
out=$(run 6); rc=$?
check "raise with a reason line: hygiene is clean" 'hygiene: clean'
[ "$rc" = 0 ] && echo "ok   raise with a reason exit 0" || { echo "FAIL raise with a reason exit $rc: $out"; fails=1; }
# An empty PR body is the word "null" in gh's output. It must not break the check.
printf 'null\n' > "$GH_BODY_FILE"
out=$(run 1); rc=$?
check "a null body counts as empty" 'hygiene: clean'
[ "$rc" = 0 ] && echo "ok   null body exit 0" || { echo "FAIL null body exit $rc"; fails=1; }
# gh fails on the body: exit 2.
: > "$GH_BODY_FAIL"
out=$(run 1); rc=$?
check "gh failing on the body is reported" 'ERROR: gh pr view failed'
[ "$rc" = 2 ] && echo "ok   gh body failure exit 2" || { echo "FAIL gh body failure exit $rc"; fails=1; }
rm -f "$GH_BODY_FAIL"

# The temporary worktree is gone after every run.
[ "$(g worktree list | wc -l | tr -d ' ')" = 1 ] && echo "ok   worktree removed" || { echo "FAIL worktree left: $(g worktree list)"; fails=1; }
exit "$fails"
