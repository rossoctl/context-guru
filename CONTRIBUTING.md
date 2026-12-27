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

The table lists every check. `make archcheck-docs` writes it from the check registry, and
`make archcheck-update` runs that too. Do not edit it by hand. The test
`go test ./internal/archcheck/...` fails when the table is stale.

<!-- archcheck-table:begin -->

| Id | Mode | What it finds | Check file | Baseline (files / hits) | Index file |
| --- | --- | --- | --- | --- | --- |
| `a2` | report | a cost formula or a price-like literal outside the accountant | `internal/archcheck/checks/a2.go` | 15 / 28 | none |
| `a3` | block | a token estimate by a fixed divisor, or a use of BilledDeltaFactor; use the accountant's live request ratio | `internal/archcheck/checks/a3.go` | 5 / 6 | none |
| `c1` | block | a string that one client sends (a header, tool name, marker or prompt phrase) is outside the agent packages | `internal/archcheck/checks/c1.go` | 12 / 27 | `internal/archcheck/checks/c1_signals.txt` |
| `c2` | block | library code reads User-Agent or a vendor header; take agent.Client from the host instead | `internal/archcheck/checks/c2.go` | 2 / 2 | none |
| `c3` | report | a client is chosen by the route path; find it with agent.Identify from headers | `internal/archcheck/checks/c3.go` | 0 / 0 | none |
| `h1` | block | a constant in a host package copies the value, or the name, of a library constant | `internal/archcheck/checks/h1.go` | 12 / 18 | `internal/archcheck/checks/h1_index.txt` |
| `h2` | report | a numeric literal in a host package looks like a calibrated threshold, default or bound | `internal/archcheck/checks/h2.go` | 31 / 82 | none |
| `h3` | report | host code reads a provider wire field (stop_reason, usage, cache_control, tool_use, ...) that a library package already parses | `internal/archcheck/checks/h3.go` | 7 / 18 | `internal/archcheck/checks/h3_fields.txt` |
| `h4` | report | a host package computes a cost, price, saving or rate; take the figure from the accountant | `internal/archcheck/checks/h4.go` | 12 / 49 | none |
| `h5` | block | a comment in a host package says the code mirrors, or is kept in sync with, other code | `internal/archcheck/checks/h5.go` | 11 / 12 | none |
| `h6` | report | a host package imports an internal/ package that no public library package uses | `internal/archcheck/checks/h6.go` | 0 / 0 | `internal/archcheck/checks/h6_index.txt` |
| `h6index` | block | the h6 index of internal packages is stale: run "make archcheck-update" | `internal/archcheck/checks/h6.go` | 0 / 0 | none |
| `h7` | report | a host function calls 3 or more library steps in a fixed order (each result feeds the next); move the sequence into a library function | `internal/archcheck/checks/h7.go` | 1 / 1 | none |
| `h8` | block | a library package imports a host package, directly or through another library package | `internal/archcheck/checks/h8.go` | 0 / 0 | none |
| `m1` | report | a component keeps customer content, but its data-dependence row says none or metadata (or the row says content and the code keeps none) | `internal/archcheck/checks/m1.go` | 0 / 0 | `internal/archcheck/checks/m1_rows.txt` |

<!-- archcheck-table:end -->

Some rules are not archcheck checks. Each one has its own guard:

- **R1**: `scripts/dev/pr-hygiene.sh`, run by the workflow `pr-hygiene.yaml`. It fails a PR that pins a pseudo-version in `go.mod`, adds a binary or LFS file, has a bad commit trailer, or raises an archcheck baseline line without a `Baseline raise:` line in the PR body.
- **A1**: the vocabulary guard in `rossoctl/accountant`. It keeps context-guru words out of the accountant.
- `internal/boundary`: a test. A core package must not create an HTTP client, send a request, or read an API key. It builds a `dispatch.Request` for the host.
- `internal/timingguard`: a test. It fails when a test file gains a fixed wait. See "Waiting in tests".
- `agent/imports_test.go`: a test. The agent packages must not import a host package.
- `models/deps_test.go`: a test. The `models` package must not link the proxy.
- `proxyapp/depguard_test.go`: a test. The default build must not link the recorder's dependencies (gRPC, protobuf, OTLP).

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

`make archcheck-update` refuses a raise. A raise is a baseline line that goes up, or a new line. It writes nothing and prints each raised line as `<id> <file> <old> -> <new>`.
To allow a deliberate raise, run `ALLOW_BASELINE_RAISE=1 make archcheck-update`. Then put one line in the PR body for each raised line: `Baseline raise: <id> <file>: <reason>`.
PR hygiene (`scripts/dev/pr-hygiene.sh`) fails a PR that raises a baseline line with no such line, or with an empty reason.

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
