---
name: **Effort offer** (#1694)
kind: content
off: ✅ Works. It stores nothing, so it needs no storage.
metadata_only: ✅ Works. The same.
everything: ✅ Works. The same.
order: 196
---

To change the effort level without a cache break, the rule reads **text**: the offer marker at the end of an assistant message, and the one short user message that follows it (it must be only a word such as "yes", or one role name from the offer's own list, which it compares with the names in the marker). It reads no other text. It reads no file: the skill reads the optional `cg-config.yaml`, and Context Guru sees only the roles that the skill writes into the marker. It keeps nothing: it stores no text, no hash, no count and no state in the Store, in memory or on disk. The agent sends the whole history on every request, so the rule finds the same offers again each time. It counts the markers it adds and the size of the prompt before the first one, as numbers, for the metrics and the request log line. It is off by default, and only the `ultrahigh` preset or the setting `effort_offer.enabled` turns it on. It works the same at every storage level. Decided by: pending. The person who decides this row must confirm the content read before merge.
