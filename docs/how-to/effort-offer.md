# Change the effort level without a cache break

Changing the effort level of a session with `/effort` breaks the prompt cache. The API treats the
whole cached conversation as a miss. At a 300k-token context on Claude Opus 5.5, that rewrite costs
about $1.50.

The effort offer changes the level without that break. It is **experimental**. It runs only when you
turn on the [effort experiment](#the-effort-experiment). It needs no plugin, no skill and no hook.

## The effort experiment

Two switches decide. Both must hold:

1. The preset is `ultrahigh`.
2. The setting `effort_experiment.enabled` is `true`. The default is `false`.

```yaml
preset: ultrahigh
effort_experiment:
  enabled: true
```

In every other preset the flag does nothing. With both switches on, Context Guru does three things:

- **It adds the effort guide** to each main-session request: one text block at the **end** of the
  `system` field. It starts with `[cg:effort-guide]`. It tells the model when to end a reply with an
  offer (see below), and which `effort` to give a subagent. The model needs no skill file.
  - The block is the same bytes on every request from the first one. It has no `cache_control`. The
    prompt cache stays stable. The block is added once. It costs about 2 KB per request: Context Guru
    writes the size to the request log line (`effort_guide_bytes`).
  - **Only a main session of Claude Code gets it.** A subagent request (header
    `x-claude-code-agent-id`), another client, a request with no tools, a model with no per-message
    effort, a bypassed request and a non-Anthropic wire get no block.
- **It turns on the effort offer step** (the marker insert, below).
- **Which hosts get it.** The proxy gets both (through `lifecycle.Prepare`). Any host that calls
  `apply.BodyOpts`, passes `Opts.Client` and opts in to handle `Trace.Effort` gets both from the library
  (Cortex, after it wires the steps below). A host that does not opt in gets the guide but **no marker**.
  The bifrost adapter runs the pipeline only: it gets neither.

To turn it off, remove `effort_experiment` or set `enabled: false`. The next request has no block,
which breaks the prompt cache once in a session that is running.

### Precedence

1. `effort_offer.enabled`, when the document sets it, `true` or `false`, decides the marker step.
   It is a manual override.
2. Otherwise the marker step is on exactly when the experiment is on.
3. The guide is on when the experiment is on **and** the marker step is on. So `effort_offer.enabled:
   false` turns the guide off too: a guide without the step would make offers that change nothing.
4. `effort_offer.enabled: true` alone, with no experiment, turns on the marker step and not the guide.
   This is the behavior before the experiment.

Before this change the `ultrahigh` preset turned the marker step on by itself. It does not now.

### What a host must do

A host that calls only `apply.BodyOpts` (Cortex) gets the guide from the library when it passes
`Opts.Client`. The marker is **opt-in**. `apply` places **no** marker unless the host sets
`Opts.EffortHostHandles: true`, because a marker without its API beta gets a 400. So the old key
`effort_offer.enabled: true` cannot break a host that does not know the marker. A host sets the opt-in
after it does all of this for a request with `res.Trace.Effort != nil`:

1. Add `res.Trace.Effort.BetaHeader(values)` to the upstream `Anthropic-Beta` header, on every send of
   the body (the forward, an in-band follow-up, a keep-alive ping).
2. When the upstream answers 400 or 422 (`schema.IsRefusal`), send `res.Trace.Effort.Without(body)`
   once, with no beta. Tool deferral's own resend works the same way and also needs `Without`.
3. When that send is accepted, call `res.Trace.Effort.Settle(store, status)`. No later request of the
   thread then gets a marker.
4. Price `Without(body)` and read the client body through `apply.AccountantClient(own, res.Trace)`. The
   guide is text Context Guru adds. The client body gets the same block, so the two bodies tie. The
   size is in `res.Trace.EffortGuide` (bytes, for a later price).

The proxy does the same through `lifecycle.Prepare`. It does not set the opt-in: `Prepare` places the
marker last, so `apply` places none. A host that sets the opt-in and also runs `Prepare` still gets one
marker. The `/compact` endpoint of the proxy sets `Opts.NoEffortGuide`: its body goes back to the
caller, so it gets no guide.

## How it works

1. The model asks the user a question that ends with the offer marker, for example
   `Switch this session to low effort? Reply yes or no. [cg:effort-offer=low]`. The effort guide
   tells it when to ask.
2. The user answers with a short "yes". Allowed answers: `yes`, `y`, `yep`, `yeah`, `ok`, `okay`,
   `sure`, `go`, `do it`. Case and a trailing `.` or `!` do not matter. An offer may also list
   roles (see below). A reply that is exactly one of its role names chooses that role's level.
3. Context Guru inserts `{"role": "system", "content": [], "output_config": {"effort": "<level>"}}`
   right after the answer. It adds the API beta `mid-conversation-output-config-2026-07-01`.
4. The new level applies to the reply to the "yes". The cached history stays the same, so the next
   request still reads the cache.

Context Guru stores nothing for this. The agent sends the whole history on every request, so
Context Guru finds the same offers and puts the same markers in the same places each time. A marker
that moves or goes away breaks the cache after it.

## The marker

One form, one place in the code (`effortoffer`):

```text
[cg:effort-offer=<level>]
[cg:effort-offer=<level> roles=<name>:<level>(,<name>:<level>)*]
```

- `<level>` is `low`, `medium`, `high`, `xhigh` or `max`.
- A `<name>` has 1 to 32 characters: `a-z`, `0-9`, `_`, `-`. A marker lists at most 20 roles and
  no name twice.
- The marker is the last text of the assistant message.
- A marker that breaks a rule is not an offer. Context Guru changes nothing.

The reply to an offer, trimmed and in lower case, with trailing punctuation removed:

- a short "yes" gives the offer's `<level>`;
- exactly one role name from this marker's list gives that role's level;
- anything else changes nothing. If a role has the name of a "yes" word, the "yes" wins.

## Roles at the start of a session

The model asks once at the start of a main session. It reads the optional file `cg-config.yaml`
in the repo root:

```yaml
effort:
  roles:
    integrator: low
    reviewer: high
```

With the file, the question lists the roles in the marker, and the user replies with `yes`, a role
name or `no`. Context Guru reads no file. It sees only the roles that the model writes into the
marker, and it stores nothing.

## When Context Guru does nothing

- The setting is off. It is **off by default**. No preset turns it on by itself. The effort
  experiment (`preset: ultrahigh` and `effort_experiment.enabled: true`) does.
- The answer is not a short "yes" (a "no", a longer reply, no reply).
- The model does not take a per-message effort change. Supported: Claude Opus 5.5, Opus 5,
  Sonnet 5.5, Haiku 5.5, Fable 5.1 and 5.2, Mythos 5.1 and 5.2.
- Thinking is off, or the model is Sonnet 5.5 with `thinking.type` set to `between_tools`.
- The request is not an Anthropic Messages request.
- The agent already sent an effort-only message at that place.
- Any error. The request goes upstream unchanged.

## How the level behaves later

- After an answered offer, the per-message level holds until a later marker changes it.
- A later `/effort` (the top-level field) does **not** override it: the message-level value wins
  for the turns after it. To change the level, ask for a new offer ("use high effort") and answer
  "yes". Do not use `/effort`: it also breaks the cache.

## When the upstream refuses the marker

A gateway that does not know the beta can answer a request with the marker by a 400 or 422. Then
Context Guru:

1. sends the same request once more, without the marker and without the beta, so the client never
   sees that error;
2. if that request is accepted, remembers for the thread that the upstream refused a marker, and
   inserts none on that thread again (`cg_effort_offer_refused_total` counts it);
3. if that request fails too, the marker was not the cause. The client gets that answer, and the
   thread keeps its markers.

The memory is one flag for each thread in the session store. It holds no text, and it is lost when
the process restarts (the next refusal sets it again). Tool deferral can send the original request
too (`ultrahigh`). That request has no marker either, so the markers of that request are not counted.

## Settings

```yaml
effort_experiment:
  enabled: true   # with preset: ultrahigh. Turns on the guide and the marker step.
effort_offer:
  enabled: true   # manual override of the marker step only. false turns off the step and the guide.
```

## What it reads

The marker rule reads its own offer marker at the end of an assistant message, and the one short
user message after it. The guide reads no text of the request: it reads the config, the client
headers (is it a subagent), the model id and whether `tools` exists. See the rows `effort-offer` and
`effort-guide` in [Data dependence](../data-dependence.md). Both work the same at every storage level.

## How we count the saving

Only the request that carries a marker for the first time counts. On that request the marker is the
last message of the body. The saving is the prefix tokens before the marker, at the difference
between the cache-write price and the cache-read price. **No dollar figure is booked yet.** Context
Guru emits the facts, per request: the model, the number of markers and the prefix size (the log
keys `effort_markers_applied`, `effort_model`, `effort_prefix_tokens_kept` and
`effort_prefix_bytes`, and the `cg_effort_offer_*` metrics). The accountant will price them in a
later change. A client that sends the same body twice counts the marker twice in these facts.

The saving from a lower level (fewer steps, less thinking) is not a Context Guru saving.
