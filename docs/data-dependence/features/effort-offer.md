---
name: **Effort offer** (#1694)
kind: content
off: ✅ Works. With no store it cannot remember a refusal, so each refused request is retried on its own.
metadata_only: ✅ Works. It keeps only the refusal flag.
everything: ✅ Works. It keeps only the refusal flag.
order: 196
---

To change the effort level without a cache break, the rule reads **text**: the offer marker at the end of an assistant message, and the one short user message that follows it (it must be only a word such as "yes", or one role name from the offer's own list, which it compares with the names in the marker). It reads no other text. It reads no file: the model reads the optional `cg-config.yaml`, and Context Guru sees only the roles that the model writes into the marker. It keeps no text and no hash. The one thing it keeps is a flag for each thread, in memory only, that says the upstream refused an effort marker on that thread (metadata: a thread key and one byte). The flag is not written to disk. The agent sends the whole history on every request, so the rule finds the same offers again each time. It counts the markers it adds and the size of the prompt before the first one, as numbers, for the metrics and the request log line. It is off by default. No preset turns it on by itself: the setting `effort_offer.enabled`, or the effort experiment (the `ultrahigh` preset with `effort_experiment.enabled: true`), turns it on. It runs in the proxy, and in any host that calls `apply.BodyOpts`, passes the client and opts in to handle the marker (Cortex, after its wiring). The bifrost adapter runs the pipeline only and gets neither. It reads the same text at every storage level. Decided by: David Amid, #1695 (2026-12-07); the gate, #1694 (2026-12-16).
