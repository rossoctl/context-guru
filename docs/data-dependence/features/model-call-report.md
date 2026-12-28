---
name: **The report of each own model call** (call id, parent request, reason, cost, error class)
kind: metadata
off: ✅ Works. It keeps nothing.
metadata_only: ✅ Works
everything: ✅ Works
order: 156
---

Each model call that a component makes (a summary, a sweep question, an extraction) now has a record with an id, the parent request id, the parent thread and a reason: inline, deferred, retry after an error, or substitute for a ping. It also has its four token counts, its latency and its cost, and the cost comes from the accountant's price path. All of these are ids, counts, times and fixed classes. The record holds no transcript text, no tool output and no summary text. The deferred part waits in the store until the next request of the session takes it. The store already held the token counts of that call, and now holds the ids and the reason beside them.

The deferred part also keeps the outcome of the call: when it was sent, the upstream status, the class of a transport failure (for example `upstream_timeout`), and the provider error class of a 4xx answer (the provider's error type, a fixed class and the numbers of the message). These are a time, a number and fixed classes. The error text is never kept. A call that failed and billed nothing now also writes this record, with all its token counts 0, so the failed call is not lost. A call that billed nothing and did not fail writes none, as before. Decided by: David Boaz, #1855 (2026-12-28).

The cache-aware summary checkpoint also keeps the id of the call that wrote it, but only when the call's own record was written. A later request that uses the summary names that id, so a record can say which call's result it used. The checkpoint already held the summary text. The id is one more id beside it, not new data.

A library function also reads the body of a provider 4xx answer. It maps a known message to a fixed class (for example `prompt_too_long`) and keeps only the numbers in it. For an unknown message it keeps only the provider's `error.type`, and only when that value is a plain identifier. It never keeps the message text, because the text can quote tool names, field paths and parts of the input. The accountant now owns this function (`host/providerfacts`). context-guru maps its result to the accountant's event fields.

The accountant (v0.28.1) has the event fields for all of this: a call event for each call, a call id and a reason on each spend operation, and the id of the applied call on a later rewrite. The proxy now sends them when the events stream is on. It sends one `accountant.call` event for each model call that a request reports: the calls its own components made (inline) and the late calls that an earlier request left (deferred, retry after an error, substitute). It also names, on the request event, the call whose result a rewrite used (`applied_call`). A call event holds ids (hashed by the events module), the model name, the token counts, the cost, the reason, the component, the time, the upstream status, the failure class and the provider error class. It holds no transcript text, no tool output and no summary text. The rewrite that applied a call gets an operation id (`cg:applied:` plus its change id), which only names the operation in the record. Keep-alive pings still go out as `accountant.ping`: the collector has no table for `accountant.call` yet. Decided by: David Amid, #1845 (2026-12-27).
