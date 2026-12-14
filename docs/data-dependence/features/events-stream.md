---
name: Structural event stream to a central collector (`events:` config block, accountant#85)
kind: metadata
off: 🟡 Works, metadata. It is off until the operator sets `events.enabled: true` and an `events.endpoint`. With the block off or unconfigured, `eventsexport.Start` builds no connection and sends nothing.
metadata_only: 🟡 Works, metadata. **Data leaves the machine, once enabled.** Beyond Sub-plan A's `accountant.stats` shutdown snapshot, Sub-plan C2 sends one `accountant.request` record per priced request, and Sub-plan C3 adds one `accountant.ping` record per keep-alive ping the keeper attempts and one `accountant.signal` record per `/signal` call the host accepts. Identity (session, request, thread, tenant, project) is always a keyed hash (`docs/events/events.md` §5), never a raw id. On `accountant.request`, three fields go out in clear, by the schema's own design, not hashed: the upstream provider name (`route.provider`, an enum: anthropic/openai/bedrock/vertex/gateway/other), the requested model id (`model.requested`), and the client name/version (`client.name`/`client.version`, an enum plus a version string, both from the client's own User-Agent). It also carries the §6.4 request-timing durations (body-read/pipeline/connect/ttfb/first-token/response-end/total, all milliseconds, no wall-clock date beyond the record's own timestamp) and the response status code. `accountant.ping` carries the ping's kind/outcome (both enums: plain/manual/sweep_question/sent/failed), its index in the window, latency, and cost/currency ("usd") when the cost is known (absent, not zero, when it is not) — no provider/model/client fields, since a ping reuses the request that opened its window. `accountant.signal` carries only the event/kind enums (e.g. `session_end`/`clear`) and the keeper's effect (`retired`/`recorded`) — no provider, model or client. None of the three records carries message text, tool output or a user name. All three deliberately leave most of `HostFacts`/`PingHostFields` unfilled (route dialect/host-hash, response error/stop-reason/blocks, body structure, trigger, tool decls, cost, cache-host, ops-host, the CG engine group, plugins on the request; refuse_reason/scheduled_offset_ms/prefix_tokens/projected_cost/error_kind on the ping — a refusal decision has no call site at all yet, so `cg.ping.outcome: refused` is never produced) and the request/forwarded body fingerprints and operations list empty — a later sub-plan fills those; this row needs revisiting again when it does.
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
C2's per-request record (rossoctl/context-guru#1708): David Amid, rossoctl/context-guru#1708
(2026-12-14). It sends the provider name, model id and client name/version in clear on every priced
request. Sub-plan C3's per-ping and per-signal records (rossoctl/context-guru#1709): David Amid,
rossoctl/context-guru#1709 (2026-12-14). A ping/signal decision now leaves the machine, not only a
shutdown snapshot.
