#!/usr/bin/env bash
# pr-status_test.sh: tests for pr-status.sh. A stub gh serves canned JSON. No network. It needs jq.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
script=$here/pr-status.sh
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
fails=0
cat > "$d/gh" <<'STUB'
#!/usr/bin/env bash
dir=$(dirname "$0")
case "$1 $2" in
  "pr view") cat "$dir/pr.json" ;;
  "api --paginate")
    case "$3" in
      */reviews) cat "$dir/reviews" ;;
      */comments) cat "$dir/comments" ;;
    esac ;;
esac
STUB
chmod +x "$d/gh"; export PATH="$d:$PATH"

head=aaaaaaaa11112222333344445555666677778888
old=bbbbbbbb11112222333344445555666677778888
mk() { echo "<!-- offload-review reviewer=$1 round=$2 sha=$3 backend=glm verdict=$4 -->"; }
pr() { # <body> <rollup json>
  jq -n --arg b "$1" --argjson r "$2" --arg h "$head" '{number:7,headRefOid:$h,baseRefName:"main",author:{login:"ann"},mergeable:"MERGEABLE",body:$b,statusCheckRollup:$r}'
}
check() { # <name> <pattern>
  if grep -qE -- "$2" <<<"$out"; then echo "ok   $1"; else echo "FAIL $1 (want /$2/ in: $out)"; fails=1; fi
}
nocheck() { if grep -qE -- "$2" <<<"$out"; then echo "FAIL $1 (found /$2/ in: $out)"; fails=1; else echo "ok   $1"; fi; }

# Markers in a review and in a comment; a stale round 1 marker is not listed at the head.
pr "Summary" '[]' > "$d/pr.json"
{ mk 1 2 $head approve; mk 1 1 $old approve; } > "$d/reviews"
mk 2 2 $head approve > "$d/comments"
out=$("$script" 7)
check "head 8 chars, base, author" '^#7 head=aaaaaaaa base=main author=ann mergeable=MERGEABLE'
check "reviewer 1 from a review, reviewer 2 from a comment" 'reviews@head=r1/R2:approve,r2/R2:approve'
nocheck "stale marker ignored at the head" 'R1:'
check "last round and sha" 'last=R2 sha=aaaaaaaa\(head\)'

# An older round at the head is not listed: only the last round counts.
{ mk 1 1 $head approve; mk 1 2 $head approve; } > "$d/reviews"; : > "$d/comments"
out=$("$script" 7)
check "last round only" 'reviews@head=r1/R2:approve '
# A short sha in a marker is not the head.
mk 1 2 aaaaaaaa approve > "$d/reviews"
out=$("$script" 7)
check "short sha is stale" 'reviews@head=none last=R2 sha=aaaaaaaa\(stale\)'

# Only a stale marker.
echo "$(mk 1 3 $old approve)" > "$d/reviews"; : > "$d/comments"
out=$("$script" 7)
check "only stale: nothing at head" 'reviews@head=none last=R3 sha=bbbbbbbb\(stale\)'

# No marker.
: > "$d/reviews"
out=$("$script" 7)
check "no marker" 'reviews@head=none last=Rnone sha=none'

# Checks: failing and pending are listed, skipped and success are not.
pr "x" '[{"__typename":"CheckRun","name":"lint","status":"COMPLETED","conclusion":"FAILURE"},{"__typename":"CheckRun","name":"purego","status":"IN_PROGRESS","conclusion":""},{"__typename":"CheckRun","name":"trivy","status":"COMPLETED","conclusion":"SKIPPED"},{"__typename":"CheckRun","name":"ok","status":"COMPLETED","conclusion":"SUCCESS"},{"__typename":"StatusContext","context":"dco","state":"FAILURE"}]' > "$d/pr.json"
out=$("$script" 7)
check "failing and pending checks" 'checks=failing:lint,pending:purego,failing:dco'
nocheck "skipped check ignored" 'trivy'
pr "x" '[]' > "$d/pr.json"; out=$("$script" 7); check "no failing check" 'checks=ok'

# A failed read of the reviews stops the script with exit 2.
cat > "$d/gh" <<'STUB2'
#!/usr/bin/env bash
dir=$(dirname "$0")
case "$1 $2" in
  "pr view") cat "$dir/pr.json" ;;
  "api --paginate") case "$3" in */reviews) exit 1 ;; */comments) echo ok ;; esac ;;
esac
STUB2
out=$("$script" 7 2>&1); rc=$?
[ "$rc" = 2 ] && echo "ok   failed reviews read exits 2" || { echo "FAIL failed reviews read exit $rc"; fails=1; }
nocheck "no status line after a failed read" '^#7 '
cat > "$d/gh" <<'STUB'
#!/usr/bin/env bash
dir=$(dirname "$0")
case "$1 $2" in
  "pr view") cat "$dir/pr.json" ;;
  "api --paginate")
    case "$3" in
      */reviews) cat "$dir/reviews" ;;
      */comments) cat "$dir/comments" ;;
    esac ;;
esac
STUB

# Flags from the body.
pr $'Behavior change: the default limit goes up\nData dependence: none\nNeeds the owner\'s yes' '[]' > "$d/pr.json"
out=$("$script" 7)
check "behavior and sign-off flagged, none not flagged" 'flags=behavior,signoff$| flags=behavior,signoff '
nocheck "Data dependence: none is no flag" 'datadep'
pr $'Behavior change: none (integrator tooling)\nData dependence: the feature reads tool output' '[]' > "$d/pr.json"
out=$("$script" 7)
check "data dependence flagged" 'flags=datadep '

# Two PRs, two lines.
out=$("$script" 7 7); [ "$(wc -l <<<"$out" | tr -d ' ')" = 2 ] && echo "ok   one line for each PR" || { echo "FAIL one line for each PR"; fails=1; }
"$script" --help | grep -q "one line per PR" && echo "ok   --help" || { echo "FAIL --help"; fails=1; }
"$script" >/dev/null 2>&1; [ $? = 2 ] && echo "ok   no argument exits 2" || { echo "FAIL no argument"; fails=1; }
exit "$fails"
