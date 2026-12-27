#!/usr/bin/env bash
# pr-hygiene_test.sh: tests for pr-hygiene.sh. It builds a temp git repo with a "main" branch and a
# feature branch for each case. It needs git. No network.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
script=$here/pr-hygiene.sh
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
fails=0
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@t GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@t

repo=$d/repo
git init -q -b main "$repo"
git -C "$repo" config core.hooksPath /dev/null
cd "$repo" || exit 1
printf 'module m\n\nrequire (\n\tgo.starlark.net v0.0.0-20200101000000-abcdef123456\n\texample.com/x v1.0.0\n)\n' > go.mod
printf '* text=auto\n' > .gitattributes
git add -A && git commit -qs -m base

# case <name> <want rc> <want text or ""> <body file or ""> : the caller has set up the branch's commits.
check() {
  local name=$1 want=$2 text=${3:-} args=(main)
  [ -n "${4:-}" ] && args+=(--body-file "$4")
  out=$("$script" "${args[@]}" 2>&1); rc=$?
  if [ "$rc" = "$want" ] && { [ -z "$text" ] || grep -qF -- "$text" <<<"$out"; }; then
    echo "ok   $name"
  else
    echo "FAIL $name (rc=$rc, want $want, text '$text')"; echo "$out" | sed 's/^/     /'; fails=1
  fi
}
# branch <name>: new branch from main
branch() { git checkout -q main; git checkout -q -B "$1" main; }
commit() { git add -A; git commit -q "$@"; }

branch clean; echo hi > a.txt; commit -s -m "feat: a"
check "clean branch" 0 "pr-hygiene: ok"

# 1. go.mod
branch pseudo; printf 'module m\n\nrequire (\n\tgo.starlark.net v0.0.0-20200101000000-abcdef123456\n\texample.com/x v0.0.0-20240101120000-0123456789ab\n)\n' > go.mod; commit -s -m x
check "pseudo-version v0.0.0 on a changed line" 1 "go.mod pseudo-version"
branch pseudo2; printf 'module m\nrequire example.com/y v1.2.4-0.20240101120000-0123456789ab\n' >> go.mod; commit -s -m x
check "pseudo-version vX.Y.Z-0." 1 "example.com/y"
branch pseudo3; printf 'module m\nrequire example.com/z v1.3.0-pre.0.20240101120000-0123456789ab\n' >> go.mod; commit -s -m x
check "pseudo-version vX.Y.Z-pre.0." 1 "example.com/z"
branch pseudosub; mkdir -p sub; printf 'require example.com/s v0.0.0-20240101120000-0123456789ab\n' > sub/go.mod; commit -s -m x
check "pseudo-version in a go.mod in a subfolder" 1 "sub/go.mod"
branch replace; printf 'replace example.com/a => example.com/b v0.0.0-20240101120000-0123456789ab\n' >> go.mod; commit -s -m x
check "replace to a pseudo-version checks the target" 1 "example.com/b"
branch replaceok; printf 'replace example.com/a v1.0.0 => go.starlark.net v0.0.0-20240101120000-0123456789ab\n' >> go.mod; commit -s -m x
check "replace to an allowed module" 0
branch retract; printf 'retract v0.0.0-20240101120000-0123456789ab\nretract (\n\tv0.0.0-20240101120000-0123456789ac // bad\n)\n' >> go.mod; commit -s -m x
check "retract lines are skipped" 0
branch allowed; printf 'module m\n\nrequire (\n\tgo.starlark.net v0.0.0-20210101000000-fedcba987654\n\tgoogle.golang.org/genproto/googleapis/rpc v0.0.0-20240101120000-0123456789ab\n\texample.com/x v1.0.0\n)\n' > go.mod; commit -s -m x
check "pseudo-version on an allowed module" 0
branch tagged; printf 'module m\n\nrequire (\n\tgo.starlark.net v0.0.0-20200101000000-abcdef123456\n\texample.com/x v1.1.0\n)\n' > go.mod; commit -s -m x
check "tagged version" 0
# A pseudo-version that comes only with a merge of main does not count.
branch viamain; echo f > feature.txt; commit -s -m feature
git checkout -q main; printf 'module m\n\nrequire (\n\tgo.starlark.net v0.0.0-20200101000000-abcdef123456\n\texample.com/x v1.0.0\n\texample.com/p v0.0.0-20240101120000-0123456789ab\n)\n' > go.mod; commit -s -m "main change"
git checkout -q viamain; git merge -q --no-edit main
check "pseudo-version only from a merge of main" 0
git checkout -q main; git reset -q --hard HEAD~1

# 2. binaries and LFS
branch bin; printf '\0\1\2\0' > blob.bin; commit -s -m x
check "binary file" 1 "blob.bin"
branch bindel; git checkout -q main; printf '\0\1\2\0' > old.bin; commit -s -m "main bin"
git checkout -q -B bindel main; git rm -q old.bin; commit -s -m x
check "deleting a binary" 0
git checkout -q main; git reset -q --hard HEAD~1
branch lfsattr; printf '*.dat filter=lfs diff=lfs merge=lfs -text\n' >> .gitattributes; commit -s -m x
check "filter=lfs in .gitattributes" 1 "LFS path"
branch lfsptr; printf 'version https://git-lfs.github.com/spec/v1\noid sha256:aa\nsize 5\n' > v.mp4; commit -s -m x
check "LFS pointer file" 1 "v.mp4"
branch text; printf 'plain text\n' > t.txt; commit -s -m x
check "text file with no LFS" 0

