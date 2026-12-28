---
name: **The report of each own model call** (call id, parent request, reason, cost, error class)
kind: metadata
off: ✅ Works. It keeps nothing.
metadata_only: ✅ Works
everything: ✅ Works
order: 156
---

Each model call that a component makes (a summary, a sweep question, an extraction) now has a record with an id, the parent request id, the parent thread and a reason: inline, deferred, retry after an error, or substitute for a ping. It also has its four token counts, its latency and its cost, and the cost comes from the accountant's price path. All of these are ids, counts, times and fixed classes. The record holds no transcript text, no tool output and no summary text. The deferred part waits in the store until the next request of the session takes it. The store already held the token counts of that call, and now holds the ids and the reason beside them.

A library function also reads the body of a provider 4xx answer. It maps a known message to a fixed class (for example `prompt_too_long`) and keeps only the numbers in it. For an unknown message it keeps only the provider's `error.type`, and only when that value is a plain identifier. It never keeps the message text, because the text can quote tool names, field paths and parts of the input. No host sends this record to a collector yet. The event fields that would carry it wait for the accountant. Decided by: David Amid, #1845 (2026-12-27).
