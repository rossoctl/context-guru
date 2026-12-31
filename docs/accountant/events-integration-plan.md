# Events integration plan

Plan for wiring `accountant/events` (see accountant's `docs/events/events.md`, and
`docs/events/implementation-plan.md`, Phase 3) into context-guru. `go.mod` pins
`github.com/rossoctl/accountant v0.19.0`, which carries the `events` module. Sub-plans A and B are
merged; Sub-plan C is underway, split into stacked PRs (C1-C10 built, C11-C12 scoped below but not
started); Sub-plan D has not started.

## Pre-existing assets this plan reuses

- OTel deps are already in `go.mod`: `go.opentelemetry.io/otel` v1.47.0, `/sdk`, `/trace`,
  `otlptrace/otlptracehttp`, `/otel/log` (indirect), `/otel/metric` + `/sdk/metric`. The OTLP/HTTP
  **logs** exporter submodule (`otlploghttp`) is likely the only new dependency needed.
- `proxy/recexport.go` (build tag `cg_record`) and `proxyapp/metricspush/metricspush.go` are both
  working `Start/Shutdown`-shaped OTel provider builders against an OTLP/HTTP endpoint with a
  bearer token and resource attributes. The new `events` package's `LoggerProvider` builder
  should mirror `metricspush.go`'s shape closely.
- `proxyapp/metricspush.MachineID(path)` (`proxyapp/metricspush/machineid.go:19`) already is the
  "persist on first start" behavior this plan needs: it makes a random 32-hex-digit id once,
  keeps it on disk, and reads it back on later starts. `proxyapp/metricspush.go:50-54` (not
  `proxyapp/metricspush/metricspush.go`, which only reads the resulting `Config.Machine`) already
  calls it and feeds the result into `service.instance.id` — the proxy generates this id itself
  at first start; it is not installer-supplied. `NewProducer` in accountant's `events` module
  takes a 32-hex-character id, exactly `MachineID`'s format, so the events producer id can reuse
  `MachineID` directly instead of a new mechanism.

## Sub-plan A — config, persisted instance id, LoggerProvider/Emitter scaffold, shutdown hook

**Merged**, context-guru PR #1623 (2026-12-03, 4 review rounds, approved with zero findings on the
last).

- [x] `config/config.go`: `Events EventsConfig` (`Enabled`, `Endpoint`, `Token`, `HashKeyFile`,
      `HashKeyID`), validated the same way `CacheConfig.validate()` is.
- [x] A persisted `service.instance.id`, reusing `proxyapp/metricspush.MachineID(path)`.
- [x] `proxyapp/eventsexport`: `LoggerProvider` + OTLP/HTTP logs exporter +
      `events.NewProducer`/`ResourceAttributes`, builds the `events.Emitter`. A no-op when
      `Events.Enabled` is false.
- [x] `proxyapp/main_run.go`: `stopEventsStream(stopEvents)` in the deferred-shutdown chain,
      alongside `stopMetrics`/`traceRec.Close()`. `Emitter.Close()` runs inside it, so the final
      `accountant.stats` snapshot is written before the provider shuts down.

## Sub-plan B — timing points

**Merged**, context-guru PR #1628 (2026-12-03, 4 review rounds; round 3 caught 2 real bugs, both
fixed; round 4 approved with zero findings).

- [x] `proxy/reqtiming.go`: a per-request timing struct (`reqTiming`) carrying t0, last-request-
      byte, forward, connect, first-byte, first-token, end.
- [x] The forward/connect/first-token capture points on the request path in `proxy/proxy.go`.
- [x] `predictive.go`'s `pc.pending[tk]` extended with the previous forwarded body's t0/end
      (`prevThreadTiming`/`lastResolved`), for the §6.4 timing-gap fields.

Emitted nothing on its own: `capture.timing`/`prevThreadTiming` are the seam Sub-plan C reads.
events.md §6.4 later clarified that the gap fields (`gap_prev_start_ms`/`gap_prev_end_ms`) are
computed by a downstream SQL view from stored records, never sent on the wire — so
`prevThreadTiming`/`lastResolved` has no reader in Sub-plan C and currently sits unused. Worth a
decision (keep for a future view-side consumer, or remove) once C is done.

## Sub-plan C — HostFacts fill, Ping, Signal

Split into stacked PRs rather than one, to keep each review small (C1-C10 built, C11-C12 scoped
below but not started):

- [x] **C1 — wiring** (rossoctl/context-guru#1707, approved round 1, zero findings, no behavior
      change). Threads `events.Emitter` through `proxy.Options`/`capture`/the lean
      `accCapture`, with no caller yet.
