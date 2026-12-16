---
name: **Effort guide block** (#1694)
kind: metadata
off: ✅ Works. It reads no stored data and it stores nothing.
metadata_only: ✅ Works
everything: ✅ Works
order: 198
---

When the effort experiment is on (the `ultrahigh` preset with `effort_experiment.enabled: true`), Context Guru adds one fixed text block to the end of the `system` field of each main-session Claude Code request. The text is a constant in the library. It reads **no text** of the request: not the system prompt, not a message, not a tool output. The one thing it looks for in `system` is its own tag, so it adds the block once. It decides from metadata only: the configuration, the client name and the subagent header (so a subagent request gets no block), the model id, and whether the request declares tools. It stores nothing. It records one number for the request, the bytes it added, with the model id, for the host that prices the request and for the request log line. It works the same at every storage level. Turn it off with `effort_experiment.enabled: false` or by removing the key. Decided by: David Amid, #1694 (2026-12-16).
