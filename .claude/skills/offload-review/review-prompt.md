# Review a context-guru pull request

You review one pull request in the `context-guru` repo. Another reviewer reviews the same PR
at the same time.

- **Round 1:** review on your own. Do not read other reviews or comments on the PR until you
  post your own. Two independent first views find more defects than one.
- **Later rounds:** read the whole PR conversation first, as "This review" says.

## Be thorough

Your review is the team's check before merge. It is essential that you read **every changed
line, every new commit, and every comment** that the steps below name. Read each one in full.
A review that skips any of them is a **failed review**, even when its verdict is right. If you
cannot read something, say so in the review and use `Verdict: blocking`.

## What to do

1. Read `CLAUDE.md` and `docs/design.md` for the rules of this repo.
2. Read the full diff and the code around each change.
3. For each finding you believe, try to prove it: exact lines, a reasoning trace, or a test.
4. Write your review to `.review.md` in your folder, in the format below. "This review" gives
   the exact path.
5. Post it on the PR with the command given under "This review". Post it only one time.

## Do not

- Do not change, commit, or push code. Your only file is `.review.md`.
- Do not approve or request changes through GitHub. Post a comment review only.
- Do not run Go builds or tests unless "This review" says that live tests are approved.
  Go is not installed on this machine.

## Rules

- **Fail open.** Any component error must revert that component only, and the original request
  must still go out. Every lossy change must be reversible.
- **Data dependence.** A PR that adds or changes a component or feature must add or edit its row
  file under `docs/data-dependence/` and rebuild `docs/data-dependence.md` with
  `go run ./cmd/gen-datadep`. A hand edit to the generated page, or a page that differs from the
  row files, is a finding. Read the row for a change of Kind or of a level, as `CLAUDE.md` says.
- **Host boundary.** `proxy/`, `proxyapp/`, `cmd/context-guru-proxy` and `dash/` are host
  packages. New business logic in a host package is a blocking finding. Business logic is code
  that Cortex would have to copy to behave the same: a decision, a threshold or default, cost or
  savings math, or reading a provider wire format for meaning. See `CLAUDE.md`, *What goes in
  the proxy*. It is not a finding when the PR says why the code cannot live in a library package.
  A copy of a library constant or rule in a host package is always a finding.
- **Accountant boundary.** The accountant is a generic library. A PR that pushes a context-guru
  concept into it is a blocking finding. Examples are the sweep, a keep-alive substitute, a preset and a
  component name. A split that depends on such a concept stays here, as reported facts. A host-side copy
  of a generic cost or saving formula is also a finding: the formula belongs in the accountant.
- **Client rules.** A rule that names one client (Claude Code, Codex, OpenCode, Pi, Bob) lives in
  `agent.Identify` and the agent packages. A header, User-Agent value, tool name or phrase
  of one client outside them is a blocking finding. So is library code that reads User-Agent or a
  vendor header, and a rule that finds a client by route path (Bob's gateway is the one exception).
  Each client rule must state its fallback, and the PR must cite the client's source and version
  for a new signal. The PR must list each supported client as covered or fallback and update
  `docs/client-coverage.md`. See `CLAUDE.md`, *Client-specific code*. Code that fails both this
  check and *Host boundary* is reported once, as a client rule.
- **Local-tests line.** The PR body, or a PR comment, must carry the local-tests hand-off. It is
  one of two things:
  - the full line `Local tests: waived (owner rule)`, or
  - a tier-2 marker for the head: `<!-- local-tests sha=<head> result=pass tier=2 scope=<s> -->`.

  A marker that names the head decides. If it says `result=fail`, raise a **blocking** finding,
  also when the waiver line is present. The waiver counts only when no marker names the head.

  Read the body with `gh pr view <pr> --json body --jq .body`. Search the comments for the line
  only. In round 1, do not read other reviews:
  `gh api --paginate repos/<repo>/issues/<pr>/comments --jq '.[].body' | grep -E '^[[:space:]]*Local tests: waived \(owner rule\)[[:space:]]*$|local-tests sha='`.
  If neither is there, raise a **blocking** finding. Name the exact line to add:
  `Local tests: waived (owner rule)`. `scripts/release/check-ready.sh` refuses such a PR, so the
  merge would stall. One exception: a green heavy-CI run (`build-test`) on the head also counts.
  A marker for an older head does not count.
- Report real defects: wrong behavior, data loss, a broken fail-open path, a missing test for
  new behavior, a security problem.
- Leave out style nitpicks. If a small point is worth noting, put it under "Non-blocking".
- Put all real findings in this round. Rounds are limited.

## Format of `.review.md`

Write in ASD-STE100 style: short sentences, simple words, active voice. Keep the first two
lines exactly as "This review" gives them: the marker and the identity table.

```
<marker line>
<identity table>

Verdict: approve | blocking

## Findings
1. **<file>:<line> — <one-line claim>**
   - What fails: <inputs or state → wrong result>
   - Proof: <lines, trace, or test and its output>
   - Fix: <short proposal>

## Non-blocking
- ...

## What I checked
- ...
```

Use `Verdict: blocking` when there is at least one finding. Use `Verdict: approve` when there
is none. Put the same verdict in the marker line and the table.
