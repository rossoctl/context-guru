---
name: Structural event stream to a central collector (`events:` config block, accountant#85)
kind: metadata
off: 🟡 Works, metadata. It is off until the operator sets `events.enabled: true` and an `events.endpoint`. With the block off or unconfigured, `eventsexport.Start` builds no connection and sends nothing.
metadata_only: 🟡 Works, metadata. **Data leaves the machine, once enabled.** Sub-plan A (this row) wires the exporter and the shutdown flush only: today the only record a run can send is one `accountant.stats` snapshot, emitted when the proxy shuts down cleanly. It carries the stream's own counters (events emitted, refused, export errors, extras dropped), an uptime figure, `schema_version`, `event_id`, the configured `hash_key_id`, and the resource attributes `service.instance.id` (a random id, shared with the metrics push's own persisted id file), `service.name` and `service.version`. It carries no message text, no tool output, no session id, no request id and no user name. A later sub-plan (C) adds a per-request `accountant.request` record and a per-keep-alive `accountant.ping` record; this row's `metadata_only` line must be revisited when that lands, since those records carry keyed hashes of session/request/thread identity (never raw ids) per `docs/events/events.md` §5.
everything: 🟡 Works, metadata. The storage level changes nothing yet: Sub-plan A never reads stored content, so `--dashboard-db` makes no difference. This will stay true in Sub-plan C too, since the events schema only ever carries keyed hashes and counts, never stored transcript or tool content.
order: 301
---

A researcher needs structural shape (what the proxy is doing, by shape, not by content) across many
machines in one place, independent of the metrics push's per-request aggregates. The stream has no
default collector, so no machine sends anything until its operator sets `events.endpoint`. The
endpoint must use https (http only for a loopback test collector), the same rule the metrics push
uses (`config.CheckCollectorURL`). If the collector asks for a bearer token, it travels in a header
and is never logged. The stream holds no retry queue: a failed export is counted
(`stats.exportErrors`) and dropped, the same fail-open rule the metrics push follows. Decided by:
David Boaz, rossoctl/context-guru#1623 (2026-12-02). He confirmed one `accountant.stats` record
leaves the machine at clean shutdown once `events.enabled: true`, metadata only.
