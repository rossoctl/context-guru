#!/usr/bin/env bash
# check-ready_test.sh: tests for the data-dependence and PR-body steps of check-ready.sh. A stub gh serves a PR
# that changes component code. No network. It needs jq.
# Case: the line is FIRST and the comments are 200 KB. grep -q stops early, and a pipe into it
# fails under pipefail (#1635).
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
script=$here/check-ready.sh
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
fails=0

cat > "$d/gh" <<'STUB'
#!/usr/bin/env bash
dir=$(dirname "$0")
case "$1 $2" in
  "pr view") jq -n --rawfile b "$dir/body" '{state:"OPEN",isDraft:false,mergeable:"MERGEABLE",headRefOid:"abc123",title:"t",body:$b}' ;;
  "api --paginate")
    case "$3" in
      */reviews) ;;
      */check-runs) ;;
      */comments) cat "$dir/comments" ;;
      */files) echo components/x/x.go ;;
      */commits) ;;
    esac ;;
  *) ;;
esac
STUB
chmod +x "$d/gh"
export PATH="$d:$PATH"

# run <name> <want line present: yes|no>
run() {
  out=$("$script" 1 2>&1)
  if grep -q 'data dependence: the PR says it changes no feature' <<<"$out"; then got=yes; else got=no; fi
  if [ "$got" = "$2" ]; then echo "ok   $1"; else echo "FAIL $1 (line found: $got, want $2)"; fails=1; fi
}

# 200 KB of comment text, bigger than a pipe buffer
big() { head -c 200000 /dev/zero | tr '\0' 'x'; echo; }

printf 'Data dependence: no feature change\n' > "$d/body"
big > "$d/comments"
run "line first in the body, 200 KB of comments" yes

printf 'Summary\n' > "$d/body"
{ echo 'Data dependence: no feature change'; big; } > "$d/comments"
run "line first in the comments, 200 KB after it" yes

printf 'Summary\n' > "$d/body"
big > "$d/comments"
run "no line, 200 KB of comments" no

# Close keyword in a negation in the body (pr-hygiene.sh --body-only).
printf 'Does not close #5\nData dependence: no feature change\n' > "$d/body"; : > "$d/comments"
out=$("$script" 1 2>&1)
if grep -q 'NOT READY: .*close keyword in a negation' <<<"$out"; then echo "ok   negated close keyword blocks"; else echo "FAIL negated close keyword blocks"; fails=1; fi
printf 'Refs #5\nData dependence: no feature change\n' > "$d/body"
out=$("$script" 1 2>&1)
if grep -q 'NOT READY: .*close keyword' <<<"$out"; then echo "FAIL Refs #5 flagged"; fails=1; else echo "ok   Refs #5 passes"; fi

exit "$fails"
