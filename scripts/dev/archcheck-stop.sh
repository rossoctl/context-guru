#!/usr/bin/env bash
# Claude Code Stop hook: run the architecture checks (internal/archcheck) on the Go packages that
# changed, and hold the turn when a block-mode check finds something.
#
# Contract (https://code.claude.com/docs/en/hooks): the hook gets JSON on stdin. Exit 0 lets the
# turn end. Exit 2 holds the turn, and stderr goes to the agent as the reason. When
# "stop_hook_active" is true, a Stop hook already held this turn once, so exit 0 (no loop).
#
# Changed = Go files that differ from origin/main, plus staged, unstaged and untracked files.
# Go missing, no module, or a failed build of the checker: exit 0 with a note. The hook never
# blocks for a reason other than a finding.
#
# Opt-out: benchmark and capture runs set CG_ARCHCHECK_OFF=1. The hook then exits 0 at once.
set -u

[ "${CG_ARCHCHECK_OFF:-}" = "1" ] && exit 0

input=$(cat 2>/dev/null || true)

# Already continuing because of a Stop hook: do not hold again.
if printf '%s' "$input" | grep -Eq '"stop_hook_active"[[:space:]]*:[[:space:]]*true'; then
  exit 0
fi

if ! command -v go >/dev/null 2>&1; then
  echo "archcheck: go is not on PATH, check skipped" >&2
  exit 0
fi

# Work in the session's directory (a worktree has its own), else the project directory.
dir=$(printf '%s' "$input" | sed -n 's/.*"cwd"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
[ -d "${dir:-}" ] || dir=${CLAUDE_PROJECT_DIR:-.}
root=$(git -C "$dir" rev-parse --show-toplevel 2>/dev/null) || exit 0
cd "$root" || exit 0
[ -f internal/archcheck/cmd/archcheck/main.go ] || exit 0

# Changed Go files.
files=$(
  {
    git -c core.quotepath=off diff --name-only --diff-filter=d origin/main...HEAD 2>/dev/null
    git -c core.quotepath=off diff --name-only --diff-filter=d HEAD 2>/dev/null
    git -c core.quotepath=off ls-files --others --exclude-standard 2>/dev/null
  } | grep '\.go$' | sort -u
)
[ -n "$files" ] || exit 0

# Their directories, as package patterns, only where the directory still exists.
pkgs=()
while IFS= read -r d; do
  [ -d "$d" ] && pkgs+=("./$d")
done < <(
  while IFS= read -r f; do
    case "$f" in */*) printf '%s\n' "${f%/*}" ;; *) printf '.\n' ;; esac
  done <<<"$files" | sort -u | grep -v -e '^testdata$' -e '/testdata'
)
[ "${#pkgs[@]}" -gt 0 ] || exit 0

bin="$root/bin/archcheck"
if ! CGO_ENABLED=0 go build -o "$bin" ./internal/archcheck/cmd/archcheck 2>/dev/null; then
  echo "archcheck: the checker did not build, check skipped" >&2
  exit 0
fi

out=$(go vet -vettool="$bin" "${pkgs[@]}" 2>&1)
rc=$?
[ "$rc" -eq 0 ] && exit 0

# Only a finding of a check holds the turn. A compile error or a vet failure of another kind does not.
findings=$(printf '%s\n' "$out" | grep '\[arch:' || true)
[ -n "$findings" ] || exit 0

{
  echo "archcheck found architecture problems in the Go files you changed. Fix them, then stop again."
  echo "To keep a deliberate case, add //arch:ok <check> <reason> on the line above. See CONTRIBUTING.md, Architecture checks."
  printf '%s\n' "$findings"
} >&2
exit 2
