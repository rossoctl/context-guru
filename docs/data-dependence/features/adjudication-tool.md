---
name: **Adjudication tool** (#1738)
kind: metadata
off: ✅ Works. With no store, nothing changes: the tool is a fixed declaration.
metadata_only: ✅ Works. It stores nothing.
everything: ✅ Works. It stores nothing.
order: 197
---

The proxy adds one fixed tool declaration to the request, so that the cold-sweep adjudication gets a usable answer. The declaration is the same text for every request. It reads no transcript text, no tool output and no body. It decides only from metadata: the wire format, the provider and whether the pipeline has `extract_llm_sweep`. It keeps nothing. When the model calls the tool by mistake, the proxy answers with a fixed sentence and counts the call as a number. A host can turn the injection off with `InjectAdjudicate`. It works the same at every storage level. Decided by: David Amid, rossoctl/context-guru#1741 (2026-12-15).
