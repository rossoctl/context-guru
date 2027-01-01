---
name: Structural event stream to a central collector (`events:` config block, accountant#85)
kind: metadata
off: 🟡 Works, metadata. It is off until the operator sets `events.enabled: true` and an `events.endpoint`. With the block off or unconfigured, `eventsexport.Start` builds no connection and sends nothing.
metadata_only: 🟡 Works, metadata. **Data leaves the machine, once enabled.** Beyond Sub-plan A's `accountant.stats` record (every 60 s, plus one at shutdown, rossoctl/context-guru#1899), Sub-plan C2/C4 send one `accountant.request` record per request the accountant opened — priced or not: an unpriced, rejected or multi-round request, an upstream failure, or a record dropped after a pipeline panic, each sends its record too, now that Sub-plan C4 closed the earlier priced-only gap. (A request a gate refuses, such as an auth or route failure, never reaches `accBegin` at all, so it sends no record either way — this is unchanged from before C4, not a new gap.) Sub-plan C3 adds one `accountant.ping` record per keep-alive ping the keeper attempts and one `accountant.signal` record per `/signal` call the host accepts. Identity (session, request, thread, tenant, project) is always a keyed hash (`docs/events/events.md` §5), never a raw id. On `accountant.request`, three fields go out in clear, by the schema's own design, not hashed: the upstream provider name (`route.provider`, an enum: anthropic/openai/bedrock/vertex/gateway/other), the requested model id (`model.requested`), and the client name/version (`client.name`/`client.version`, an enum plus a version string, both from the client's own User-Agent). It also carries the §6.4 request-timing durations (body-read/pipeline/connect/ttfb/first-token/response-end/total, all milliseconds, no wall-clock date beyond the record's own timestamp), the response status code, and (Sub-plan C4) `resp.error_kind` when the failure is known — a transport classification (DNS/TLS/refused/timeout/client-canceled), 429/529 mapped to rate_limited/overloaded, or absent when none of those apply; never the error text. (Sub-plan C5) adds `resp.stop_reason` (an enum: end_turn/tool_use/max_tokens/stop_sequence/pause_turn/refusal/other — mapped from the provider's own wire vocabulary, never the raw text that isn't in the enum) and `resp.sse_buffered` (a bool, present only for a streamed response, and only when the dashboard is on — `observeSSE` runs on the dashboard capture alone, so the dashboard-off path never learns it even for a streamed response), both absent when the host never learned them. (Sub-plan C6a) adds the body-shape counts of both bodies, `body.in.*` and `body.out.*`: for each of the `tools`/`system`/`messages` sections, a count of positions, the summed and largest byte size, and the summed media bytes — never the text itself, only how large and how many-part it was — plus the list of cache-control breakpoints (`{section, index, ttl}`), a one-way hash of the prefix at each breakpoint (`prefix_at_breakpoints`), and how much of the body is an unchanged prefix of the thread's previous forwarded body (`common_prefix`). These come from the same `accountant.Body`/breakpoint values the accountant library already builds to price the request (`accEndNow`'s `Record` call); no new parsing was added, and no byte of the body itself leaves the machine. (rossoctl/context-guru#1838) adds `prefix_at_messages`: one keyed one-way hash plus a cumulative byte count, per message position in the forwarded body only (`body.out`, never `body.in`, and never on a denied response), gated by its own off-by-default flag `events.prefix_at_messages` — never message text, and off unless the operator turns it on. **Fixed:** a record dropped before `accEndNow` completed (`accDrop`, either a pipeline panic before forward or a panic inside `accEndNow`'s own `Record` call) used to send `body.in`/`body.out` counts of 0, reading as "the body was empty" rather than "the host never captured it." `emitEvent` now re-parses the raw bytes this capture already has (`accClient`, and `accForwardedRaw`, which `proxy.go`/`accountant_wire.go` now always set together with the drop itself — on the fail-open path explicitly to `accClient`'s own bytes, since the original goes upstream unchanged) whenever `accReq` went back to `nil`, the same parse `Record` itself would have run. No accountant module change was needed after all. (Sub-plan C6b) adds the message-shape breakdown of both bodies, `body.in.msg.*`/`body.out.msg.*` and `.blk.*`: messages by role (user/assistant), content blocks by type (text/tool_use/tool_result/thinking), image and document blocks by source (base64/url/file/text), and the size of tool results (bytes and the largest one) — again never the text, only how many of what kind and how large. `events.MessageShape.Parsed` gates each side of this group off independently, so the two sides can disagree on one record: `body.in`'s shape is built from `accClient`, which `accBegin` sets in the same statement as `accMeta` (the field `emitEvent`'s own guard requires), so `body.in.msg.*`/`.blk.*` are present and real on every record the stream sends, including one dropped after `accBegin` ran and before `accEndNow` did. `body.out`'s shape is built from `accForwardedRaw`, which the gap-1 fix above now sets on every drop this host's own call sites reach, so this asymmetry no longer shows up in practice (it remains true only of the narrower state a unit test builds directly, not of a real drop). (Sub-plan C6c) adds `trigger.kind`/`trigger.basis`: one enum classifying what made the client send this request (retry/compaction/subagent_start/side_call/background/teammate/tool_result/user_prompt/mixed/continuation/other) plus one enum naming how the host knows it (structure/header/heuristic/other) — derived from the shape of the last SUBSTANTIVE message (role, whether its blocks are tool_result/text/media, two textual markers for "a background task finished" and "a teammate's message," both markers already read by the keep-alive's own wait-cause tracker, not new ones), the small per-thread history described above (the previous request's body hash, whether the thread ever had a tool declared, the previous response's stop_reason), and two facts the host already knew (`RequestMeta.Compaction`, `Thread.Parent`) — never the message text itself. **Fixed:** a trailing `role:"system"` entry (the Claude Agent SDK's own remaining-budget reminder, appended after every turn) used to BE the "last message," so trigger.kind read almost every tool-call turn as user_prompt; `BuildTriggerInput` now skips it the same way waitcause's own classifyWake already did (rossoctl/context-guru#1833/#1836). (Sub-plan C6d) fills `trigger.tool_results_by`/`.tool_errors`/`.tool_result_bytes`/`.parallel` (Anthropic only for `.tool_errors`, since Chat/Responses have no `is_error` field on a tool result — absent, not a false zero, on those two wires) and adds `tools.decl`: one entry per tool the client declared, in order, plus one more for each tool the host itself added that the client never declared (state `added`) — each entry's `id` is a one-way hash of the tool's real name and its input schema (never the schema itself, which never leaves the machine), its `kind` (builtin/mcp/custom/other), `bytes`, `state` (sent/deferred/removed/added — whether the host forwarded it, deferred it, dropped it, or added it) and `search` (whether it is a tool-search tool: the client's own, `agent.Client.IsToolSearch`; the host's own, `tooldefer.ClientSearchName`/`SearchName`+`SearchType`; or the Responses API's own native `tool_search` type — never a provider's unrelated web-search tool, which is a search of the web, not of a tool list); the tool's real `name` leaves in clear only when it is in the client's own built-in-tool allowlist (`agent.Client.IsBuiltinTool`, which reads `agent/claudecode.BuiltinTools`, the only such list any client package defines today) — an MCP tool (`mcp__<server>__<tool>`) or a custom tool's name is chosen by a user or an MCP server and never leaves in clear, by the events module's own design (anti-goal 1); `trigger.tool_results_by` and the tool-use-by-name map these share are keyed the same way, by the tool's hashed id rather than its name, for any non-allowlisted tool. A record dropped before `accEndNow` completed reads every client-declared tool's `state` as `sent` on the fail-open path, or against the real forwarded body on the other drop path (the gap-1 fix above now keeps `accForwardedRaw` accurate in both cases) — `sent` on the fail-open path is the honest fact (the client's original body, tools included, is what went upstream), not a guess. (Sub-plan C7) adds `body.in`/`body.out`'s own `<section>.tokens` (tools/system/messages) and one `tokens_basis` per copy — an estimate from this host's own tokenizer (`internal/tokens.Count`, the same one `tooldefer`'s deferral rule and the dashboard's own estimates use), counted over the identical section split `body.*.<section>.count`/`.bytes` already use (`accwire.For(raw).Sections`, not a second guess at the boundary); `tokens_basis` is always `estimate`, never `provider`, since this host makes no provider token-count call on the request path. An empty section (no tools declared, no system prompt) is a real 0, the same way its byte count already is; only a copy whose body was never captured leaves that copy's four fields absent — `body.out`'s on the drop path (`accForwardedRaw` was never set), both copies' on a request that never reaches `accBegin` at all (which sends no record either way). (Sub-plan C8) adds `resp.tool_use_by`: the response's own tool calls, counted by name, from the same best-effort read of the (possibly sniffed, not exhaustive) response bytes this record's `resp.stop_reason` already used — never the call's arguments or result, only which tool and how many times; a non-allowlisted tool's name is resolved to its hashed id by the events module itself (the same rule `tools.decl` and `trigger.tool_results_by` already follow), never left in clear here. **Fixed:** `resp.bytes` (always, the sniffer's own running byte total on a streamed response — never limited to its bounded head+tail window, since the sniffer counts every byte it is given and only RETAINS a window; the buffered body's own size otherwise) and `resp.blk.thinking` (the response's own thinking/redacted_thinking block count, from the same table `accountant/host/thinkcount` already keeps) now reach the wire too. `resp.blk.text` stays absent: counting text blocks by type needs a new, per-dialect read of the response's own content blocks, which nothing on the request path builds today — left for a later sub-plan. `accountant.ping` carries the ping's kind/outcome (kind: plain/manual/sweep_question/summary/sent/failed — **Fixed:** a ping cache_aware_summarizer substituted for used to read as `plain`; `KeepAliveReport.SummarySubstitute` now tags it `summary`, as a sweep-question substitute was already tagged `sweep_question`, so a query can split a component's own call cost by `cg.ping.kind` — rossoctl/context-guru#1785/#1790), its index in the window, latency, and cost (**Fixed:** `cost.currency` is `"usd"` only when the answering price's own unit is USD, `"other"` for any other operator-named currency — `BuildPing` now reads the price's own unit the way `accountant.request`'s `cost.currency` already did, Sub-plan C10, so a non-USD price table no longer mislabels a ping's cost — rossoctl/context-guru#1751, Sub-plan C11) when the cost is known (absent, not zero, when it is not). **Fixed:** a failed or timed-out ping now also carries `error_kind` (rossoctl/context-guru#1891/#1895) — an enum only (`upstream_timeout`/`rate_limited`/`overloaded`/`upstream_error`), derived from `cg.ping.outcome`, the upstream status and the timeout flag the same way `accountant.request`'s `resp.error_kind` already is, never the error text; absent on a sent or refused ping — no provider/model/client fields, since a ping reuses the request that opened its window. `accountant.signal` carries only the event/kind enums (e.g. `session_end`/`clear`) and the keeper's effect (`retired`/`recorded`) — no provider, model or client. (rossoctl/context-guru#1913) adds `model.key` to `accountant.request`: `RequestMeta.ModelKey`, filled by `accrec.ModelKey` (`accountant.ModelKeyOf`) from the same model id `model.requested` already sends in clear, so it carries no new data class — a gateway form (`aws/...`) and a dated form (`claude-sonnet-4-5-20250929`) of one model now reduce to the same key, never the raw id of a different model. Absent when the host gives no model id. (Sub-plan C9) adds `tokens.output` (always, straight off the provider's own usage) and `tokens.reasoning` (only when the provider itself reports a thinking-token count — most responses never do, so this is absent far more often than it is a real number, which is the honest answer E4 asks for, not a 0) to `accountant.request`. (Sub-plan C10) adds `cost.amount`/`.estimated`/`.source`/`.currency` — a figure computed from this host's own rate table, never a literal dollar amount read off the upstream provider's own response (so `cost.source` is always `"modelled"`, never `"gateway"`, by design); `cost.currency` is `"usd"` only when the answering price's own unit is USD, `"other"` for any other operator-named currency (the table's `currency:` key, e.g. EUR) — never a false `"usd"` label, plus `cost.provenance` (`"configured"` for an operator's own price file, `"authoritative"` for an operator-named price document, `"discovered"` for the public community catalog with no override — absent, not a guess, for a Pricer that states no source of its own). `cost.refused` stays unfilled: this host has no notion of refusing an absolute cost figure the way that field's enum describes, distinct from the accountant library's own `Withhold` gates on a *savings* figure. (Sub-plan C12, package `cgevents`) adds the CG engine group, `cg.*` (§6.9.1-§6.9.3): built off this engine's own request- and response-time state (`apply.Trace`, `components.Report`, `keepalive.Keeper`), never off message text. `cg.mode`/`.applied`/`.fallback_reason`/`.cache_aware`/`.preset`/`.tokens_before`/`.tokens_after`/`.frozen_tokens`/`.saved_gross`/`.saved_unique`/`.attempted_tokens`/`.restored_tokens`/`.compaction_point(_source)` are counts, enums and a size, the same kind of figure Sub-plan A/C already send elsewhere. `cg.components` is one map per component that ran this request (name, action, mutated, saved_gross/unique, duration_ms, first, gates) — sizes and a component NAME, never its input or output; the component names and presets that reach the wire here are real operator-registered ones (`components/registry.go`'s `Register`/`Names()`, `config/presetnames.go`'s `PresetNames()` — Sub-plan D's aggregation, which this PR wires into `cgevents`' own `Names` builder), where every earlier sub-plan above left every such field reading `other` for lack of an allowlist to check against. `cg.sweep.*`/`cg.defer.*` are the sweep's and tool deferral's own counts and enums (applied/referenced/reapplied counts, a warm-gate enum, list/load/search counts, a client-search-disabled enum, a probe enum) — again counts and enums, never a tool name, a sweep candidate's content or a deferred tool's schema. `cg.expand.*` (rossoctl/context-guru#1784) adds the expand tool's own call count and the tokens it restored, plus `cg.expand.by_origin`: at most one entry, the sweep's own registered operator name and the subset of those counts/first-expand flag it restored — never a marker's content or id, a count and a real, allowlisted operator name only; `cg.expand.mismatches` stays absent (this host's expand path never checks the restored bytes' hash). **Fixed:** a dashboard-off deployment used to leave `cg.expand.*` absent even on a request that did expand something, since the counters it read lived on the dashboard capture alone; `expandSinks` (`proxy.go`) now wires them onto the capture the accountant actually runs on in both modes, so a dashboard-off deployment now sends the same `cg.expand.*` group a dashboard-on one already did — a further behavior change, needing its own sign-off (see below). `cg.ka.*` is the keeper's own view of the wait starting now: a wait-cause enum, open background/teammate counts, whether the thread is held, the granted TTL, the planned/configured ping counts and prefix/body limits, the next wake offset, and (not held) a skip-reason enum. (rossoctl/context-guru#1909) `cg.ka.strategy` names the strategy in force when held: the host's own engine config strategy name (`config.Cache.Strategy`, reformatted to the enum-value shape, e.g. `strategy_1_ping`), or the keeper's own manager-strategy/campaign tag (`keepalive.Resolve`'s own doc comment) when one applies, which wins over the config name because it is the strategy the keeper actually acted on. Only the tag half stays NOT a closed enum: an operator-chosen label, not model or user content, but worth calling out separately from the rest of this metadata-level group because, unlike every other `cg.*` field, a tag's value is not drawn from a fixed, code-reviewed list and reads as `other` until a host-specific follow-up adds its own real names. (rossoctl/context-guru#1911) adds `time.tz_offset_min`: the host's own UTC offset in minutes, present only when the host can prove it runs on the user's own machine (a single-tenant, non-hosted proxy; `accrec.TZOffsetMin`'s own rule). A hosted or central deployment, which has no zone of its own user, leaves it absent — never a wrong 0. This is a rough location signal (a coarse timezone band), the first field on `accountant.request` that is not purely structural shape or a count; it previously reached only the dashboard's own row (`dash.Event.TZOffsetMin`, #1198) and now reaches the event stream too — a further behavior change, needing its own sign-off (see below). (rossoctl/context-guru#1912, PR A) fills `cache.host_phase` on `accountant.request`: one enum, `hot`/`cold`/`unknown`, this host's own cold-cache verdict (`apply.Trace.ColdCache`/`.ColdCacheKnown`, the same clock-and-TTL decision the sweep and the dashboard's cache-phase classifier already compute, mapped by the new `apply.HostCachePhase`) — never re-derived in the proxy, never message text. `unknown` on a new session, an evicted one, the first turn after a restart, a bypassed or non-cache-aware request, or OpenAI on either route, Chat Completions or Responses (its 30-minute lifetime is a guaranteed minimum there too, which can prove warmth but never prove coldness). A further behavior change (a field the schema has carried since accountant#150 but no host had ever filled now leaves the machine on every priced and unpriced request alike). Decided by: David Boaz, rossoctl/context-guru#1919 (2026-12-30). `cache.host_miss_reason` and `acct.estimate_held`, the group's other two fields, stay unfilled; a second PR (context-guru#1912, PR B) is proposed for the miss reason once its enum set is settled. (rossoctl/context-guru#1926) adds `model.context_window`/`.context_window_exact`: the model's context window in tokens, from the library's own window resolution for this request (`apply.Trace.Limits`, the same figure `accBegin`'s own `RequestMeta.Window` already reads via `Limits.ForAccountant()`), filled by `cgevents.SetContextWindow`. `.context_window` is a token count and `.context_window_exact` says whether it came from the model catalogue (true) or a guess (false); both stay absent, never a fabricated 0/false, when the window is unknown. None of the three records carries message text, tool output or a user name. All three still deliberately leave some of `HostFacts`/`PingHostFields` unfilled (route dialect/host-hash, resp.blk.text, cost.refused, limits, cache.host_miss_reason/acct.estimate_held, ops-host, plugins on the request; refuse_reason/scheduled_offset_ms/prefix_tokens/projected_cost on the ping — a refusal decision has no call site at all yet, so `cg.ping.outcome: refused` is never produced) and the operations list empty — a later sub-plan fills those; this row needs revisiting again when it does. The `thread.parent`/`project_hash` fill on `accountant.ping` (rossoctl/context-guru#1915, producer PR): a further behavior change — `accountant.ping` now also carries the SAME `thread.parent` and `project_hash` the request that established the kept-alive entry carries on its own `accountant.request` record, where before this fix a ping carried neither (`ping_events` had no column for either, context-guru#1915's own finding). The raw values are `keepalive.Record.ParentThread` (the SAME `capture.inherits`/`capture.hasInherit` value `proxy/eventsemit.go`'s `emitEvent` hashes for the request) and `keepalive.Record.Project` (the SAME raw project `accrec.CallEvent.Project` carries, #1859), carried on the kept-alive entry (`kaEntry.parentThread`/`.project`) from the request that opened it through to every ping report of that entry (sent, failed, timed out, refused, manual, and a sweep/summary substitute) — `accrec.BuildPing` then fills `events.Ping.ParentThreadID` and `IdentityFacts.ProjectHash`, which the accountant module hashes the same way it already hashes a request's own `thread.parent`/`project_hash` (rossoctl/accountant, `events.Ping.ParentThreadID`/`IdentityFacts.ProjectHash`, already shipped). Either value is absent, never a guess, when the request that opened the entry had none. To turn it off, turn off the events stream (`events.enabled: false`) — there is no narrower switch, the same as every other identity field this row already lists.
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
Sub-plan C4's record for every opened request, unpriced ones too (rossoctl/context-guru#1710):
David Amid, rossoctl/context-guru#1710 (2026-12-14). An unpriced, rejected or upstream-failed
request now also leaves the machine, carrying its status and (when known) `resp.error_kind`.
Sub-plan C5 (rossoctl/context-guru#1718) adds two more fields to that same record,
`resp.stop_reason` and `resp.sse_buffered` — also new data leaving the machine, also needing its
own sign-off. Sub-plan C6a (rossoctl/context-guru#1720) adds the body-shape counts described above
(per-section count/bytes/media_bytes/max_bytes, the breakpoint list, prefix_at_breakpoints,
common_prefix) for both `body.in` and `body.out` — sizes and structural shape only, never message
text or tool output — a further behavior change, needing its own sign-off. Sub-plan C6b
(rossoctl/context-guru#1724) adds the message-shape breakdown described above (messages by role,
content blocks by type, image/document blocks by source, tool-result sizes) — also counts and
sizes only, never message text or tool output — a further behavior change, needing its own
sign-off. Sub-plan C6c
(rossoctl/context-guru#1727) adds `trigger.kind`/`trigger.basis` described above — one enum
classifying why the client sent this request, derived from message shape and a small amount of
new per-thread history, never message text — a further behavior change, needing its own sign-off.
Sub-plan C6d (rossoctl/context-guru#1730) adds `tools.decl` and fills `trigger`'s own tool-keyed
fields described above — a tool's id (a hash of its name and schema, never the schema itself) and
its kind/state/bytes/search always leave the machine, but its name only when it is in the client's
own built-in allowlist (an MCP or custom tool's name is chosen by a user or server and never leaves
in clear) — a further behavior change, needing its own sign-off. Sub-plan C7 (rossoctl/context-guru#1744)
adds each body's own per-section token estimate and `tokens_basis`, described above — a further
behavior change (one more derived figure leaves the machine, never the text it was counted from),
needing its own sign-off. Sub-plan C8 (rossoctl/context-guru#1745) adds `resp.tool_use_by`,
described above — a further behavior change (which tool the response called, and how many times,
now leaves the machine for every record; the tool's name only when it is already allowlisted
elsewhere on the same record), needing its own sign-off. Sub-plan C9
(rossoctl/context-guru#1746) adds `tokens.output`/`tokens.reasoning`, described above — a
further behavior change (the response's own output and reasoning token counts now leave the
machine, numbers only, never any text), needing its own sign-off. Sub-plan C10
(rossoctl/context-guru#1747) adds `cost.amount`/`.estimated`/`.source`/`.provenance`/
`.currency`, described above — a further behavior change (an estimated cost figure for every
priced request now leaves the machine, in the answering price's own unit — "usd" unless an
operator's own price file names another currency — computed from this host's own rate table,
never a figure read off the provider's own response), needing its own sign-off. The same PR's
round-2 fixes are each their own behavior change too: a record dropped before `accEndNow`
completed now carries real `body.in`/`body.out` counts instead of a false zero (so previously-sent
data that read as "empty" now reads as what it really was, on the one path this could happen),
and `resp.bytes`/`resp.blk.thinking` — a documented gap until now — also leave the machine.
Sub-plan C12 (rossoctl/context-guru#1780), package `cgevents`, adds the CG engine group,
`cg.*`, described above — a further behavior change (component names, per-component savings, the
preset, the sweep's and tool deferral's own counts/enums, and the keeper's wait-cause/held/
strategy-tag/skip-reason facts now leave the machine; real operator-registered component and
preset names reach the wire for the first time, where every earlier sub-plan's own such field
read `other` for lack of an allowlist), needing its own sign-off. David Boaz (the repo owner)
gave verbal approval for this real `cg.*` emission, and for real operator/component/preset names
replacing the earlier "other"-only answer, in the session that produced rossoctl/context-guru#1780
(2026-12-20). `cg.expand.*` (rossoctl/context-guru#1784), added to the same PR after that
approval, is its own behavior change (the expand tool's call/token counts and a by-origin
breakdown now leave the machine too, with the dashboard-off gap noted above); David Boaz gave
verbal approval for it, in the same session, on 2026-12-21. Closing the dashboard-off gap
(rossoctl/context-guru#1812) is a further behavior change on top of that approval: a dashboard-off
deployment now sends `cg.expand.*` where it sent nothing before. **Awaiting its own sign-off —
decided-by not yet recorded.**

`time.tz_offset_min` (rossoctl/context-guru#1911) is a further behavior change: a rough location
signal (a coarse timezone band), the first non-structural field on `accountant.request`, now leaves
the machine for a local, single-tenant proxy. It was already in the accountant `events` module's
spec and already stored in the dashboard's own row (#1198); this PR only makes the event stream
agree with that row. Decided by: David Boaz, rossoctl/context-guru#1911 (2026-12-31): send the
offset only from a local, single-tenant proxy; a hosted proxy sends nothing.

The storage side (`deploy/events-collector/`, accountant#150 Phase 4, rossoctl/context-guru#1748,
2026-12-16): the records above now have somewhere to land. One shared OTel Collector enforces the
§7 E3 allowlist (authentication is off, the same choice `deploy/central/`'s metrics push made --
see `deploy/events-collector/README.md`, "Authentication is off"), then writes into ClickHouse's
`otel_logs` landing table
(7-day TTL) and 4 typed tables built from it by materialized view, with a 180-day default retention.
Researchers query only the curated views (`requests`, `pings`, `signals`, etc.), never `otel_logs`
or the typed tables directly, through a read-only account with a query quota. No new field leaves
the machine that this row did not already describe; this entry only records where the same fields
are kept and for how long.

The committed dashboard and its download link (`deploy/events-collector/grafana/`,
`download-event.py`, rossoctl/context-guru#1776, 2026-12-17) are two new internal READ paths onto
this same already-described data, not a new field leaving a client machine — `kind: metadata` and
the `off`/`metadata_only`/`everything` lines above are unchanged. The dashboard's own ClickHouse
account (`grafana`, role `events_grafana`) reaches the same curated views a human researcher's
own account does, nothing more. The download link's own account (`events_download`) is the one
place besides the collector itself that reads `otel_logs`'s raw attributes, reachable only by
whoever already holds a specific `event_id` — this row's own description of what each field is
and when it leaves the machine still applies; only where it can now be READ, inside this stack,
has grown by these two accounts.

The "sessions" and "traffic mix" dashboards, and the `stats`, `machine_traffic_mix` and
`component_mix` curated views behind them (`deploy/events-collector/grafana/`,
`deploy/events-collector/clickhouse/006_curated_views.sql`, rossoctl/context-guru#1832): more new
internal READ paths onto this same already-described data, not a new field leaving a client
machine. `machine_traffic_mix` and `component_mix` aggregate `requests`/`request_events` columns
this row already covers (`pipeline_share`, `trigger_kind`, `cache_phase`, `reliable`, `x_str`,
`cg_components`, body-shape counts); no new field is read from `otel_logs` or a typed table to
build them. `stats` is a new curated view over `stats_events` (the Sub-plan A record this row
already describes) — before this PR, `stats_events` had no curated view, and
`events_researcher`/`events_grafana` had no grant on it; this PR adds that grant, so a researcher
and the dashboard can now read a table they could not read before, but every field in it is
already described above. The dashboard account (`grafana`, role `events_grafana`) still reaches
only curated views, nothing more.

The nested `acct.ops` and `body.out` columns (`deploy/events-collector/clickhouse/`,
rossoctl/context-guru#1852, 2026-12-28): a change in how long some fields are kept, not a new field
that leaves a machine. Before, the typed table had no column for `body.out.breakpoints`,
`body.out.prefix_at_breakpoints` or the token tiers of a spend op's call, and it read the nested
`call.*`, `size_before.*`, `size_after.*` and `at.*` members of `acct.ops` as NULL. So these fields
were kept only in `otel_logs`, for 7 days. Now `request_events` keeps them for its 180-day default.
The migration also adds the `prefix_at_messages` column (#1842) to a running server. All the
fields are positions, TTLs, keyed hashes, model ids and counts, and this row already describes each
of them. `kind: metadata` and the `off`/`metadata_only`/`everything` lines above are unchanged.
Decided by: David Boaz, rossoctl/context-guru#1852 (2026-12-28).

The `call_events` table and the `calls` view (`deploy/events-collector/clickhouse/`,
rossoctl/context-guru#1844 Phase 4): a change in how long some fields are kept, not a new field
that leaves a machine. Before, no typed table read `accountant.call`, so its `call.*` and
`call.keepalive.*` fields were kept only in `otel_logs`, for 7 days. Now `call_events` keeps them
for its 180-day default (`CALL_EVENTS_RETENTION_DAYS`). A keep-alive sent as `accountant.call` also
gets a `ping_events` row, as a ping does. `request_events.acct_ops` now keeps `call.id`,
`call.reason` and `applied_call` too. The new `calls` view (one row for each host call) gets the
same researcher and dashboard grant as the other views. All the fields are keyed hashes, fixed
classes, model ids, counts, times and costs, and this row already describes each of them.
`kind: metadata` and the `off`/`metadata_only`/`everything` lines above are unchanged. Decided by:
David Boaz, rossoctl/context-guru#1876 (2026-12-29).

The 5 `resp_error_*` columns on `request_events` (`deploy/events-collector/clickhouse/`,
rossoctl/context-guru#1914): a change in how long some fields are kept, not a new field that
leaves a machine. This row did not name the request-side `resp.error.*` group before, only
`resp.error_kind` above. The 5 fields are `resp.error.provider_type` (an enum), `resp.error.class`
(a fixed error class), and 3 token counts, `resp.error.prompt_tokens`, `resp.error.max_tokens` and
`resp.error.limit_tokens`. They are already on the wire: Cortex sets them on the
`accountant.request` record, and the context-guru proxy sets the same error facts on
`accountant.call` records only, which `call_events` already stores (#1876). Before this PR,
`request_events` had no column for them, so they were kept only in `otel_logs`, for 7 days. Now
`request_events` keeps them for its 180-day default. All 5 fields are an enum, a fixed class and
counts, and this row already covers that kind of field. `kind: metadata` and the
`off`/`metadata_only`/`everything` lines above are unchanged. Decided by: David Boaz,
rossoctl/context-guru#1914 (2026-12-31).

The `cg.ping.kind` fix (rossoctl/context-guru#1785, #1790, 2026-12-21): a behavior change for one
edge case — a ping `cache_aware_summarizer`'s own committed call substituted for used to read as
`plain`; it now reads `summary`, the value the schema already allowed but no code path set. No new
field leaves the machine, and no pricing, caching or dispatch decision changes; only which already-
documented enum value an existing field carries for this one case. Decided by: David Boaz,
rossoctl/context-guru#1790 (2026-12-21).

The `cg.ping.currency` fix (rossoctl/context-guru#1751, 2026-12-23): a behavior change for one edge
case — a ping priced from an operator's non-USD `MODEL_PRICES` table (its `currency:` key, e.g.
EUR) used to have its cost read `cost.currency: "usd"` always; it now reads `"other"` for any
non-USD table, `"usd"` only when the table really is USD, mirroring the fix Sub-plan C10 already
shipped for `accountant.request`'s `cost.currency` (#1747). No new field leaves the machine, and no
pricing, caching or dispatch decision changes; only which already-documented enum value an existing
field carries for this one case. Decided by: David Boaz, rossoctl/context-guru#1813 (2026-12-23).

The attribute count limit fix (rossoctl/context-guru#1816, 2026-12-23): a behavior change in what
leaves the machine. The OTel logs SDK kept at most 128 attributes per record by default and dropped
the rest with no error. An `accountant.request` record carries more, so every field encoded after
the 128th never left the machine: most of `cg.ka.*` (only `wait_cause`, `open_background` and
`open_teammate` arrived) and all of `cg.expand.*`. The events `LoggerProvider` now sets no
attribute count limit, so the whole record leaves (141-150 attributes in a live sample). No new
field is added: every field that now arrives is already described above and was already approved
(Sub-plan C12, #1784). The collector's allowlist still bounds what is stored. Side effect: the
`OTEL_LOGRECORD_ATTRIBUTE_COUNT_LIMIT` environment variable no longer lowers the limit, because
the option wins over it. No attribute value-length limit is set, and the SDK default is no limit, so no value is truncated.
To turn it off, turn off the events stream (`events.enabled: false`). Decided by: David Boaz,
rossoctl/context-guru#1816 (2026-12-23).

`prefix_at_messages` (rossoctl/context-guru#1838, accountant#243): a further behavior change — a
new field can now leave the machine when the operator turns it on. The accountant module's new
`events.WithPrefixAtMessages()` option makes `Emitter.Request` emit `body.out.prefix_at_messages`:
one keyed one-way hash plus a cumulative byte count, per message position in the forwarded body
only, never on `body.in` and never on a denied response. It is off by default, both in the
accountant option and in this proxy's own new config key, `events.prefix_at_messages`. To turn it
off, leave that key at its default, `false`. Decided by: David Boaz, rossoctl/context-guru#1838
(2026-12-27).

Host model calls (rossoctl/context-guru#1844 Phase 2b, on top of #1859's `accountant.call` events): a
further behavior change in what leaves the machine. Decided by: David Boaz, #1870 (2026-12-28),
https://github.com/rossoctl/context-guru/pull/1870#issuecomment-8150058133.

- `accountant.request` now carries the spend of each model call that a component made during the
  request (`acct.ops[]` spend operations with `call.id`, `call.reason`, the token tiers and the cost),
  and the spend of each billed late call that the request took and that no hook booked, as a detached
  spend. Each `call.id` equals the `call.id` of the call's own event.
- A late call's `accountant.call` event goes out when the call ends (the proxy's record hook), not at the
  session's next request (#1859), so a session with no next request loses no call. A call that failed
  and billed nothing also has its event.
- A ping the keeper decides not to send (a tripped route, a dead credential, no free slot, no ping
  body) now goes out with outcome `refused` and its reason.
- New config key `events.keepalive_calls` (off by default) sends each keep-alive as `accountant.call`
  with reason `keepalive` instead of `accountant.ping`.

All fields are ids, counts, times and fixed classes. To turn it off, turn off the events stream
(`events.enabled: false`).

The "no replay event" fix and the keep-alive `call.id` fix (rossoctl/context-guru#1878,
2026-12-29): a change in which record carries a ping-committed call's spend and id, not a new
field. A keep-alive ping that commits a sweep question or a cache_aware_summarizer substitute
(`ModelCall.BilledElsewhere`) used to also get a costless `accountant.call` event when the next
request replayed its deferred record; that replay event is now skipped, so the call's cost and id
are carried only by the ping's own row. With `events.keepalive_calls` on, that row's own
`accountant.call` event (the deprecated `accountant.ping` conversion) now also carries `call.id`
for a committed cache_aware_summarizer substitute (`events.Ping.CallID`, accountant#254), so
`acct.ops[].applied_call` still names an id some event holds. No new field leaves the machine
either way; `kind: metadata` and the `off`/`metadata_only`/`everything` lines above are unchanged.
Decided by: David Boaz, rossoctl/context-guru#1878 (2026-12-29).

The `cg.ping.error_kind` fix (rossoctl/context-guru#1891, #1895): a further behavior change — a new
field can now leave the machine. `cg.ping.error_kind` (and `call.error_kind` on a converted ping)
is now sent on a failed or timed-out ping, where it used to stay absent even though `cg.ping.
outcome` already read `failed`. It is an enum only — `upstream_timeout`, `rate_limited`,
`overloaded` or `upstream_error` — never the error text, derived from the outcome, the upstream
status and the timeout flag, the same rule `accountant.request`'s `resp.error_kind` already uses.
No new data class. To turn it off, turn off the events stream (`events.enabled: false`). Decided
by: David Boaz, 2026-12-30.

The accountant v0.32.0 bump (rossoctl/context-guru#1899, 2026-12-30): a cadence change for
`accountant.stats`, not a new field. accountant v0.32.0 (accountant#256) makes `events.New` start
a stats ticker at 60 s by default; this repo's only call site (`eventsexport.go`) passes no
`WithStatsInterval`, so it now gets that default. `accountant.stats` goes out every 60 s, plus one
final record at shutdown, instead of only at shutdown. The record's own fields are unchanged
(counts and totals only, no new field), and `kind: metadata` and the `off`/`metadata_only`/
`everything` lines above are unchanged. There is no switch in this repo; turning the ticker off
needs a code change in accountant itself. Decided by: David Boaz, rossoctl/context-guru#1899
(2026-12-30).

The `cg.ping.summary_refresh` / `call.keepalive.summary_refresh` field (rossoctl/context-guru#1910,
accountant#261, 2026-12-31): a further behavior change — a new field can now leave the machine.
It reports the keeper's own refresh decision for a keep-alive ping that already has a `pre_expiry`
summary reserve from `cache_aware_summarizer`: `paid` when the expected saving on the new material
covered the extra cost of growing the reserve, so a summary call replaced the ping
(`keepalive/substitute.go`'s `fireSummarySubstitute`); `not_worth_it` when it did not, so an
ordinary ping went out instead — or, for the same ping and the same decision, a committed
sweep-question row, when no summary/sweep preference is registered and the sweep question is then
tried on that same attempt and succeeds. Absent when the ping was never a refresh
decision at all — no candidate registered, or no existing reserve to refresh (a session's first
reserve has nothing prior to compare against). It is a closed enum only, never content, moved here
from the request's own `cg.summary.refresh` (dropped from `events.SummaryFacts`, accountant#261),
because the decision is made for one ping, not the request that opened its window. ClickHouse
keeps it in the new `ping_events.cg_ping_summary_refresh` column, filled from both event forms;
`request_events.cg_summary_refresh` is unchanged, kept only for a row written before this move. To
turn it off, turn off the events stream (`events.enabled: false`). Decided by: David Boaz,
rossoctl/context-guru#1923 (2026-12-31).

The `thread_kind` extra (rossoctl/context-guru#1916): a further behavior change — a new field can
now leave the machine. `accountant.request`, `accountant.call` and `accountant.ping`/the keep-alive
form of `accountant.call` now carry one more §6.12 extra, `x.context-guru.thread_kind`: an enum,
`main`/`agent`/`prefix`, naming which of this engine's 3 thread kinds the record's thread is — the
session's first thread, a thread the client's agent named with its own header (a subagent or an
agent-team teammate), or a thread this engine told apart from the rest by prefix continuity alone
(a fork, a rewind, or a side request). It carries no new identity: the value is derived from the
SAME thread id (`thread.Resolve`'s own `Result.ID`) every record already sends hashed as
`thread.id`, read once more in clear, as a 3-value enum, never the id itself. `cgevents.ThreadKind`
builds the value; `cgevents.ThreadKindExtra` declares it. To turn it off, turn off the events
stream (`events.enabled: false`); there is no narrower switch, since the extra travels alongside
every other field a request/call/ping record already carries. Decided by: David Boaz,
rossoctl/context-guru#1927 (2026-12-31),
https://github.com/rossoctl/context-guru/pull/1927#issuecomment-8248071446.

`cache.host_miss_reason` (rossoctl/context-guru#1912, PR B of the issue's plan): a further
behavior change — a new field can now leave the machine, on the dashboard-on path only. It is
this host's own label for a cache miss (an enum: `cold_start`/`ttl_expiry`/`prefix_change`/
`unknown`), the dashboard's own `cachecause.Attribute` verdict (previously stored only in the
dashboard's local database, `cache_miss_reason`), now also sent on `accountant.request`'s `cache.*`
group. A hit sends no attribute at all (`cachecause.CacheHit` maps to "", and the events module
skips an empty H field, E4), so this never reports a bust for a cache that was never missed. With
the dashboard off, or when the dashboard-on attribution never ran (a fail-open panic), the field
is absent, never a guess. No message text, tool output or free string; only one of the four fixed
labels above. To turn it off, turn off the dashboard-on path's own attribution, or turn off the
events stream (`events.enabled: false`). Enum values chosen by David Boaz on #1912 (2026-12-30).
Decided by: David Boaz, rossoctl/context-guru#1922 (2026-12-30).

`cache.host_miss_reason` WITH NO DASHBOARD (rossoctl/context-guru#1912, work item 2 of the
issue's plan): **awaiting its own sign-off, a further behavior change on top of the one above.**
A dashboard-off proxy now sends this same field too; before this PR it stayed absent on that path
(see the paragraph above: "With the dashboard off ... the field is absent"). The label comes from
the SAME verdict function (`cachecause.Attribute`) the dashboard-on path uses, fed by a new,
smaller, shared per-thread history (`cachecause.History`, `proxy/accountant_wire.go`
`attributeHostMissReason`) instead of `dash.Recorder`. It reads no tool declaration digest and no
system-prompt hash on this path (no `dash.Inventory` without a dashboard), so it can name
`cold_start`/`ttl_expiry`/`bypass_flip`/`concurrent`-driven `prefix_change`/`unknown`, but never a
`tools_changed`/`system_changed` prefix change — those read as `unknown` instead, never a wrong
label. A process restart clears this new history like any in-memory map, so the first request of
an old thread after a restart reads `cold_start`, not a guess at the provider's own cache state.
Same four labels, same hit rule (no attribute), no message text, tool output or free string. To
turn it off, turn off this path's own attribution, or turn off the events stream
(`events.enabled: false`). Decided by: awaiting its own sign-off.

The `user_hash` fill (rossoctl/context-guru#1908, owner decision "option 2"): a further behavior
change — a new identity fact now leaves the machine, where before this fix it never did. `user_hash`
(§5/§6.2) is a keyed one-way hash (`id_hash("user", ...)`, the accountant module's own hashing, never
this repo's) of the PERSON a request names, on all three of `accountant.request`, `accountant.ping`
and `accountant.call`. The raw value is `session.UserKey` of the client's own `metadata.user_id`
(`agent.Client.UserID`, wrapped once as `accrec.RawUserKey` so every call site shares it): the account
id when the client states one (`a:<uuid>`), **else the device id (`d:<id>`)**, else the older flat
form's account part (`l:...`), else absent. The accountant spec (rossoctl/accountant#260, merged)
names this order; the device-id fallback is there because real (API-key-billed) Claude Code
traffic sends an empty `account_uuid`, so an account-only rule would leave `user_hash` absent on
almost every request (the issue's own finding: 0 of 8,476+ rows in a 24 h window carried it). The
device-id fallback's own cost: one person on two machines now counts as two `user_hash` values,
not one. The raw key never leaves memory; the accountant module hashes it before any record is
built. To turn it off, turn off the events stream (`events.enabled: false`) — there is no
narrower switch, the same as every other identity field this row already lists. The rule choice
(option 2, over the spec's earlier account-only reading) is recorded at
https://github.com/rossoctl/context-guru/issues/1908#issuecomment-8227199583. Decided by: David
Boaz, rossoctl/context-guru#1920 (2026-12-31).

The `model.context_window`/`.context_window_exact` fields (rossoctl/context-guru#1913, PR #1926): a
further behavior change — a new field can now leave the machine. The proxy's own resolved context
window (`apply.Trace.Limits.Window`/`.WindowExact`, the same figure `accBegin`'s own
`RequestMeta.Window` already reads) now reaches `accountant.request` as `model.context_window` (a
token count) and `model.context_window_exact` (whether it came from the model catalogue or a
guess), filled by `cgevents.SetContextWindow`. Both stay absent when the window is unknown (0),
never a fabricated 0/false. No message text, and no new data class beyond a number and a bool. To
turn it off, turn off the events stream (`events.enabled: false`). Decided by: David Boaz,
rossoctl/context-guru#1926 (2026-12-31).

`model.key` on `accountant.request` (rossoctl/context-guru#1913): a new field leaves the machine
in clear, the same data class `model.requested` already sends. `ModelKeyOf` lowercases the id and
strips a `[1m]` mark, a gateway or vendor prefix, `anthropic.`, a `-vN[:M]` suffix and a
`-YYYYMMDD` date, so `model.key` can carry less of the model id's own spelling than
`model.requested` does today, even though both name the same model and neither carries user
content. To turn it off, turn off the events stream (`events.enabled: false`); there is no
narrower switch. Decided by: David Boaz, rossoctl/context-guru#1929 (2026-12-31).

The 4 identity columns on `ping_events` (`deploy/events-collector/clickhouse/`,
rossoctl/context-guru#1915, PR A of the issue's plan): a change in how long some fields are kept,
not a new field that leaves a machine. `tenant_hash`, `user_hash`, `project_hash` and
`thread_parent` (§6.2) are the same keyed one-way hashes this row already describes for
`request_events` and `call_events`. Before this PR, `ping_events` had no column for any of the
four, so a ping that carried one on the wire kept it only in `otel_logs`, for 7 days. Now
`ping_events` keeps it for its 180-day default, the same as the other two typed tables, once a
producer sends it. No producer sends any of the four on a ping today (the issue's own 7-day
finding: 0 of 2,189 real pings carried `tenant_hash` or `thread.parent`); a separate proxy PR
(PR B of the same issue) starts sending `thread_parent`. `kind: metadata` and the
`off`/`metadata_only`/`everything` lines above are unchanged. Decided by: David Boaz,
rossoctl/context-guru#1930 (2026-12-31).

The `thread.parent`/`project_hash` fill on `accountant.ping` (rossoctl/context-guru#1915, the
producer half of the issue's plan; PR A does the matching ClickHouse column/materialized-view
work). `accountant.ping` now carries the same two identity facts its parent `accountant.request`
already carries, by reading them off the request that established the kept-alive entry
(`keepalive.Record.ParentThread`/`.Project`, carried on the entry and threaded through every
report `components.KeepAliveReport` builds). **This is a behavior change needing a human
developer's sign-off before merge** (see `CLAUDE.md`'s "No behavior change for an edge case
without a human developer's permission"). Decided by: David Boaz, rossoctl/context-guru#1931 (2026-12-31).
