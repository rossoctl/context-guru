---
name: cache_aware_summarizer
kind: content
where: Store: the summary and the replaced turns. Memory: copies of turns, for summaries during idle time, after a cold turn, and for one request's lifetime while a summary waits for that request's body to be stashed (#722).
off: ❌ **Does not work.** **Does not start** by default, because it cannot tell how full the window is.
metadata_only: ❌ **Does not work.** It keeps copies of turns in memory, which is content. On Anthropic it does nothing and costs nothing. On OpenAI it **pays and throws the summary away** every turn. **Cannot work.**
everything: ✅ Works
decided_by: Itay Nakash, #256
order: 230
---

Like `summarize`, it must keep the summary to send the same bytes later. It also keeps the conversation in memory, to summarize while the user is idle.

The record of its own model call, which waits in the store for the next request, now also holds the call's id, the parent request id and thread, and the reason the call ran (#1844). They are ids and a fixed class. They are not content. See the feature row for the report of each own model call.

The checkpoint also holds the reserve's size in tokens and when it was committed (#1910), so a later turn can report `cg.summary.reserve_written`, `.reserve_used` and `.reserve_age_s`. They are numbers and a timestamp, not content.
