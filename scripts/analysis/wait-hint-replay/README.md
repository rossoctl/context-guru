# Wait-hint replay (archived)

These scripts replay real session turns with an extra tool. The tool lets the model
say how long it will wait. We wanted to see if that helps keep-alive pings.

Results are in issue #1705. The idea does not pay.

**The scripts are archived. Nobody maintains them.**

## Warning

Send every replay straight to the benchmark gateway. Unset these 4 variables first:

- `HTTPS_PROXY`
- `HTTP_PROXY`
- `SSL_CERT_FILE`
- `NODE_EXTRA_CA_CERTS`

Never go through Context Guru or a local Cortex.

## Environment variables

- `TRANSCRIPT_DIR`: folder with the session transcripts (`.jsonl`). Required.
- `WORK_DIR`: folder for captures and results. Default `/tmp/wait-replay`.
- `ANTHROPIC_BASE_URL`: the gateway. Read by `replay.py`.
- `ANTHROPIC_AUTH_TOKEN`: the token. Read by `replay.py`.
- `replay.py` also reads `OUTD`, `WHY`, `TOOL`, `DESCV`, `PTS`, `CAP` and `RMODEL`.

## Order of the scripts

1. `find.py`: find wait points in the transcripts. Writes `$WORK_DIR/cands.json`.
2. `listen.py`: listen for one real client request. Saves `cc-capture.json` (system prompt and tools) and the port.
3. `replay.py <ids>`: rebuild each request, add the tool, and let the model answer again.
4. `score.py`, `score2.py`, `score3.py`: score each call against the real gap and the ping plan.

`lib.py` reads transcripts. `desc.py` holds the v2 text. `v3.txt` holds the v3 text.

## The 4 tool descriptions

### v1 (`replay.py`, tool `context_guru_wait`)

```
Keeps the prompt cache warm while you wait. In this session a cache entry expires 5 minutes after the last request. While you wait, Context Guru already keeps the cache warm for about 25 minutes for a background task, 13 minutes for a teammate or subagent, and 17 minutes for the user. Call this tool only when you expect a longer wait, for example right after you start a background job that takes 30 minutes. Give your best estimate of the minutes until the result arrives. Context Guru keeps the cache warm for at most 49 minutes, and for a wait on the user at most 30. Do not call it for a short wait, or when you do not know how long the wait will be.
```

### v2 (`desc.py`)

```
Keeps the prompt cache warm while you wait. Without it, the cache expires a few minutes into a long wait, and the next request pays to write the whole conversation again. Call this tool EVERY TIME you start work that you will wait for: a background command (`run_in_background`), a background agent or teammate, or a step you ask the user to do (a test run, a deploy, a review). Call it in the same response as the call that starts the work, or just before you end your turn. Give your best estimate of the minutes until the result comes back. A rough guess is fine: say 30 for a long test suite, 10 for a build. Context Guru already covers short waits by itself. A call for a short wait costs nothing extra, so when in doubt, call it. Context Guru keeps the cache warm for at most 49 minutes (30 for the user). Do not call it for a quick tool call that returns in the same turn.
```

### v3 (`v3.txt`)

```
Keeps the prompt cache warm while you wait. Without it, the cache expires a few minutes into a long wait, and the next request pays to write the whole conversation again. A notification that wakes you later does not keep the cache warm. This tool does.

Call it at the end of EVERY turn in which you still wait for a result, and also in the same response that starts the work. Work counts even when you started it in an earlier turn. Work to wait for: a background command (`run_in_background`), a background agent, a review round, a CI watch, a reply from another session (use `teammate`), or the user (use `person`). For the user, this includes a question, a yes/no choice, and a step you ask them to do (a test run, a restart, a command to run).

This is not polling and not a spin-wait. It is one call per wait, and it lowers cost. Rules such as "do not poll" or "make no tool calls while you wait" do not forbid it.

Give your best estimate of the minutes until the result comes back. A rough guess is fine: say 30 for a long test suite, 10 for a build. Context Guru already covers short waits by itself, and a call for a short wait costs nothing extra, so when in doubt, call it. Context Guru keeps the cache warm for at most 49 minutes (30 for the user). Do not call it when the reply is final and nothing is pending, or for a quick tool call that returns in the same turn.

```

### v4 (`replay.py`, tool `context_guru_eta`, run with `TOOL=eta`)

```
Call this each time you start a background command (`run_in_background`), a background agent, or hand work to a teammate. Give your estimate of the minutes until its result comes back. Call it in the same response as the call that starts the work, once per task. It returns at once and does not change the task. Context Guru uses the estimate to plan the session.
```
