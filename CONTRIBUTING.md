# Contributing

Thanks for your interest in `lab-context-engineering`, a component of the
[Rossoctl](https://github.com/rossoctl/rossoctl) platform.

## Developer Certificate of Origin (DCO)

All commits must be signed off under the [DCO](https://developercertificate.org/):

```sh
git commit -s -m "feat: ..."
```

This adds a `Signed-off-by:` trailer certifying you wrote or have the right to submit the
patch. PRs with unsigned commits will not be merged.

When a commit was assisted by an AI agent, attribute it with an `Assisted-By:` trailer —
do **not** use `Co-Authored-By` and do not add "Generated with" lines.

## Development

```sh
make fmt      # format + go mod tidy
make lint     # go vet + gofmt check
make test     # go test -race ./...
make build    # build ./bin/lab-cx
```

- Go 1.25+.
- Keep packages small and single-purpose; the engine core must stay transport-agnostic.
- Every reduction must be reversible and fail-open. Add tests for both the happy path and
  the fault-injection (fail-open) path.

## Waiting in tests

A test must not wait for a fixed time. A fixed wait fails on a slow CI runner.

- Wait for a condition: `testutil.WaitFor(t, what, cond)` or `testutil.WaitForState`.
- Wait for a request to a fake upstream: `testutil.NewUpstream(...).WaitForCall(...)`.
- Do not use `time.Sleep`, a loop with a `time.Now().Add(...)` deadline, or a `select` on `time.After(...)` as a test timeout.
- A real case (an injected fake delay, or a sleep that is the thing under test) takes a line comment, on the line or the line above: `//timing:ok <reason>`. The reason must not be empty.

The test `internal/timingguard` fails when a test file gains one of these patterns. It also fails when a count falls below its baseline, so the baseline only shrinks. Regenerate the baseline with:

    go test ./internal/timingguard -run TestTestTiming -update

## Architecture checks

`internal/archcheck` holds Go analyzers that check the architecture rules of `CLAUDE.md`. Each
check is a file in `internal/archcheck/checks/`. Its doc comment says what it finds and its id for
the marker.

A check can read an index file in `checks/`. `make archcheck-update` rewrites it, and the check fails
when it is stale. The vet run catches a stale index too, not only a test.
One case only the Go test catches (`go test ./internal/archcheck/...`, which `lint-build` runs): a
constant that left the library stays in the index until the next update.

Run it:

- `make archcheck` runs it. `make lint` runs it too, so CI runs it in the `lint-build` job.
- `make archcheck-report` prints every finding of the report-mode checks over the whole tree. It
  ignores the baselines and the vet cache, and it never fails on a finding.
- The pre-commit hook `archcheck` runs it.
- In a Claude Code session in this repo, a Stop hook (`scripts/dev/archcheck-stop.sh`) runs it on
  the changed Go packages. A finding holds the turn one time. Benchmark and capture runs set
  `CG_ARCHCHECK_OFF=1`, and the hook then does nothing.

Each check has:

- **A mode.** `Report` prints findings and never fails. `Block` fails on a finding above the baseline.
- **A baseline**, `internal/archcheck/baseline/<id>.txt`: the count of known findings per file. A
  count above the baseline fails. A count below it also fails, until you lower the baseline. So the
  baseline only shrinks. Never raise it by hand to pass a PR. A raise needs a human approval.
- **An exception marker.** For a deliberate case, put this comment on the same line or the line
  above (in a doc comment block, anywhere in the block):

  ```go
  //arch:ok <check-id> <reason>
  ```

  The id must name a check. The reason must not be empty. A wrong id or an empty reason is a
  finding itself, and it exempts nothing.

Lower or regenerate a baseline after you fix findings: `make archcheck-update`. Read the diff of the
baseline files. Every number must go down or stay.

Add a check: add **one file** in `internal/archcheck/checks/` that calls `archcheck.Register` in
`init` (see `h5.go`), and tests (see `h5_test.go` and `testdata/`). A check with no baseline file
has an empty baseline. Create `internal/archcheck/baseline/<id>.txt` with `make archcheck-update`. Start a new check
in `Report` mode, and move it to `Block` when its baseline is in place. No shared file needs an edit.

## Pull requests

Use conventional-commit titles (`feat:`, `fix:`, `docs:`, `refactor:`, `test:`, `chore:`).
Keep PRs focused. CI (lint, test, build, Trivy) must be green.

How a PR is reviewed and merged into a release, and how a release is cut, is in
[RELEASING.md](RELEASING.md).

## Reporting security issues

See [SECURITY.md](SECURITY.md). Do not open public issues for vulnerabilities.

<!-- throwaway CI test -->
