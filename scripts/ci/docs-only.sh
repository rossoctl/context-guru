#!/usr/bin/env bash
# docs-only.sh: read changed file names on stdin (one per line), print "docs_only=true" when EVERY name
# matches the docs-only path list, else "docs_only=false". The CI job `changes` calls it for a PR.
#
# The list is the `paths-ignore` of the `push` trigger in the workflow file. That is the one source: the
# `push` trigger uses it as GitHub reads it, and this script reads the same lines. The `pull_request`
# trigger has no `paths-ignore`, because a PR must always get a `lint-build` check.
#
# Glob rules follow GitHub's filter pattern syntax: `*` is any text without `/`, `**` is any text
# (`**/` also matches no directory at all). A pattern with `?`, `[`, `+` or `!` is not supported: the
# script exits 2, and the CI job then does the full work.
#
# An empty list of names is "false": a PR with no diff runs everything.
#
# WORKFLOW: the workflow file (default: .github/workflows/ci.yaml). Needs yq (mikefarah, on the GitHub
# runner) and python3.
set -euo pipefail
exit 2 # throwaway: break the changes job
workflow=${WORKFLOW:-.github/workflows/ci.yaml}

patterns=$(yq '.on.push.paths-ignore[]' "$workflow")
if [ -z "$patterns" ]; then
  echo "docs-only.sh: no paths-ignore list under on.push in $workflow" >&2
  exit 2
fi

PATTERNS=$patterns python3 -I -c '
import os, re, sys

def to_regex(glob):
    if re.search(r"[?\[+!]", glob):
        print("docs-only.sh: unsupported pattern: " + glob, file=sys.stderr)
        sys.exit(2)
    out, i = "", 0
    while i < len(glob):
        if glob.startswith("**/", i):
            out += "(?:.*/)?"; i += 3
        elif glob.startswith("**", i):
            out += ".*"; i += 2
        elif glob[i] == "*":
            out += "[^/]*"; i += 1
        else:
            out += re.escape(glob[i]); i += 1
    return re.compile(out + r"\Z")

rules = [to_regex(p) for p in os.environ["PATTERNS"].splitlines() if p]
names = [n for n in sys.stdin.read().splitlines() if n]
docs_only = bool(names) and all(any(r.match(n) for r in rules) for n in names)
print("docs_only=" + ("true" if docs_only else "false"))
'
