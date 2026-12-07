# Change the effort level without a cache break

Changing the effort level of a session with `/effort` breaks the prompt cache. The API treats the
whole cached conversation as a miss. At a 300k-token context on Claude Opus 5.5, that rewrite costs
about $1.50.

The effort offer changes the level without that break. It needs the `effort-offer` skill and the
setting `effort_offer.enabled`.

## How it works

1. The skill asks the user a question that ends with the offer marker, for example
   `Switch this session to low effort? Reply yes or no. [cg:effort-offer=low]`.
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

The skill asks once at the start of a main session. It reads the optional file `cg-config.yaml`
in the repo root:

```yaml
effort:
  roles:
    integrator: low
    reviewer: high
```

With the file, the question lists the roles in the marker, and the user replies with `yes`, a role
name or `no`. Context Guru reads no file. It sees only the roles that the skill writes into the
marker, and it stores nothing.

## When Context Guru does nothing

- The setting is off. It is **off by default**. The `ultrahigh` preset turns it on.
- The answer is not a short "yes" (a "no", a longer reply, no reply).
- The model does not take a per-message effort change. Supported: Claude Opus 5.5, Opus 5,
  Sonnet 5.5, Haiku 5.5, Fable 5.1 and 5.2, Mythos 5.1 and 5.2.
- Thinking is off, or the model is Sonnet 5.5 with `thinking.type` set to `between_tools`.
- The request is not an Anthropic Messages request.
- The agent already sent an effort-only message at that place.
- Any error. The request goes upstream unchanged.

## Settings

```yaml
effort_offer:
  enabled: true   # false turns it off, also under the ultrahigh preset
```

## What it reads

The rule reads its own offer marker at the end of an assistant message, and the one short user
message after it. See the row `effort-offer` in [Data dependence](../data-dependence.md). The rule
works the same at every storage level.

## How we count the saving

Only the request that carries a marker for the first time counts. On that request the marker is the
last message of the body. The saving is the prefix tokens before the marker, at the difference
between the cache-write price and the cache-read price. The accountant computes the dollars. Context
Guru records, per request, the model, the number of markers and the prefix size (the log keys
`effort_markers_applied`, `effort_model`, `effort_prefix_tokens_kept` and `effort_prefix_bytes`, and
the `cg_effort_offer_*` metrics).

The saving from a lower level (fewer steps, less thinking) is not a Context Guru saving.