- [x] **C2 — `accountant.request`, priced only** (rossoctl/context-guru#1708, approved round 2).
      `accrec.BuildHostFacts` (new `accrec/eventfacts.go`) fills `Identity.Tenant/Project`,
      `Route.Provider/Model/ClientName/Version`, the full `Timing` group (exact §6.4 anchor
      pairs) and `Response.Status`. Called from `proxy/eventsemit.go`'s `emitEvent`, from
      `accCompute`'s `AfterCompute` hook — so only a request that reached a figure sent a record.
      By CLAUDE.md's Cortex test, the mapping lives in `accrec`, not `proxy/`. Since #1844
      Phase 2a it lives in the accountant: `proxy/eventsemit.go` calls `events.BuildHostFacts`
      (W6.9), and `accrec/eventfacts.go` is gone.
- [x] **C3 — `accountant.ping`/`accountant.signal`** (rossoctl/context-guru#1709, approved round
      2). `accrec.BuildPing` (`accrec/eventping.go`) from the `KeepAlivePing(KeepAliveReport)`
      sink (`eventsKeepAliveSink`, tee'd into `metrics.Tee` in `main_run.go`). `accrec.BuildSignal`
      (`accrec/eventsignal.go`) from `POST /signal` (`proxy/clientsignal.go`), mapping the
      client hook's own wire names to §6.13's lowercase enum (round-1 finding on this PR: the
      enum was never mapped, so every signal read as `other`/`other`).
- [x] **C4 — `accountant.request` for every opened request** (rossoctl/context-guru#1710).
      Closes a gap found reviewing C1-C3 against the plan: C2 sent a record only when the
      request was priced, so an upstream failure, a rejected status, a multi-round request, or a
      record dropped after a pipeline panic sent nothing — contrary to events.md's "one record per
      request" and the data-dependence row's own claim. (A request a gate refuses never reaches
      `accBegin`, so it sends no record either way, same as before C4 — round-1 review on #1710
      caught an earlier draft of this note overclaiming that case.) `emitEvent`
      now runs once from each of the two places a request ends (`finish`/`finishAccountant`,
      guarded by a new `evSent` flag so only one fires), after `accCompute`, sending a record with
      no `Result`/no `Usage` (E4) when the request has neither. A new `accrec.UpstreamErrorKind`/
      `StatusErrorKind` (`accrec/eventerror.go`) fills `resp.error_kind` from a transport failure
      or from 429/529, never from the error text. Since #1844 Phase 2a the accountant owns this
      rule (`events.FailureOf`, `events.ErrorKind`), and `accrec/eventerror.go` is gone.
  - [ ] `POST /tool-search` (`toolSearchSignal`) sends no signal: §6.13's `signal.event` enum has
        no value that fits it (not in scope; left out deliberately, not an oversight).
  - [x] A refused ping is sent with `outcome: refused` (#1844 Phase 2b). The keeper reports a due
        ping it does not send through `components.KeepAliveRefusalEmitter`: a tripped route
        (`route_breaker`), a dead credential (`dead_credential`), no free slot under the tenant's
        limits or no ping body (`other`). Refusals at record time (too large, not opted in) are not
        sent: no ping was due yet.
  - [ ] `Client`/`Forwarded` body fingerprints, `ClientBP`/`ForwardBP`, `Ops`, request structure,
        trigger, tool declarations, response blocks, cost, cache-host, ops-host, the CG
        engine group and plugins are still unfilled on `HostFacts` — left for a later sub-plan.
        (`resp.stop_reason` was filled by C5, below.)
  - [ ] `Emitter.ForgetThread` is never called; the emitter's own per-thread LRU cap bounds memory,
        so this is a minor, not urgent, follow-up.

- [x] **C5 — `resp.stop_reason`/`resp.sse_buffered`** (rossoctl/context-guru#1718). Two more §6.6
      fields, both already sitting on data the request path tracks for other reasons:
      `usage.StopReason` (the provider's own raw terminal-reason text, already read for the
      dashboard row and `waitcause`) and `capture.sseBuffered` (already read for the dashboard
      row, `observeSSE`). New `accrec.StopReasonKind(wire, raw)` (`accrec/eventresponse.go`) maps
      each dialect's own vocabulary onto §6.6's enum: Anthropic Messages (and Bedrock/Vertex,
      which relay an Anthropic-shaped body) already speaks it, so it passes through unmapped;
      OpenAI Chat Completions' `finish_reason` and Responses' `incomplete_details.reason` each get
      a small lookup table. `wire` is `schema.WireFor(c.provider, c.route)`, the same dialect call
      every other reader on the request path makes. `resp.sse_buffered` needed a new `sseObserved`
      flag on `capture`, since `observeSSE` runs only on the dashboard capture and the field's
      own zero value (`false`) would otherwise read as "sent unbuffered" rather than "never
      streamed" (E4) when the dashboard is off.

- [x] **C6a — body structure, A-sourced (§6.5 count/bytes/media_bytes/max_bytes, breakpoints,
      prefix_at_breakpoints, common_prefix)** (rossoctl/context-guru#1720). The one real blocker
      checked before scoping C6 ("can `accountant.Body` be read back out of `accrec.Recorder`, or
      does it need a second parse?") resolved in the easy direction: `Recorder.Record` already
      calls `End`, which already builds `Client`/`Forwarded accountant.Body` and each body's own
      breakpoints (`accwire.For(...).Parse`) to do the envelope diff and the cache facts — it just
      threw the result away after using it. Widened `EndRecord` (`ClientBP`/`ForwardBP`, kept apart
      from each other since a component can add or strip a cache mark on the way upstream) and
      `RecordOut` to carry it through; `accEndNow` stores it on `capture`; `emitEvent` passes it
      straight into `events.Request.Client`/`Forwarded`/`ClientBP`/`ForwardBP`. No new parsing: the
      module itself derives every A and A→M field (count/bytes/media_bytes/max_bytes per section,
      the breakpoint list, `prefix_at_breakpoints`, `common_prefix` from its own per-thread memory)
      from these four values alone (`events/structure.go`). The H-sourced pieces below are not
      touched by this PR.

      Round-1 review (both reviewers) caught a real bug: `Record` passes `End` the body the
      accountant **bills**, not the body that was **sent** — under tool deferral these differ (the
      billed copy is a stub of the deferred definition), so `body.out` would have reported the
      stub's size, contrary to events.md §6.5's own definition. Fixed: `Record` now parses the real
      sent bytes separately for the events copy, only on the (rare) path where billed and sent
      differ; the common case still reuses `End`'s one parse, no second cost. One reviewer also
      flagged, as a real but accepted gap: a record dropped before `accEndNow` ran (a pipeline
      panic) still sends `body.in`/`body.out` counts of 0, which should read as "unknown," not
      "empty" — the events module has no presence flag a host can set for this (unlike
      `UsagePresent`), so a real fix needs an accountant module change. Named in the data-dependence
      row rather than fixed here; this was already true of every record before this PR (Client/
      Forwarded were always the zero value), so C6a narrows the gap to one path instead of closing
      it.

- [x] **C6b — message shape, H-sourced (§6.5 `StructureIn`/`StructureOut.Shape`: `msg.user`/
      `.assistant`, `blk.text`/`.tool_use`/`.tool_result`/`.thinking`, `blk.image.*`/`.document.*`,
      `tool_result.bytes`/`.max_bytes`, `opaque_bytes`)** (rossoctl/context-guru#1724). A real new
      parse of the client/forwarded body: `respfacts`/`schema` had no existing block-shape counter
      for a *request* body (only for a response body), and it is provider-shaped, so
      `accrec.BuildMessageShape(wire, raw)` (`accrec/eventshape.go`) dispatches on `schema.WireFor`'s
      own three values — Anthropic Messages (default case, also Bedrock/Vertex/gateway/other, which
      relay an Anthropic-shaped body) walks typed content blocks; Chat Completions walks content
      parts plus the sibling `tool_calls` array and `role:"tool"` messages; Responses walks input
      items (a message item's own parts, or a flat `function_call`/`function_call_output`/
      `reasoning` item). `events.MessageShape.Parsed` gates each side of this group off independently
      when that side's body has no transcript array to walk (E4): `accBegin` sets `accClient` in the
      same statement as `accMeta` (the field `emitEvent`'s own guard requires), so `body.in`'s shape
      is present and real on every record the stream sends, including one dropped before
      `accEndNow` ran; `body.out`'s shape, built from `accForwardedRaw`, alone comes out genuinely
      absent on such a drop, not a false zero, since `BuildMessageShape` on a nil/empty body never
      sets `Parsed`. Needed one new field on `capture`, `accForwardedRaw` (the raw bytes
      sent upstream, since the body-shape parse needs the real JSON text, not the hashed
      `accountant.Body` C6a already carries) alongside the existing `accClient`. Per-section
      `tokens`/`tokens_basis` are not in this PR: context-guru keeps no per-section token count
      today (only the response's billed usage), so filling them would mean a byte-based estimate,
      a separate design decision — left absent (E4) rather than guessed.

- [x] **C6c — trigger, kind and basis only (§6.5.1 `trigger.kind`/`trigger.basis`)**
      (rossoctl/context-guru#1727, stacked on C6b). Applies events.md's first-match-wins rule table.
      `retry`/`subagent_start`/`compaction` reuse host-known facts with zero new parsing
      (`c.hasInherit`, `c.accMeta.Compaction`, and `accountant.Body.Pos`'s own last cumulative hash,
      already built by C6a's `Record` call — no new hash). `background`/`teammate` reuse
      `agent.TeammateMarker`/`BackgroundFinishMarker` (`agent/markers.go`; context-guru#1834 moved
      trigger-building itself into `eventfacts`, and these two along with it, so `waitcause` and
      `eventfacts` share one copy instead of each keeping its own): `classifyWake`'s own coarser
      WakeTeammate/WakeBackground classification folds in a "last substantive entry" and a
      tool_result/text priority order trigger.kind's own table does not share, so this reads only
      the two pure text matches, not classifyWake's own verdict. `tool_result`/`user_prompt`/
      `mixed`/`side_call`/`continuation`'s prefill clause are read straight off the raw body
      (`eventfacts.BuildTriggerInput`'s own `lastEntryShape`, reusing C6b's per-dialect block
      functions against a throwaway `MessageShape` for one entry instead of the whole transcript).
      `side_call`'s "a thread that had tools" clause and `continuation`'s "previous response
      stopped with pause_turn/max_tokens" clause need the small per-thread history C6c adds:
      `accrec.TriggerState`, a new tracker (same prune policy as `waitcause.Tracker`, unrelated to
      it otherwise) holding, per thread, the previous client-body hash, whether the thread ever
      carried a tool declaration, and the previous response's own stop_reason. `trigger.basis` for
      `compaction` encodes as `other` (events.md's own Basis column says "as the host knows it,"
      which fits none of `structure`/`header`/`heuristic`). The client's own retry-count header is
      never read today (no such header exists in this codebase); the retry rule's OR clause still
      holds through the body-hash clause alone. `trigger.tool_results_by`/`.tool_errors`/
      `.tool_result_bytes`/`.parallel` need a tool KEY (§6.5.2: the allowlisted name, else
      `id_hash` of the full declaration) to key the map by — that needs `tools.decl`, C6d below —
      so this PR leaves all four absent rather than build a map keyed by raw, unresolved names.
      Two round-1 review notes worth stating in plain words, not fixed in code (both named by
      the PR as accepted, since fixing either needs a bigger change than this sub-plan's scope):
      `subagent_start`/`side_call` mean "the first request of a thread `c.hasInherit` marked
      inherited" on this host, which is broader than a literal subagent — a Claude Code title or
      summary call (a side thread whose content mass inherits the main thread) reads
      `subagent_start`, not `side_call`, since `side_call` only ever fires on the SAME thread that
      earlier had tools, and a fresh side thread never has. And `TriggerState`'s history updates
      (the body hash, `hadTools`, `stop_reason`) run in `emitEvent`, at request END, not start;
      two requests of one thread can arrive out of order (`accEnd`'s own comment: "usual, not
      guaranteed"), so under that overlap a retry label or a continuation stop-reason can rarely
      attach to the wrong request. The field is a heuristic enum on a stream that is off by
      default; accepted.

- [x] **C6d — tool declarations (§6.5.2), and trigger's tool-keyed fields**
      (rossoctl/context-guru#1730, stacked on C6c). `accrec.BuildToolDecls` reads the client body's
      own `tools` array, in order, then the forwarded body's for any entry the client did not name
      (state `added`); `kind`/`search` go through `agent.Client.IsBuiltinTool`/`IsToolSearch`
      (the latter new, agent/rules.go) and `tooldefer`'s own search-tool names, never a guessed
      string. `BuildTriggerInput` now also fills `trigger.tool_results_by`/`.tool_errors`/
      `.tool_result_bytes`/`.parallel` (left absent by C6c), walking the trailing RUN of result
      entries ending at the last one (several consecutive entries on Chat/Responses, one per
      call_id; one entry on Anthropic) rather than a single fixed index, since a parallel turn's
      results span more than one transcript entry on two of the three wires.
- [x] **C7 — per-section tokens and tokens_basis (§6.5)** (rossoctl/context-guru#1744, stacked on
      C6d). `accrec.BuildTokenCounts` estimates each body's tools/system/messages tokens with this
      repo's own tokenizer (`internal/tokens.Count`), over the SAME section split the A-sourced
      byte counts use (a new exported `accwire.Wire.Sections`, reusing `scan` rather than a second
      guess at the boundary). `tokens_basis` is always `estimate`; this host makes no provider
      token-count call on the request path.
- [x] **C8 — `resp.tool_use_by` (§6.6)** (rossoctl/context-guru#1745, stacked on C7).
      `accrec.BuildToolUseBy` counts `Usage.ToolUseNames`, the response's own tool-call names
      already read off the same (possibly sniffed, not exhaustive) response bytes `resp.stop_reason`
      comes from — computed independently by the keep-alive wait-cause tracker
      (`waitcause.ClassifyWaitingFor`), not by `emitEvent` itself. `resp.bytes`/`resp.blk.text`/
      `.thinking` stay absent: they need a read of the full response body, which this host does not
      keep (a streamed response is never fully buffered) — left for a later sub-plan.
- [x] **C9 — `tokens.output`/`tokens.reasoning` (§6.7 H fields, the token half only)**
      (rossoctl/context-guru#1746, stacked on C8). `accrec.BuildTokensCost` fills
      `tokens.output` always from `Usage.Output`, and `tokens.reasoning` only when the provider
      itself reported a thinking-token count (`Usage.Thinking.HasTokens`, the same table
      `thinkcount` already keeps to price a returned thinking block at its own count). Both are
      filled only when `usageOK`, matching `req.Usage`/`req.UsagePresent`'s own gate. `cost.*` (the
      money figures) is explicitly out of scope here — see C10 below.
- [x] **C10 — `cost.amount`/`.estimated`/`.source`/`.provenance`/`.currency` (§6.7's money fields)**
      (rossoctl/context-guru#1747, stacked on C9). The mapping decision (discussed before any
      code): `cost.source` is always `"modelled"` — nothing anywhere in context-guru ever reads a
      literal dollar figure off a gateway's own response, every cost everywhere is computed from
      token counts against a rate table, so there is no `"gateway"` source to tell apart from it.
      `cost.provenance` maps onto the three real `modelinfo.Pricer` sources `modelWindows()`
      (`proxyapp/main_run.go`) already checks, in order: an operator's own price file
      (`MODEL_PRICES`, `modelinfo.Table`) is `"configured"`; an operator-named `MODEL_INFO_URL` is
      `"authoritative"` (that function's own comment already calls it "an authority the operator
      chose"); the default public LiteLLM catalog, no override, is `"discovered"`; `"bundled"` has
      no real source today (`DefaultStatic` only resolves windows, never prices), so it is simply
      never produced. Implemented as a new optional capability, `modelinfo.SourcedPricer`
      (`PriceProvenance() string`), the same shape as the existing `ExactResolver`/
      `CompactionPoint` capabilities, with `Table` always answering `"configured"` and
      `litellm.LiteLLM` answering `"authoritative"`/`"discovered"` by comparing its own URL against
      the public `LiteLLMPricesURL` constant. `accrec.BuildCostFacts` calls
      `modelinfo.PriceSourced` for provenance and `accountant.RequestCost` (the same formula
      `accFigure`'s own pricing already reads) for `cost.amount`/`.estimated`. `cost.refused` stays
      unfilled: `accountant.Withhold`'s own gates decide whether a SAVINGS figure is booked, a
      different question from whether this absolute request cost is trustworthy, and nothing else
      in context-guru refuses a cost figure the way that field's enum describes — an unpriced
      model already leaves every field here absent, which is the honest "unknown", not "refused".
- [x] **C11 — `accountant.ping`'s `cost.currency` follows the price table's own unit**
      (rossoctl/context-guru#1751, stacked on C10). C3 shipped `accountant.ping`'s cost/currency
      hardcoded to `"usd"`, the same false-label bug C10 fixed for `accountant.request`. Fixed the
      same way: `components.KeepAliveReport` gained a `Currency` field (the price table's own
      unit, `modelinfo.Price.Unit()`), set at every `CostUSD`-setting call site in `keepalive/`
      (`keeper.go`'s `record1`/`recordTimedOut`, `manual.go`, `substitute.go`) from the same
      `Price` each site already prices from. `accrec.PingFields` maps it exactly as
      `BuildCostFacts` maps `cost.currency`: `"usd"` only when `strings.EqualFold(Currency,
      modelinfo.USD)`, else `"other"`.
- [x] **C12 — `accountant.ping`'s `cg.ping.error_kind` on a failed or timed-out ping**
      (rossoctl/context-guru#1891). C3 set `outcome: "failed"` for a timed-out or non-2xx ping,
      but never filled `error_kind`, so a converted ping's `call.error_kind` stayed absent too.
      `accrec.PingFields` now sets it by the same rule `resp.error_kind` already uses:
      `events.ErrorKind(r.Status, f)`, with `f` set to `events.FailureUpstreamTimeout` when
      `r.TimedOut`, else `events.FailureNone` (so the result follows `r.Status` alone). A fast
      transport failure (refused, DNS, TLS) still has no ping report to fill, because no
      `KeepAliveEmitter.KeepAlivePing` call site sends one for that case; passing the real
      transport cause through `events.FailureOf` is left open (see the PR).

## Sub-plan C, remaining — a closer look at what is left

C1-C10 cover identity, route, timing, response status/error-kind/stop-reason/sse-buffered/
tool_use_by, tokens.output/.reasoning, the money half of cost.* bar cost.refused, the full
ping/signal records, the full request/forwarded body structure (A-sourced counts, H-sourced
message shape, and per-section tokens), trigger.kind/trigger.basis and its tool-keyed fields, and
tool declarations. Everything else `HostFacts` has a slot for needs real new host logic, not a
thin wrapper over data the request path already tracks for another reason — each is its own
sub-plan, scoped here so the gap is a concrete plan, not an open-ended "later":

- **C11 — limits (§6.6.1), cost.refused (§6.7), and resp.bytes/resp.blk.* (§6.6).** `limit.*`
  needs the provider's rate-limit response headers read and kept on the capture; context-guru
  reads some of them today for other purposes (`proxy/limitheaders.go`) — check whether that's
  already the full set §6.6.1 wants before building a second reader. `cost.refused` needs a real
  notion, in this host, of refusing an absolute cost figure (not a savings figure, which
  `accountant.Withhold` already covers and which means something different) — left unfilled by
  C10 for exactly that reason; revisit only if such a notion turns out to be worth building, not
  by force-mapping `Withhold`'s reasons onto it. `resp.bytes`/`resp.blk.text`/`.thinking` (left
  absent by C8) need a read of the full response body — today only a bounded head+tail sniff
  window for a streamed response (`proxy/usage.go`'s `sniffer`) — so filling them accurately needs
  either a design decision to accept the sniffer's own partial view (best-effort, like
  `ToolUseNames`) or a wider capture, a bigger change than this sub-plan's own scope elsewhere
  suggests.
- **C12 — CG engine, components, plugins (§6.9.1-6.9.4), `acct.ops`'s H fields.** `cg.engine.*`
  needs the engine config's canonical JSON (`HostFacts.ConfigJSON`) and the CG-specific counters
  §6.9.1-6.9.3 name; `plugins` needs each plugin's own fact in `PluginFact` shape; `acct.ops`'s H
  side (`marker_bytes`, and the whole `call` sub-map for a spend operation: `component`/`purpose`/
  `cold`/`escalated`/etc.) needs `HostFacts.Calls` keyed by operation ID, which nothing on the
  request path builds today. **Note:** `cache.*`/`acct.*` (§6.8, apart from `cache.host_*`/
  `acct.estimate_held`) and `acct.ops`'s A-sourced fields are **not** a gap — `emitEvent` already
  passes `Result`/`Facts` (since C2), and the events module reads §6.8/§6.9's A-sourced fields
  straight off them. Confirm this with a real test once C6 supplies `r.Ops`
  (`events.Request.Ops`, needed for `acct.ops`'s `size_before`/`size_after`/`at`) — today that
  field is unset, so those three sub-fields are silently absent even though the rest of each
  `acct.ops` entry already is not.
- **Ping `outcome: refused` — a product decision, not a wiring gap.** Checked keepalive's own
  refuse gates (`keeper.go`'s `refuse` closure and the route-breaker/dead-credential paths): they
  fire at hold-decision time, deciding whether to keep a thread's body warm for a *future* ping,
  and never produce a `components.KeepAliveReport` at all. Adding one there would conflate "we
  decided not to hold this thread" with "a scheduled ping fired and failed" — the two concepts
  `cg.ping.outcome` groups into one enum today. Needs a design decision (a new, distinct report
  shape, or redefine what `refused` means) before any code, not a missed call site.
- **`Emitter.ForgetThread`** — still never called. The emitter's own per-thread cap (`maxThreads`,
  default 1024, LRU-style) already bounds memory without it; calling it on session end would only
  free a slot sooner. Minor, not urgent.
- **`predCampaign.prevThreadTiming`/`lastResolved`** (Sub-plan B) — still has no reader. events.md
  §6.4's gap fields are computed by a downstream view from stored records, never sent on the wire,
  so Sub-plan C genuinely has no use for this seam. Decide once C6-C12 are done: keep it for a
  future view-side consumer, or remove it.

## Sub-plan D — Names allowlist and extras

**Not started.** No single consolidated allowlist exists today; this is aggregation work, not a
single hook.

- [ ] Operators/components: `components/registry.go`'s `Register`/`Names()`, each component's
      `Name()` (`components/reformat/*`, `components/offload/*`, ...).
- [ ] Presets: `config/presetnames.go`'s `PresetNames()`.
- [ ] Per-component/plugin reasons and host enums: fields on `components.Report` /
      `RunReport` / `KeepAliveReport` (`GateReason`, `Agent`/`Preset`/`StopReason`/`Strategy`).
- [ ] Plugins: `bob-plugin/`, `context-guru-plugin/`.
- [ ] Builtin tools: `config`'s `KeepAliveTerminalTools`.
- [ ] §6.12 extras: the `booked.*` dollar figures (open question 7 in accountant's
      `docs/events/events.md` §12), declared as extras for now.
- [x] §6.12 extra `thread_kind` (context-guru#1916): `main`/`agent`/`prefix`, declared by
      `cgevents.ThreadKindExtra` and set by `cgevents.ThreadKind` on the request event
      (`proxy/eventsemit.go`), the call events (`proxy/eventsemit.go`'s `sendRunCalls`,
      `proxy/accountant_wire.go`'s `withCallRecordHook`) and the ping event
      (`proxyapp/eventskeepalive.go`). Lets a query split by thread type (K9/K10/X6/R1/R4,
      `docs/invariants.md` on branch `feat/component-invariants`) straight from the event stream,
      without the `a:`/`p:` id prefix the dashboard database reads today.

## PR split and review

One PR per sub-plan item above. A is the smallest, self-contained scaffold with no behavior
change; B is the largest and most invasive (touches the hot request path); C1-C5 are each a small,
independently reviewable slice stacked on the previous one, and C6-C12 are expected to be the same
shape once scoped in detail; D can land any time after A, independently of B/C, and may be split
further if the aggregation turns out large.

Every C/D PR sends new facts off-host (identity hashes, model ids, component names, reasons,
booked dollars). Each one adds or edits its row under `docs/data-dependence/` and runs
`go run ./cmd/gen-datadep`, per CLAUDE.md's *Metadata first* rule, and names the behavior change
in that row for a human's sign-off per RELEASING.md.

## #1844 Phase 2b: host model calls on the event stream

- `accountant.call`: #1859 sends one event for each model call of a run (`accrec.RunCalls`, from
  `capture.emitCalls` in `noteTrace`, and `sendRunCalls` for the off-path run of observe mode). It is the one
  send path for a run. Phase 2b adds the record hook (`capture.withCallRecordHook`): a late call's event goes
  out when the call ends, and `RunCalls` skips it at the next request (`EventSent`). The request that takes the record still books its spend (`LateSpendOps`), so the figure is the same with events on and off.
- `accountant.request`: the proxy books the calls of the request's run as spend operations in
  `accCompute`'s `BeforeCompute` (`capture.accCallSpend`): the inline calls (`accrec.CallOps`) and the late
  calls that no hook booked (`accrec.LateSpendOps`), with their `acct.ops[].call` facts
  (`HostFacts.Ops.Calls`). Their ids are the events' ids (`components.CallIDOf`).
  `HostFacts.Ops.AppliedCalls` comes from #1859's `accrec.NameAppliedOps`.
- `events.keepalive_calls` turns on `events.WithKeepAliveCalls`. Off by default: the collector's
  ClickHouse tables read keep-alives from `accountant.ping` only.
- Known gaps: no ClickHouse table reads `accountant.call` yet.

## How a host with its own model books calls (#1844, one booking path)

A host books every model call that the library makes from the library's own records, the same way the
proxy does. It books none at its own transport.

1. **Write each call to its sink.** The library gives the host's model (`components.Model`,
   `components.MessagesModel`, `components.PrefixAsker`) a ctx that carries the call's sink. For each
   upstream round trip the model sends, it calls:

   ```go
   call := cheapmodel.BeginCall(ctx, model)          // the send time and the model
   resp, err := hostSend(ctx, req)                   // the host's own transport
   call.End(cheapmodel.CallOutcome{
       Status:    resp.Status,                      // 0 when no answer came
       Err:       err,                              // its class only (events.FailureOf)
       ErrorBody: resp.Body,                        // the 4xx class only (providerfacts)
       Usage:     &cheapmodel.CallUsage{Model: billedModel, Fresh: f, Output: o,
           CacheRead: cr, CacheWrite: cw, CacheWrite1h: cw1h}, // nil when the answer billed nothing
   })
   ```

   End is once per call. A second End is a no-op. A host whose model is a `cheapmodel` client calls
   neither: the client already does (`cheapmodel.send`).
2. **Book from `Report.Calls` only.** For each request:
   - `accrec.RunCalls(run, in)` (#1859): one `accountant.call` event for each call of the run, once per
     call id, with the `EventSent` late calls left out (rule 1 of §6.15.2).
   - `accrec.CallOps(accrec.RunModelCalls(run), pricer, at)`: the spend operations of the inline calls and
     their `OpsHostFacts.Calls`.
   - `accrec.LateSpendOps(accrec.RunModelCalls(run), pricer, at)`: the spend operation of each billed late
     call that no hook booked (Detached), with its facts. A host with a detached ledger books them there;
     the proxy adds them to the request that took the record.
   - A call with no id gets `components.CallIDOf` in each function, so an event's `call.id` equals its
     spend's `acct.ops[].call.id`, and a query counts the call once.
   - `accrec.NameAppliedOps(run, ops)` (#1859): the ops with the `cg:applied:` ids, and
     `OpsHostFacts.AppliedCalls`.
   - The host sets `Call.Host` on each op and event: the library leaves it empty.
3. **Drop the transport booking and the billed-elsewhere callback.** `components.WithBilledElsewhereCallback`
   is deprecated. A substitute that the keeper books on its ping is a `BilledElsewhere` record: `CallOps` makes
   no spend for it, and it gets no call event at all (`RunCalls`, `LateCalls`, `LateCall`; #1844, "No replay
   event") -- the ping's own event already is that call. So each dollar, and each call, is booked once. (Before
   #1844's live-cloud fix, the record's replay still sent a costless call event for it; the double call count
   is what the fix removes.)
4. **Book each late call when its record is written.** Register a hook on the request context the
   host gives the library, with what the hook books:
   `components.WithCallRecordHook(ctx, hook, components.CallBooking{Event: ..., Spend: ...})`.
   A late call keeps the context of the request that started it (also the keeper's substitute and the
   sweep question), so the library calls the hook once for each late call when its record is written,
   after the record's lock is released. Book the call there: `accrec.LateCall(call, in)` for the event,
   with `in.ParentAt` the starting request's time (W6.10), and `accrec.LateSpendOps([]ModelCall{call}, ...)`
   for a detached ledger. The library marks the call in the record with what the hook books
   (`ModelCall.EventSent`, `ModelCall.SpendBooked`), so the request that takes the record books only the
   rest: `RunCalls` and `LateCalls` skip an `EventSent` call, and `LateSpendOps` skips a `SpendBooked`
   call. A session with no next request loses no event. With no hook, the next request books the call,
   as before.
   - Cortex books both in its hook: `CallBooking{Event: true, Spend: true}`.
   - The proxy has no detached ledger. Its hook sends the event only (`CallBooking{Event: true}`), and the
     request that takes the record books the spend, so the proxy's figure is the same with events on and
     off.
   - `LateCallIn.ThreadOf` maps the engine's thread id to the host's, for a host whose ids differ.
5. **No call is lost to the detail cap.** Past 4 rows, a session's deferred record merges each further
   billed call into an overflow row (at most 4 more rows, plus at most 3 for the sets of booking marks that have none yet: at most 11 rows; a row never mixes booking marks), so every billed token reaches a `ModelCall`.
   `ModelCall.Merged` is the number of calls in an overflow row.

Known gaps:

- **A hook that panics, or a process that stops between the record write and the hook, loses the event.**
  The record is written with its marks before the hook runs, so the next request skips what the marks name.
  The library chose this over the opposite risk, a call sent twice.
- **Observe mode's off-path run** (`proxy/modes.go`, `sendRunCalls`) registers no record hook and books no
  spends. Its calls get events (the event is then the only record, within §6.15.2), and a late call it
  starts is reported by the next off-path run, as before.
