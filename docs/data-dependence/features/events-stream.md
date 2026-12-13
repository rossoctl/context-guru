---
name: Structural event stream to a central collector (`events:` config block, accountant#85)
kind: metadata
off: 🟡 Works, metadata. It is off until the operator sets `events.enabled: true` and an `events.endpoint`. With the block off or unconfigured, `eventsexport.Start` builds no connection and sends nothing.
metadata_only: 🟡 Works, metadata. **Data leaves the machine, once enabled.** Beyond Sub-plan A's `accountant.stats` shutdown snapshot, Sub-plan C2 now sends one `accountant.request` record per priced request. Identity (session, request, thread, tenant, project) is always a keyed hash (`docs/events/events.md` §5), never a raw id. Three fields go out in clear, by the schema's own design, not hashed: the upstream provider name (`route.provider`, an enum: anthropic/openai/bedrock/vertex/gateway/other), the requested model id (`model.requested`), and the client name/version (`client.name`/`client.version`, an enum plus a version string, both from the client's own User-Agent). The record also carries the §6.4 request-timing durations (body-read/pipeline/connect/ttfb/first-token/response-end/total, all milliseconds, no wall-clock date beyond the record's own timestamp) and the response status code. It carries no message text, no tool output and no user name. This PR deliberately leaves most of `HostFacts` unfilled (route dialect/host-hash, response error/stop-reason/blocks, body structure, trigger, tool decls, cost, cache-host, ops-host, the CG engine group, plugins) and the request/forwarded body fingerprints and operations list empty — a later sub-plan fills those; this row needs revisiting again when it does. A per-keep-alive `accountant.ping` record is still not sent.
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
David Boaz, rossoctl/context-guru#1623 (2026-12-02), for the Sub-plan A shutdown snapshot. Sub-plan
C2's per-request record (rossoctl/context-guru#1708) is a new behavior change — the provider name,
model id and client name/version now leave the machine in clear on every priced request, not only
as a shutdown snapshot — and needs its own explicit sign-off before merge, per RELEASING.md.
