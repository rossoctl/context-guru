---
name: effort-offer
description: Offer to change the model's effort level without breaking the prompt cache, and pick the level by role at the start of a main session. Use at the start of a main session, before a hard step (planning a large change, a design, a correctness or security review, a third try at the same job), after a hard step, and when the user asks to change effort.
---

# Effort offer

Context Guru can change the effort level of this session without a cache break. It does this only
after the user answers an offer. This skill tells you when to make an offer and how to write it.

## Why an offer

- The `/effort` command changes one top-level field. The API then treats the whole cached
  conversation as a miss. At 300k tokens on Claude Opus 5.5, the rewrite costs about $1.50.
- When the user answers an offer, Context Guru adds a per-message effort marker after the answer.
  The cached history stays the same, so the next request still reads the cache.
- Most main-session work is coordination. It needs little thinking. Planning is a small part of it.

## The offer marker

An offer is a question that ends with a marker. The level is `low`, `medium`, `high`, `xhigh` or
`max`. There are two forms:

- `[cg:effort-offer=<level>]`
- `[cg:effort-offer=<level> roles=<name>:<level>,<name>:<level>]`

Rules:

- The marker is the **last text** of your message. Write nothing after it.
- The marker ends the turn. Make no tool call after it, and put no tool call in the same message.
  A tool call makes the next message a tool result, not an answer, so the offer is lost.
- Write the marker only at the end of an offer question.
- Never write the marker in a subagent.
- Never write the marker in other text, for example when you quote this skill.
- A role name has 1 to 32 characters: `a-z`, `0-9`, `_`, `-`. Use at most 20 roles. Use no name twice.
  A marker that breaks a rule is not an offer.

## At the start of a main session

Ask once, in your first reply. Read `cg-config.yaml` in the repo root first. It is optional:

```yaml
effort:
  roles:
    integrator: low
    reviewer: high
```

- **No file, no roles, or a file you cannot read:**

  > This session will be set to `low` effort. Reply yes, or no to keep the current level. [cg:effort-offer=low]

- **With roles:**

  > This session will be set to `low` effort, unless it has a known role. Roles: integrator (low), reviewer (high). Reply yes, a role name, or no. [cg:effort-offer=low roles=integrator:low,reviewer:high]

A long list:

- **More than 5 roles:** the visible text names the first 5, then says "and N more (see
  cg-config.yaml)". The marker still carries all the roles, up to 20, so a reply with any of them works.
- **More than 20 roles:** the visible text also says "only the first 20 can be picked here". The
  marker carries the first 20.

> This session will be set to `low` effort, unless it has a known role. Roles: a (low), b (low), c (high), d (low), e (high), and 3 more (see cg-config.yaml). Reply yes, a role name, or no. [cg:effort-offer=low roles=a:low,b:low,c:high,d:low,e:high,f:low,g:low,h:high]

The user answers `yes` (the offered level), a role name (that role's level), or anything else (no
change). Context Guru reads only a short reply. A role name must be the whole reply.

## Later offers

1. **Before a hard step.** Ask for `high`. Ask for `xhigh` for a design or a security review.
   Hard steps: planning or designing a change across many files; a correctness or security review;
   a third try at the same job, after 2 failed attempts.
2. **After the hard step.** Offer to go back to `low`.
3. **When the user asks to change effort.** Write an offer for that level with the marker. Ask the
   user to confirm with "yes". Use the plain form, with no roles.

Example:

> The design is done. Switch back to `low` effort for the edits? Reply yes or no. [cg:effort-offer=low]

## What to do with the answer

- **Yes or a role name.** Do the work at once. Context Guru has set the new level for your next reply.
- **No, or anything else.** Do not offer the same change again in this session, unless the user asks.

## How the level behaves later

- After an answered offer, the level holds until a later marker changes it.
- A later `/effort` does not override it. To change the level, ask the user to answer a new offer.
  Do not tell the user to use `/effort`: it also breaks the cache.

## Limits

- If `CLAUDE_CODE_EFFORT_LEVEL` is set, the environment fixes the level. Say so, and do not offer.
- Context Guru changes the level only when its effort offer is on: the `ultrahigh` preset with
  `effort_experiment.enabled: true`, or `effort_offer.enabled: true`. With the experiment on, Context
  Guru also adds the same rules to the system prompt, so this skill is not needed. If the level
  does not change after an answer, say that. `/effort` is the fallback then, and it breaks the cache.
- A subagent never makes an offer. It has no user to answer, and the main session owns the level.
- Ask at most once for each step. Keep each offer to one or two sentences.