# 3. trailers
branch nosign; echo n > n.txt; git add -A; git commit -q -m "no sign"
check "commit without Signed-off-by" 1 "no Signed-off-by"
branch coauth; echo c > c.txt; printf 'x\n\nCo-Authored-By: Bot <b@b>\n' > "$d/m"; git add -A; git commit -q -s -F "$d/m"
check "Co-Authored-By" 1 "Co-Authored-By"
branch coauth2; echo c2 > c2.txt; printf 'x\n\n  co-authored-by: Bot <b@b>\n' > "$d/m"; git add -A; git commit -q -s -F "$d/m"
check "indented, lower-case co-authored-by" 1 "Co-Authored-By"
branch gen; echo g > g.txt; printf 'x\n\nGenerated with a tool\n' > "$d/m"; git add -A; git commit -q -s -F "$d/m"
check "Generated with" 1 "Generated with"
branch gen2; echo g2 > g2.txt; printf 'x\n\n\xf0\x9f\xa4\x96 Generated with [Claude Code](u)\n' > "$d/m"; git add -A; git commit -q -s -F "$d/m"
check "Generated with after an emoji" 1 "Generated with"
branch gen3; echo g3 > g3.txt; printf 'x\n\nRule: no "Generated with" lines\n' > "$d/m"; git add -A; git commit -q -s -F "$d/m"
check "Generated with inside a sentence is fine" 0
branch assisted; echo a2 > a2.txt; printf 'x\n\nAssisted-By: Bot <b@b>\n' > "$d/m"; git add -A; git commit -q -s -F "$d/m"
check "Assisted-By is fine" 0

# 4. PR body
branch body; echo b > b.txt; commit -s -m x
t() { printf '%s\n' "$2" > "$d/body"; check "body: $1" "$3" "${4:-}" "$d/body"; }
t "Refs #5" "Refs #5" 0
t "Closes #5 (no negation)" "Closes #5" 0
t "Does not close #N" "Does not close #1665." 1 "close keyword"
t "doesn't fix #N" "This doesn't fix #12" 1
t "typographic apostrophe" "It doesn’t fix #12" 1
t "not resolve owner/repo#N" "Will not resolve rossoctl/context-guru#7" 1
t "does not fully close URL" "Does not fully close https://github.com/rossoctl/context-guru/issues/9" 1
t "not a fix, then Refs" "Not a fix. Refs #4" 0
t "negation far from the keyword" "We did not change the docs. Fixes #3" 0

