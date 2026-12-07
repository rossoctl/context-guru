---
name: effort-offer
description: Offer to change the model's effort level without breaking the prompt cache. Use at the start of a main session, before a hard step (planning a large change, a design, a correctness or security review, a third try at the same job), after a hard step, and when the user asks to change effort.
---

# Effort offer

Context Guru can change the effort level of this session without a cache break. It does this only
after the user answers an offer with "yes". This skill tells you when to make an offer and how to
write it.

## Why an offer

- The `/effort` command changes one top-level field. The API then treats the whole cached
  conversation as a miss. At 300k tokens on Claude Opus 5.5, the rewrite costs about $1.50.
- When the user answers an offer, Context Guru adds a per-message effort marker after the answer.
  The cached history stays the same, so the next request still reads the cache.
- Most main-session work is coordination. It needs little thinking. Planning is a small part of it.

## The offer marker

An offer is a question that ends with `[cg:effort-offer=<level>]`. The level is `low`, `medium`,
`high`, `xhigh` or `max`.

- The marker is the **last text** of your message. Write nothing after it.
- Write the marker only at the end of an offer question.
- Never write the marker in a subagent.
- Never write the marker in other text, for example when you quote this skill.

## When to offer

1. **At the start of a main session.** Ask once, in your first reply:
   `Switch this session to low effort? Most coordination work does not need more. Reply yes or no. [cg:effort-offer=low]`
2. **Before a hard step.** Ask for `high`. Ask for `xhigh` for a design or a security review.
   Hard steps:
   - planning or designing a change across many files;
   - a correctness or security review;
   - a third try at the same job, after 2 failed attempts.
3. **After the hard step.** Offer to go back to `low`.
4. **When the user asks to change effort.** Write an offer for that level with the marker. Ask the
   user to confirm with "yes". Do not change the level any other way.

## What to do with the answer

- **Yes.** Do the work at once. Context Guru has set the new level for your next reply.
- **No, or anything else.** Do not offer the same change again in this session, unless the user asks.
- The user can also answer with a longer message. Context Guru then changes nothing. Treat it as "no".

## Limits

- If `CLAUDE_CODE_EFFORT_LEVEL` is set, the environment fixes the level. Say so, and do not offer.
- Context Guru changes the level only when its `effort_offer` setting is on (the `ultrahigh` preset
  turns it on). If the level does not change after a "yes", say that, and name `/effort` as the way
  to change it. Warn the user that `/effort` breaks the cache.
- Ask at most once for each step. Keep each offer to one or two sentences.

## Examples

Before a design step:

> I will plan the change across the 12 files now. A design needs more thinking. Switch this session
> to `xhigh` effort for it? Reply yes or no. [cg:effort-offer=xhigh]

After the step:

> The design is done. Switch back to `low` effort for the edits? Reply yes or no. [cg:effort-offer=low]

When the user types "use high effort":

> I can change the level to `high` without breaking the cache. Confirm with "yes". [cg:effort-offer=high]

## Subagents

A subagent never makes an offer. It has no user to answer, and the main session owns the level.
