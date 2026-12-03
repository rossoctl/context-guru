---
name: **Learned compaction point** (Claude Code, #1629)
kind: metadata
off: ✅ Works. Nothing is learned, so the order is the user's setting, the operator's `compaction_point`, the 400k assumption (`claude_assumed`), then the old table. It also stays off for a client that is not Claude Code.
metadata_only: 🟡 Works, metadata
everything: 🟡 Works, metadata
order: 65
---

Claude Code compacts its own transcript at a point that no request tells us. The savings baseline and the summarize trigger must use that point, or they are wrong. Each time Claude Code sends its own compaction request, the proxy takes the billed input of the turn just before it, and keeps one record for each client, model and route (the provider and the wire) in the tenant's store. A record holds the client version and up to 15 pairs of a time and a token count. It holds no text, no session id and no path. A person's early `/compact` is ignored when the count is under 100,000. After 3 or more agreeing counts, the median is used as the point, in this order: the user's setting, then the learned point, then the operator's `compaction_point`, then the 400k assumption (`claude_assumed`), then the old table. A record expires when the client version changes, and each count expires after 7 days. A hosted proxy keeps the records in memory for each tenant and never shares them. A hosted record can also be lost after a long idle pause (the memory time limit, or the tenant leaving the cache). Then learning starts again. A setting that disagrees with what the client does is counted (`cg_compaction_learned_disagree_total`), and the setting is used. The point (a number) and its source (`learned`) are written on each request row like a setting is. With storage off, the records live in memory only and are lost at a restart. Decided by: David Amid, #1629 (2026-12-02).