# 5. baseline raises. Main gets two baseline files first; the cases branch from that commit.
bdir=internal/archcheck/baseline
git checkout -q main; mkdir -p "$bdir"
printf '# header\nproxy/proxy.go 1\ndash/a.go 3\n' > "$bdir/h7.txt"; printf 'x.go 2\n' > "$bdir/h1.txt"
commit -s -m "main baselines"
rb() { printf '%s\n' "$1" > "$d/body"; }   # rb <body text>: write the PR body
setb() { printf '# header\n%s' "$2" > "$bdir/$1.txt"; }   # setb <id> <lines>: rewrite a baseline
raised() { branch "$1"; setb h7 "$2"; commit -s -m "x"; }
raised raise1 $'proxy/proxy.go 2\ndash/a.go 3\n'
check "raise, no body given" 1 "pass --body-file"
rb "no line here"
check "raise, body has no line" 1 "h7 proxy/proxy.go 1 -> 2" "$d/body"
check "raise names the expected format" 1 'Baseline raise: h7 proxy/proxy.go: <reason>' "$d/body"
rb "Baseline raise: h7 proxy/proxy.go: the new step is a pair, not a sequence"
check "raise, body has the line" 0 "pr-hygiene: ok" "$d/body"
rb "- Baseline raise: h7 proxy/proxy.go: a list marker is fine"
check "raise, line behind a list marker" 0 "pr-hygiene: ok" "$d/body"
rb "1. Baseline raise: h7 proxy/proxy.go: a numbered list"
check "raise, line behind a numbered marker" 0 "pr-hygiene: ok" "$d/body"
rb "12) Baseline raise: h7 proxy/proxy.go: not a form we accept"
check "raise, line behind a 12) marker is not accepted" 1 "h7 proxy/proxy.go 1 -> 2" "$d/body"
rb "**Baseline raise: h7 proxy/proxy.go: the whole line is bold**"
check "raise, bold line" 0 "pr-hygiene: ok" "$d/body"
rb "- **Baseline raise: h7 proxy/proxy.go: bold in a list**  "
check "raise, bold line in a list" 0 "pr-hygiene: ok" "$d/body"
rb "**Baseline raise: h7 proxy/proxy.go:**"
check "raise, bold line with an empty reason" 1 "h7 proxy/proxy.go 1 -> 2" "$d/body"
rb "no line"
check "the error names the accepted forms" 1 "a bullet, a number" "$d/body"
rb $'text\r\nBaseline raise: h7 proxy/proxy.go: a CRLF body\r\n'
check "raise, CRLF body" 0 "pr-hygiene: ok" "$d/body"
rb "Baseline raise: h7 proxy/proxy.go:"
check "raise, empty reason" 1 "h7 proxy/proxy.go 1 -> 2" "$d/body"
rb "Baseline raise: h7 proxy/proxy.go:   "
check "raise, blank reason" 1 "h7 proxy/proxy.go 1 -> 2" "$d/body"
rb "Baseline raise: h7 dash/a.go: wrong file"
check "raise, line names another file" 1 "h7 proxy/proxy.go 1 -> 2" "$d/body"
rb "Baseline raise: h1 proxy/proxy.go: wrong id"
check "raise, line names another id" 1 "h7 proxy/proxy.go 1 -> 2" "$d/body"
rb "Baseline raise: h7 proxy/proxy.go.bak: a longer file name"
check "raise, line names a longer path" 1 "h7 proxy/proxy.go 1 -> 2" "$d/body"
raised raise2 $'proxy/proxy.go 1\ndash/a.go 3\nproxy/modes.go 1\n'
rb "Baseline raise: h7 proxy/modes.go: new file"
check "new line, body has the line" 0 "pr-hygiene: ok" "$d/body"
rb "no line"
check "new line, no body line" 1 "h7 proxy/modes.go 0 -> 1" "$d/body"
branch raise3; setb h7 $'proxy/proxy.go 2\ndash/a.go 4\n'; printf '# header\nx.go 2\ny.go 1\n' > "$bdir/h1.txt"; commit -s -m x
rb "Baseline raise: h7 proxy/proxy.go: r1"
check "two raises in one id, one explained" 1 "h7 dash/a.go 3 -> 4" "$d/body"
check "a raise in a second file is found" 1 "h1 y.go 0 -> 1" "$d/body"
branch raise4; printf '# header\nz.go 1\n' > "$bdir/h9.txt"; commit -s -m x
rb "no line"
check "a new baseline file is a raise" 1 "h9 z.go 0 -> 1" "$d/body"
raised lower $'proxy/proxy.go 1\ndash/a.go 1\n'
rb "no line"
check "lowered line needs no body line" 0 "pr-hygiene: ok" "$d/body"
check "lowered line, no body given" 0 "pr-hygiene: ok"
raised removed $'proxy/proxy.go 1\n'
check "removed line needs no body line" 0 "pr-hygiene: ok"
branch same; setb h7 $'proxy/proxy.go 1\ndash/a.go 3\n'; echo s > s.txt; commit -s -m x
check "equal baseline needs no body line" 0 "pr-hygiene: ok"
branch deleted; git rm -q "$bdir/h1.txt"; commit -s -m x
check "a deleted baseline file is fine" 0 "pr-hygiene: ok"
# A raise that only comes in with a merge of main does not count.
branch viamain2; echo f2 > feature2.txt; commit -s -m feature
git checkout -q main; setb h7 $'proxy/proxy.go 2\ndash/a.go 3\n'; commit -s -m "main raises"
git checkout -q viamain2; git merge -q --no-edit main
check "raise only from a merge of main" 0 "pr-hygiene: ok"
git checkout -q main; git reset -q --hard HEAD~1
git checkout -q main; git reset -q --hard HEAD~1   # drop the baselines commit

# Exit 2 on bad input.
for a in "" "--body-only" "main --body-file"; do
  "$script" $a >/dev/null 2>&1; rc=$?
  if [ "$rc" = 2 ]; then echo "ok   exit 2 on bad input: '$a'"; else echo "FAIL exit $rc on bad input: '$a'"; fails=1; fi
done

# The allowed-module list in the script and the one in CLAUDE.md agree (both ways).
cd "$here" || exit 1
claude=$(git rev-parse --show-toplevel)/CLAUDE.md
mine=$(sed -n "s/^allowed_modules='\(.*\)'$/\1/p" "$script" | tr ' ' '\n' | sed 's|^github\.com/||' | sort)
theirs=$(awk '/publishes no tags/ {on=1} on {print} /keeps a pseudo-version/ {exit}' "$claude" | grep -oE '`[^`]+`' | tr -d '`' | sort)
if [ -n "$mine" ] && [ "$mine" = "$theirs" ]; then echo "ok   allowed modules match CLAUDE.md"; else echo "FAIL allowed modules differ: script=[$mine] CLAUDE.md=[$theirs]"; fails=1; fi

# --body-only runs no git step.
printf "Does not close #1\n" > "$d/body"
out=$("$script" --body-only --body-file "$d/body" 2>&1); rc=$?
if [ "$rc" = 1 ] && grep -q "close keyword" <<<"$out"; then echo "ok   --body-only"; else echo "FAIL --body-only ($rc)"; fails=1; fi

exit "$fails"
