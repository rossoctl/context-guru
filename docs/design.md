# Design

context-guru is one pure-Go `components` core operating on **bifrost `schemas` types**
(`BifrostChatRequest` / `ChatMessage`), exposing two lossiness-typed interfaces, run in a
**config-ordered, fail-open, never-worse pipeline**, driven unchanged by thin host adapters.
Reversibility, state, session keying, metrics, config, and a filter DSL are the shared
infrastructure the components sit on.

## Package map

| Package | Role |
|---|---|
| `components/` | `Component`/`Reformat`/`Offload` interfaces, `Report`, `Ctx`, the `Pipeline`, the registry |
| `components/reformat/` | lossless components: `format`, `toon`, `searchfold`, `cacheinject` |
| `components/offload/` | lossy-reversible components: `skeleton`, `dedup`, `collapse`, `failed_run`, `cmdfilter`, `extract`, `extract_llm`, `smartcrush`, `mask`, `summarize` |
| `components/dsl/` | declarative text-filter engine (wrapped by `cmdfilter`) |
| `components/all/` | blank-imports every component so `init()` registrations run |
| `schema/` | helpers over bifrost's schema: token counting, deep-clone, `MessageText`/`SetMessageText`, `Rewritable`, `ToolCalls` (pairs a tool result with the call that produced it), `ValidateShapeFor`/`ValidateShape` (static message-shape validation), the prompt-cache breakpoint rule (`MaxBreakpoints`, `CountBreakpoints`, `CountBreakpointsEscaped`, `ElemMarks`, `MayHoldBreakpoint`, `HasBlockBreakpoint`), the SSE reader (`SSEData`: framing, `[DONE]`, multi-line data), the streamed-call rebuild (`CallStream`, `StreamCalls`) and the tool stop reasons (`ToolStopReasonList`, `IsToolStopReason`) |
| `accwire/` | the accountant's reader for each wire (Anthropic Messages and Chat Completions, Responses): hashed body positions, cache-mark breakpoints, envelope operations, slot path to wire position. Chosen once per body by `accwire.For` |
| `accrec/` | the accountant's glue rules, shared by every host: the billed body of a tool deferral, entry facts and the billed-tier TTL, ping pricing, the rules for which request books no figure, `HeldFloorUSD` (the floor of a held figure), the `Recorder` (`Begin`/`End`/`Record`/`LowerTTL`/`Price`: the per-thread state and the finish-time pricing; a host calls `accountant/host/record`'s `PingStore`/`TierStore`/`SiblingStore` directly, no accrec alias), and the state-file format over `accountant/host/snapshot.Payload` (`BuildPayload`/`RestoreFrom`; the host does the file I/O through `snapshot.Save`/`Load`, `proxy/accountant_state.go`) |
| `acadapter/` | the context-guru glue for `github.com/rossoctl/accountant/host` (accountant#150, phase 5 item 1): the injector `Owner` callback and envelope op binding for `host/wire`, the primary-thread mapping for `host/record`, a usage-struct field copy for `host/usage`, and the bifrost-provider classifier for `host/providerfacts`. `accrec` (`EnvelopeOpsFor`) and `respfacts` (usage parsing) import it (phase 5 item 2, context-guru#1599 Part 1) |
| `hostcheck/` | classifies a host-input struct's fields (Required/Optional/ProxyOnly) and reports the unset Required ones, each with its effect: `apply.Opts.Check()`, `keepalive.Options.Check()`, `keepalive.Record.Check()`, `keepalive.TouchInput.Check()`, `keepalive.SweepAtPingInput.Check()`, `lifecycle.Pre.Check()`, `lifecycle.Fin.Check()`, `lifecycle.ModeInput.Check()`. See [Host input classification](#host-input-classification) |
| `apply/` | the one place the pipeline meets a raw wire body: extract `messages` → run → byte-lossless splice |
| `expand/` | reversibility: `<<cg:HASH>>` marker, the `context_guru_expand` tool def, response parsing + continuation |
| `inband/` | the in-band loop: answers our own tool calls (expand, adjudicate, tool search), the follow-up body, the retry without deferral, and the SSE splicers that hide our call from the client. Its test helpers are in `internal/inbandtest` |
| `store/` | `Store` interface + in-memory TTL+LRU backend (rewind + sticky ids) |
| `session/` | resolve the session key (explicit id, else content hash) |
| `agent/` | the extension point for a client agent (IBM Bob, and the next ones): one `Agent` interface, a neutral `Base` and a registry by route. Two optional interfaces: `Gateway` (the agent's client calls the host at its root; at most one agent owns the catch-all) and `ControlPlane` (the agent reads or changes the reply to a control-plane call). The shared code asks the request's agent; it never names one. `IsOwnHeader` and `StripOwnHeaders` find and remove context-guru's own `HeaderPrefix` (`x-context-guru-`) headers before a request goes upstream |
| `agent/all/` | blank-imports every built-in agent so its `init()` registers it (like `components/all/`); also `IsClientCompaction(h, body)`, a thin wrapper of `agent.IsClientCompaction` for a host that has headers and no `Client` yet |
| `agent.Identify` (`agent/identify.go`) and `agent/claudecode`, `agent/opencode`, `agent/pi` | the one library entry point that names the client behind a request, from the headers only (never the path). Per-client header rules are plain functions in those packages and in `agent/codex`; `Identify` calls them. `Client.Compaction` holds the client's own compaction mark from the headers; `agent.IsClientCompaction(client, body)` adds the body marks and the prompt match. See [Identify the client](#identify-the-client) |
| `agent/bob/` | IBM Bob's agent: its model route, its session id (`X-Task-Id`), its usage reading (the cache writes and their 1-hour part), where its own model calls go (`ModelTarget`: Bob's model path and `Apikey`), and its control plane (`Gateway`, `ControlPlane`): the profile's region strip and the model-info window parse |
| `dispatch/` | the one way a core package reaches an external service: `Dispatcher` (`Do`/`Release`/`Price`), resolved by an opaque host-issued `Ref`; `dispatch/dispatchtest` is the exported host contract (`Contract`) plus a recording `Fake` and a minimal `HTTPHost` for tests |
| `dispatchhost/` | the generic machinery a host shares to implement a `dispatch.Dispatcher`: `Send` (build the request, mask/wipe the credential via `credmask`, set `GetBody` for a transport retry) behind a `SetHeaders` hook for the headers that differ between hosts, `HeldTable[T]` (the Ref table: per Ref a host target and its masked credential; `Hold` for a ref the host releases, `Incoming` for a deduped ref with an idle TTL refreshed on both `Incoming` and `Lookup`, `Lookup` returns a clone, `Release`/`Sweep`/`ReleaseIncoming` zero what they drop), `IdleHolder` (hold a value with an idle TTL, extend on each access), and `DedupKey`. Host-free; it never names a provider, an auth slot or a server-held key. The proxy's `proxy.Dispatcher` uses it; shared with the Cortex plugin (accountant#150 Track B) |
| `keepalive/` | the idle keep-alive, host-agnostic; sends pings through the host's `dispatch.Dispatcher` (cmd/context-guru-proxy's `proxy.Dispatcher`; the Cortex plugin's `cortexDispatcher`). `CanSweepAtPing` (input `SweepAtPingInput`) is the shared gate that decides if a host may sweep a thread at ping time: the kill switch, OpenAI, an empty session, then `CanKeepAlive`. `Touch` (input `TouchInput`) owns the step order around a finished request's end — the client-ended gate, `MayHold`, the kill switch, a learned campaign's score, `ResolveWithWindows`, the manual-hold opt-in, the credential id, then `Record` — so a host supplies only its own credential custody, audit-sink rule and client-ended check (#1818). `Tracked` is the one formula for whether a response is one the keeper would consider |
| `predictive/` | the learned keep-alive campaign: the feature tracker, the model and rule inference, the campaign spec types, and the plan tuner (`AutoTune`). No host code |
| `campaign/` | the keep-alive campaign math every host shares: the closed-form replay and its calibrated constants, the fidelity model, the ship gate, the auto builder (`BuildSpec`), the live decision (`Choose`, `Apply`), the adapt report's choice (`Picker`), and the mapping of a suggest arm to a live strategy. A host reads history and files, and calls it |
| `cheapmodel/` | Anthropic/OpenAI wire-format clients for the cheap-model call (extraction, summarization); hold a `dispatch.Dispatcher` + `dispatch.Ref`, never a credential — a host builds one over its own Dispatcher |
| `bodystash/` | the bounded, thread-keyed cache of the last body a host forwarded upstream, so a later prefix ask reads the provider's prompt cache: `Stash`, `New`/`NewBounded`, `Put`, `Get`, `Has`, `Forget`, `ForgetAll`, `ForgetPrefix`, `CoversSpan`, `SnapshotCovering`/`SnapshotRead`, `PrefixStashOversized`. Keeps `forwarded` (for an asker's append) and `preBody` (for the coverage check). `Forget` deletes every thread of a session (the key `session` and each `thread.Key(session, thread)`), `ForgetAll` every entry, for a host whose own session-erase feature must also erase the stash (the Cortex plugin's `EraseSession`/`EraseAllSessions`). `ForgetPrefix` deletes by a raw string prefix the host's own key already carries a wider scope under (this proxy's `tenantID:` scoped session, on tenant delete/purge). The proxy's askers (`proxy/prefixask.go`) read it |
| `credmask/` | the generic masking a host shares to hold a credential in memory between requests (keep-alive): `Mask`/`Zero` (XOR obfuscation at rest + wipe), `HeldHeader`, `MaskHeaders`/`ZeroHeaders`, and `ID` (a per-process HMAC id of a held credential). It never reads an auth-header name or a server-held key; which values a host masks and ids is the host's own choice (proxy: `proxy/credmask.go` `heldAuth`/`credKey`). Shared with the Cortex plugin (accountant#150 Track B) |
| `models/` | model context windows and token prices: `Resolver`, `Chain`, `ExactWindow`. A facade over `internal/modelinfo`; the LiteLLM gateway client is in `models/litellm`. A host that needs only these imports them, not `proxyapp`, so it does not link the proxy (#1251) |
| `modes/` | per-session cached-prefix boundary (`Tracker`) + the bounded off-path worker pool (`Pool`) |
| `lifecycle/` | the order of the steps around one request, for every host: `Prepare` (expand repair, stray adjudication answers, anchor, pipeline, thread, keep-alive arrival, tool injection, tool deferral), `Finish` (keep-alive touch, deferral ledger, deferred summary, warm question, billed input), `CompactionGate`, `Retries` (`Next`, `After`: the order of the resends after a refusal, effort marker first, then tool deferral), `Request.Opts` (the option build shared by the request path, observe and `/compact`), `ModeOpts` (layers a request's own mode fields onto `Request.Opts`'s result: bypass, rates, thread resolver, head-TTL choice, the sweep and 1-hour-first hooks — #1818), `ApplyMode` (the enforced path's fixed order: the account's head-TTL gate, the host's head-TTL choice, `ModeOpts`, `apply.BodyOpts`; input `ModeInput` — #1712), `SelfRates`, `RatesFor`, `RequestRates`, `ResolveWindow`, `ResolveCompactionPoint`, `CompactionSource.For`, `BilledTokens` (the one sum of a response's billed input tiers, fresh + cache read + cache write — #1818). The host gives function values for what needs its own state |
| `thread/` | tells apart the threads of one session (main agent, subagents, forks): `Tracker.Resolve` (agent header, then prefix continuity, then the session), `Key`, `AgentThread`, `ValidHeaderID`, `IsAgentCompaction`. A host sets `apply.Opts.ThreadOf` from it; see that field for the host contract |
| `tooldefer/` | tool deferral: hold back the tool definitions a thread has not used, probe if the model accepts the shorter list, and resend the original on a refusal. `NewState` (input `StateOptions`) builds the shared state from its stores: the history, the seeded `Prober` and the started flush. A host keeps only the choice of which databases to pass (the proxy's `Handler.toolDeferLocked`, the Cortex plugin) |
| `cachecause/` | the cache-miss verdict (issue #1398): the `Cache*`/`Cause*` buckets, `PrefixFacts`, `PrefixChangeCause`, `Attribute` and the metrics-label mapping `MissCause`/`MissCostUSD`. `dash` and `proxy` call it; `dash` keeps only the per-thread state (`Recorder.ObservePrefix`) |
| `reqfacts/` | the facts a request states: `Meta` (`MetaFromBody`) and `Lifecycle` (`ScanLifecycle`). `dash.Meta` and `dash.LifecycleReq` are aliases of them |
| `respfacts/` | the facts a response states, from a body or a stream: usage (`ParseUsage`, `ParseSSEUsage`) and the reason a usage reading is missing (`Miss`) |
| `compactionpoint/` | where a client compacts its own context, by client, model and route: `Point`, `For`, `Resolve`, and `Learner` (the point learned from the client's own compactions). Read by `components/offload`; `lifecycle.ResolveCompactionPoint` returns it. `ClientOf` maps an `agent.Client` to the client the point keys on. See [Compaction point and rates for a host](#compaction-point-and-rates-for-a-host) |
| `providerusage/` | the billed token tiers of one response (fresh, cache read, cache write by lifetime): `Parse`, `Tiers`. Returned by `respfacts`; read by `keepalive` and `cheapmodel` |
| `waitcause/` | what a thread waits for after a reply (a person, a tool, a subagent): `Tracker`, `Scan`, `ClassifyWaitingFor`. `keepalive` and `campaign` read it, and a host feeds it |
| `adjudicate/` | the in-band tool the cheap model answers through: `ToolName`, the tool definition, and the stray-call answer (`StrayAnswer`, `ResponseCallIDs`). Used by `accwire`, `cheapmodel` and `inband` |
| `metrics/` | `Emitter` implementations: `Slog`, `Aggregator` (for `/stats`), `Tee` |
| `dash/` | the persistent observability layer: SQLite store, off-hot-path capture, SSE hub, JSON API, embedded UI |
| `config/` | strict YAML loader, presets, pipeline builder |
| `proxy/` | the standalone/gateway HTTP proxy |
| `adapters/bifrost/` | `LLMPlugin` adapter to embed the pipeline in a bifrost deployment |
| `proxyapp/` | the proxy's startup, `proxyapp.Main`: flags, configuration, the dashboard, hosted mode and the server. A host adds its own parts through `proxyapp.Hooks` instead of copying the startup. Also a facade over the few `internal/` symbols a host needs |
| `cmd/context-guru-proxy/` | the proxy binary / eval-containers gateway: one call, `proxyapp.Main(proxyapp.Hooks{})` |

## Host input classification

`apply.Opts`, `keepalive.Options`, `keepalive.Record`, `keepalive.TouchInput`,
`keepalive.SweepAtPingInput`, `lifecycle.Pre`, `lifecycle.Fin` and `lifecycle.ModeInput` are plain structs: a nil hook or a zero field is valid Go, and the library reads it
as "this host does not support the feature" — fail open, on purpose. That also means a host that
forgets to wire a field gets the same answer as a host that genuinely does not want the feature,
with no error and no log line. It happened 3 times in Cortex before anyone noticed, from odd
savings figures weeks later (#1616).

Every field of those eight types has a `hostcheck.Class` (`hostcheck/hostcheck.go`):

- **Required** — every host that wants the field's feature must set it. A zero value is a gap, not
  a choice: `Check()` reports it, with its effect, for example `"Tracker unset: no cold detection;
  ColdCache never becomes true and the cold-only cuts (the sweep) never apply (#1611, #2277)"`.
- **Optional** — a documented fallback applies; a host that leaves the field zero gets exactly that
  fallback, on purpose. `Check()` never reports it.
- **ProxyOnly** — only the proxy (or a host with the proxy's own concept, such as a dashboard label)
  has a reason to set the field; every other host's zero value is fine.

Each owning package keeps a `hostcheck.Registry` next to its type (`apply/opts.go`,
`keepalive/hostcheck.go` for `Options`, `Record`, `TouchInput` and `SweepAtPingInput`,
`lifecycle/hostcheck.go` for `Pre`, `Fin` and `ModeInput`)
and a reflection test that fails when a field
of the struct has no entry, or an entry names a field the struct no longer has — so a new field
cannot ship without its author deciding its class.

A host calls `<Type>.Check()` and logs a non-empty result with `hostcheck.Warn`, one `slog.Warn`
naming every unset Required field. This library does that once per process:

- `lifecycle.Prepare`/`lifecycle.Finish`, for `Pre`/`Fin`, guarded by a `sync.Once` (those two are
  rebuilt fresh every request, but a host's wiring of them does not change request to request).
  This one is live: a host missing a Required field of `Pre` or `Fin` sees the WARN.
- `keepalive.Keeper.Touch`, for `TouchInput`, guarded by its own `sync.Once` (#1818, the same
  pattern as `Pre`/`Fin`: `TouchInput` is rebuilt fresh every request, but a host's wiring of it
  does not change request to request). This one is live too, and it checks the first `Tracked`,
  `UsageOK` call only: a request `Touch`'s own ended/kill-switch/provider gates would skip anyway
  cannot stand in for a wiring check, and `MayHold` is Optional (a deliberate `false` is a
  documented choice, #1457), not Required, so the WARN never flags it. Unlike `Options`' WARN in
  `Start`, this one does not wait for the `CONTEXT_GURU_KEEPALIVE` kill switch: a wiring gap is
  worth a host knowing about even while keep-alive itself is off, and the Required fields it
  checks (`StartedAt`, `Body`, `Provider`, `Status`, `Usage`, `Store`, `Account`, `CauseOf`,
  `OneHourTier`, `Resolve`) are not kill-switch-specific.
- `lifecycle.ApplyMode`, for `ModeInput` (#1850), guarded by its own `sync.Once`. The 4 hooks of
  `ModeInput` are nil by default, and each nil is a fallback, so a host that forgot one got the
  fallback and no warning. `OneHourFirst` and `CanSweepAtPing` are Required, with the same text as
  in `apply.Opts` (`apply.OptsFieldClass`). `PrefixAsk` is Optional: the proxy gives nil on a
  route with no prefix question, request by request. `ResolveHeadTTL` is Optional: nil is a full
  answer (the account's own pair) for a host with no manager strategies. A host with them must set
  it. The check is live for every host that calls `ApplyMode`. It also looks inside `Request`
  (#1864). A whole `Request` with every field zero is reported as `Request`. A `Request` with some
  field set is checked field by field, and `Tracker` is Required, with the class and text of
  `apply.Opts`. The other fields are facts of one request, such as `Provider`, `Body` and `Models`
  (resolved per request, zero with no incoming client and no static model), and are never reported.
  The line reads `Request.Tracker unset: ...`.
- `keepalive.CanSweepAtPing`, for `SweepAtPingInput` (#1850), guarded by its own `sync.Once`, on
  the first call that passes the kill-switch, provider and session gates. Four of its fields are
  facts (`false`, `""`, the zero `Policy` are real answers), so they are Optional. `ToolSeen` is
  the one hook, and a nil one panics once the per-wait plan is on, so it is Required.
- `keepalive.Keeper.Start`, for `Options`, after the `CONTEXT_GURU_KEEPALIVE` kill-switch check (no
  WARN, like no sweep, when the switch is off). **This one cannot fire in practice today:**
  `Options.Dispatcher` is the only Required field `Options` has, and `keepalive.New` already panics
  when it is nil, so every `*Keeper` that reaches `Start` was built with a Dispatcher. The call in
  `Start` is a forward-looking guard for the day `Options` gains a second Required field, and
  documents the pattern for `apply.Opts` and `keepalive.Record`, which have no at-start call of
  their own. A host that wants a *live* check of `Options` calls `Options.Check()` itself, before
  `New`, not after — `New`'s panic already forces the one Required field that exists today.

`apply.Opts` and `keepalive.Record` carry no at-start hook in this library — a host that builds a
`keepalive.Record` directly (not through `Keeper.Touch`) calls `Check()` on its own wiring, at a
point of its choosing.

`tooldefer.StateOptions` is not classified (#1850). Its 3 fields (`HistDB`, `SeedDB`, `Retention`) are
stores and a limit where nil or zero is a normal input: no database means memory only, no seed
means no seed, and a non-positive retention uses the default. No field is a forgotten hook, so
`Check()` would never report anything.

This classifies and reports only; it changes no request-path behavior. A host-side conformance
test that asserts `Check()` is empty on its real inputs (so a new Required field fails that host's
CI until it wires it) is each host's own addition, tracked per host (#1796).

## The component model

Two interfaces, split by **lossiness**, so reversibility is type-enforced:

```mermaid
classDiagram
  class Component {
    <<interface>>
    Name() string
    Enabled(ctx) bool
  }
  class Reformat {
    <<interface>>
    Reformat(req, rep, ctx) error
  }
  class Offload {
    <<interface>>
    Offload(req, rep, ctx) (cacheKeys, error)
  }
  Component <|-- Reformat
  Component <|-- Offload
  note for Reformat "lossless: repack in place, nothing to stash"
  note for Offload "drops bytes: MUST return a cache_key proving the original was stashed"
```

Optional capability interfaces a component may also implement: `Configurable` (receives its
YAML block as bytes), `NeedsModel` (declares it calls a cheap LLM — the model client is not
yet wired).

- **Reformat** = lossless repack (`format` re-encodes JSON compact; `cacheinject` adds
  `cache_control`). No information leaves the
  wire, so nothing is stashed.
- **Offload** = lossy-but-reversible. It drops bytes and returns the `cache_keys` under which
  it stashed the originals. If it shrinks the request but returns no keys, the pipeline treats
  it as a **failed offload and reverts** — you cannot silently lose data. Returning no keys and
  leaving the request unchanged is a legitimate no-op (`rep.Skipped`).

## The pipeline: fail-open, never-worse

`Pipeline.Run` walks components in config order. Each is isolated by a snapshot/restore guard
around a per-component `Report`. Token counts are measured on **message content text** (what
the model reads), not the JSON envelope — so `cacheinject` adding `cache_control` bytes never
looks "worse".

```mermaid
flowchart TD
  START([Run]) --> BYP{ctx.Bypass?}
  BYP -->|yes| DONE([return, tokens unchanged])
  BYP -->|no| LOOP{next component}
  LOOP -->|enabled?| EN{Enabled ctx}
  EN -->|no| LOOP
  EN -->|yes| SNAP[snapshot messages]
  SNAP --> RUN[dispatch by type:<br/>Reformat / Offload]
  RUN --> CHK{outcome}
  CHK -->|panic or error| REV[restore snapshot<br/>Reverted=true]
  CHK -->|offload dropped bytes<br/>but no cache_key| REV
  CHK -->|tokens grew| REV
  CHK -->|ok| KEEP[keep change<br/>record Saved]
  REV --> LOOP
  KEEP --> LOOP
  LOOP -->|done| EMIT[emit Reports + RunReport]
  EMIT --> DONE
```

Revert conditions (each reverts only that component; the run continues):
1. the component **panicked or returned an error**;
2. an **Offload dropped content but returned no cache_key** (reversibility would be broken);
3. the component **grew** the request (never-worse).

A component registered but implementing neither interface is skipped, not failed.

## Wire ↔ pipeline: `apply.Body`

Both hosts funnel through `apply.Body(ctx, pipe, store, provider, body, session, bypass)`.
It never mutates fields the pipeline didn't touch — **byte-lossless for everything else**.

```mermaid
sequenceDiagram
  participant Host
  participant apply as apply.Body
  participant Pipe as Pipeline
  Host->>apply: raw body + provider + session
  apply->>apply: gjson extract messages[]
  apply->>apply: normalize → []ChatMessage + write-back slots
  apply->>Pipe: Run(chat, ctx)
  Pipe-->>apply: mutated messages
  apply->>apply: per message: unchanged → keep bytes,<br/>changed & lossless round-trip → sjson splice,<br/>changed & metadata-only → sjson key write on raw bytes,<br/>else discard + count
  apply-->>Host: rewritten body (or original, fail open)
```

**Provider normalization.** Components expect OpenAI-shaped tool outputs (`role:"tool"`,
string content). The Anthropic Messages API carries tool outputs as `tool_result` blocks
*inside* user messages — a shape bifrost's schema cannot represent. So for Anthropic requests
`apply` expands each string `tool_result` block into a synthetic `role:tool` message, runs the
pipeline, then splices each rewritten output back into its exact source block via `sjson`.
Non-string tool_result content is skipped (never lose non-text). A whole-message change is only
spliced back if bifrost round-trips that message losslessly (`jsonEqual`); otherwise the change
is discarded — correctness over the marginal saving.

**The metadata exception.** bifrost drops `tool_use.id/name/input` on unmarshal, so every
Anthropic assistant turn carrying a `tool_use` is non-round-trippable — and those are exactly the
messages `cacheinject` marks, which made the round-trip guard alone turn `cacheinject` into a
no-op. So `apply/metawrite.go` adds a narrow path: when a component's *only* change to a message is
an added `cache_control` key, that key is written directly onto the original raw bytes via `sjson`
at its exact path, rather than requiring a full message round-trip. Any other kind of change is
still discarded.

**Discards are attributed.** `Pipeline.RecordDiscards` charges each thrown-away change back to the
component that made it, surfacing as `discarded_changes` / `top_discarded` in `/stats` — so a
mutated-then-discarded component isn't indistinguishable from a working one.

**Breakpoint budgeting is a host job.** The provider caps `cache_control` at 4 across `system` +
`tools` + `messages` together, and a component sees none of the first two (nor a `cache_control` on
a `tool_result` block, which `normalize` strips when rebuilding synthetic tool messages). `apply`
counts existing breakpoints from the raw body (`wireBreakpoints`) and passes the total as
`Ctx.ExistingBreakpoints`, so a component doesn't undercount what's already spent.

If a component changes the message *count* (none of the v1 set does), the slot map no longer
aligns, so `apply` forwards the original untouched.

Diagnostics: `CG_LOG_LEVEL=debug` logs every component's decision; `CONTEXT_GURU_DUMP=<file>`
appends a before→after JSON record per rewritten message.

## Reversibility: marker + expand loop

Offload writes a `<<cg:HASH>>` marker in place of dropped content and calls `store.Put(HASH, original)`.
The host injects a model-callable `context_guru_expand(id)` tool. The **continuation loop** is host
glue (it must re-invoke upstream); the marker format, tool def, response parsing and continuation
builder are shared in `expand/`.

```mermaid
sequenceDiagram
  participant M as Model
  participant Host
  participant Store
  participant Up as Upstream
  Host->>Up: request (content replaced by <<cg:HASH>> + expand tool)
  Up-->>Host: response calls context_guru_expand(id=HASH)
  Host->>Store: Resolve(HASH)
  Store-->>Host: original bytes
  Host->>Up: append assistant tool-call + tool_result(original), re-invoke
  Up-->>M: final answer with full content in hand
  Note over Host,Up: capped at 3 rounds — if the model also calls another tool,<br/>the loop bails and returns the response as-is
```

An expired/evicted original resolves to an explicit placeholder rather than being omitted (the
provider requires one `tool_result` per `tool_call_id`). A miss silently turns a lossless offload
lossy — the known TTL edge, much narrower now the TTL slides on every read (see
[Freeze lifetime](#freeze-lifetime-and-which-way-to-fail)).

## State: the Store

One `Store` interface, in-memory TTL+LRU default (both hosts share it). Defaults: **10000s sliding
TTL, 5000 entries, a 256 MiB rewind reserve, 100 sticky sessions**. It carries, keyed per session:

- **Rewind** — `cache_key → original bytes` (what the expand loop resolves). Held in a reserve
  that **refuses** rather than evicting a live payload, because the marker naming it has already
  been sent: see the [config reference](reference/reference.md#store).
- **Sticky** — the set of content ids already reduced on prior turns (for byte-stable output
  across turns; scaffolding for cache stability).

SQLite/Redis slot in behind the same interface when a durable/multi-replica deployment is real.

### Freeze lifetime, and which way to fail

The TTL exists to reclaim state for **finished** sessions. Applying it to a *live* one is a bug
with a price tag: a frozen compaction (the exact replacement bytes an offloader must replay so an
already-cached message stays byte-identical) that dies mid-task makes that message flip
representation inside the provider's cached prefix, and the whole suffix is re-written at cache-write
rates. So the store treats a *read* as proof of life: TTL is sliding (`Get` refreshes `expires`,
not just LRU recency), the default is 10000s (long enough for a multi-hour agent task), and replay
decisions (`cg:frz:`, `cg:res:`, `cg:len:`) are pinned against LRU eviction — capped at half the
entry budget so one session can't starve the rewind stashes the expand loop needs.

**The fail direction inverts for an established compaction.** Fail-open normally means "forward the
original", which is right for a *new* compaction. But once the provider has cached the compacted
bytes, forwarding the original **is** the destructive act. So the store keeps the fact that a freeze
was dropped, and re-derives it even at depth where the replacement is a pure function of
`(content, config)` — `mask` and `failed_run` qualify, since their output depends only on content
and never on position. `extract_llm` is excluded: its replacement is a sampled model output, so
re-deriving could splice *different* bytes into an already-cached prefix, which is the exact
corruption this repair exists to prevent — a lost `extract_llm` decision simply forwards the
message verbatim instead.

### The one turn where depth is free: `cold_cache`

The tail gate protects the provider's cached prefix. On a turn whose prompt cache has **provably
expired** there is no prefix left to protect, so restricting a deterministic offloader to the tail
buys nothing on exactly the most expensive turns there are. `mask`, `failed_run` and `collapse`
therefore take a `cold_cache` option, **on by default** since 2026-08: when the session's own
message prefix is provably cold, it lifts the depth restriction for new decisions, which are then
frozen and replayed byte-for-byte on every later warm turn.

The predictor is deliberately conservative (an upper bound, never a guess), because the two errors
aren't symmetric: a missed cold turn only forgoes a saving, but a wrong cold reading forces a
cache-write of the whole suffix at roughly 12.5x the cache-read price. Only components whose
replacement is a pure function of `(content, config)` may opt in, for the same reason — the bytes
decided at depth on a cold turn must be re-derivable on every later warm turn.

The full measurement (the −$708 false-positive case that shaped the guard, the session-aliasing
edge cases the "cold" predicate has to survive, and the measured token deltas across corpora) is a
research write-up, not core design — see
[KV-cache TTL predictor: summary](results/kv-ttl-predictor-summary.md) and its companion pages for
the deep dive.

`/stats` reports `frozen_hits`, `frozen_misses`, `frozen_dropped`, `frozen_repaired`, and
`frozen_flips` (= dropped − repaired; should be 0) as the cache-write cost line. See
[Routes](reference/reference.md#freeze-replay-health).

The related fail-*open* on `MaxCachedIdx`: `prevLen` returning 0 on a store miss yields
`MaxCachedIdx = -1`, and `Ctx.TailOnly` then permits mutating any index (measured on 11.2% of
Terminal-Bench requests). `cg:len:` is now pinned and the sliding TTL keeps it alive, so it
no longer expires mid-session — but inverting `TailOnly` to fail *closed* is a separate change.

## Keep-alive: the cache strategy comes first

The cache strategy decides how long the cache stays warm after the user's last turn (for example
2 pings at 240 s and 480 s, or 1 ping at 59 minutes on the 1-hour tier). **Nothing the keep-alive
sends may shorten that.**

- **A request sent in place of a ping** (the sweep question, the summarizer's substitute, any future
  one) may replace a planned ping **only when it renews the same cache entry** the plain ping renews.
- **After a tool-result turn it does** (since #777): the request keeps the turn's breakpoint, so it
  reads and renews the turn's entry.
- **After a text turn it does not.** The provider renews an entry that ends at a text turn only for
  the exact same request. A request that appends a question is not that request.
- **When it cannot renew the entry,** every planned ping stays plain. The request goes out once,
  after the last planned ping, and nothing goes out after it. A user who comes back inside the
  strategy's warm period is covered exactly as without it. A user who comes back later pays the
  re-write the strategy would have paid anyway.
- **A client compaction is no ping target** (#1843). The request is the whole old history plus a
  "summarize this" turn. The next request starts from the client's short summary and shares no
  prefix with it. A ping would renew a prefix that no request reads. `keepalive.Record.Compaction`
  (`TouchInput.Compaction`) makes the keeper track nothing for an accepted compaction and drop the
  thread's older target. The check runs after the consent check, so a tenant that is not opted in
  is not affected. The host sets the flag from `agent.IsClientCompaction`: the proxy passes `serve`'s
  `agentCompaction`, and `apply` sets `Ctx.ClientCompaction` from the same call. **A host with its own
  Touch call, such as Cortex, must pass the flag in `TouchInput.Compaction`.** Without it the keeper
  pings as before. The flag never stops a ping on the thread's live prefix: that prefix is the one the
  next request after the summary builds. A failed compaction records nothing, as any failed request.
  The counter is `compaction_skipped` in the keeper's stats. It counts only a thread the keeper could
  have pinged.
- **Which request takes that slot.** One slot, 30 s before the normal hold deadline: 210 s after the
  last ping at the 5-minute defaults. **The hold limit never changes.** One request only, and
  nothing after it. A missed slot is never sent late. The slot gets the same route-breaker and
  dead-credential check as a planned ping.
- **When a summary is due, only the summary goes**, even if it declines. The sweep question does not
  go in that span: after a declined summary it could pay a cache write, the same problem as the ping.
  The sweep question takes the slot only when no summary is due.
- **A `cache_state: pre_expiry` summary at that slot.** For this one request only, its pre-expiry
  window widens to cover the slot, so it runs about 90 s before the cache expires instead of in the
  usual last 64 s. A summary that takes a planned ping keeps the #715 / #717 window.
- "Text turn" is read from metadata only: the role and block type of the held request's last
  non-system message. It is an internal flag on the held entry, not a published metric. It never
  applies on OpenAI, whose cache has no breakpoints and no text-turn rule.

History: #716 measured the miss, #776 / #777 / #779 fixed it, #778 measures it before each release.
`keepalive/sweeptextturn_test.go` and `keepalive/summarytextturn_test.go` guard the rule for every
substitute kind.

### One source for the cache lifetime

No code writes "5 minutes", "30 minutes" or "1 hour" for a provider's cache lifetime. Two places hold the
facts:

- **The table:** `modelinfo.CacheLifetime(provider, model, oneHour)`. `apply.EntryLifetime(CacheFacts)` and
  `apply.IsCold` are the one decision that wraps it; every reader (the cold check, the keeper, the dashboard)
  calls them. It gives the lifetime for a provider, a model and a tier. A
  provider with a fixed lifetime (OpenAI GPT-5.6+, 30 minutes) ignores the tier.
- **The tier of the last touch:** the `cg:seen:<alias>` clock records the time of the last touch of the
  entry. A keep-alive request that left the entry at the 1-hour tier writes `<ms>:1h`. A real request, or a
  5-minute touch, writes the plain `<ms>`. So the tier lasts until the next touch, and a 5-minute
  touch moves the entry back (#1258). The cold check reads both (#1350). It counts the lifetime of that
  tier from the touch. Without this, 5 minutes after a 1-hour ping the check read "cold" on a warm
  entry, and a cold-only cut made the provider write the whole prefix again.

That value is the **only** record of the fact "the last touch of this thread was a 1-hour ping" (#1365).
The keeper sends no 1-hour ping on its own (the read switch keeps the entry on Haiku 5.5 but not on Opus 5.5). A ping whose body carries 1-hour markers still
comes from a manual press on a thread that wrote at 1 hour. The cold check reads the record. Each event writes the store record once:

| Event | Write |
| --- | --- |
| a 1-hour ping | `<ms>:1h` (an older version also wrote `:<tag>`, a hash of the route; the reader ignores it) |
| a real request (before the forward) | `<ms>` or, over a standing ping, `<ms>^<pingMs>#<seq>` (the carry; `<seq>` numbers the request) |
| a real request sent at 1 hour (`OneHourFirst`), before the forward | `<ms>#<seq>~1h`, or `<ms>^<pingMs>#<seq>~1h` over a standing ping: a pending mark. It is no tier yet (#1654) |
| an accepted real request | the carry that request wrote ends: `<ms>` (`apply.ConfirmRealTouch`, by the request's own clock time) |
| an accepted real request sent at 1 hour | the pending mark becomes `<ms>:1h`, the same record as a 1-hour ping (`apply.ConfirmRealTouch`) |
| a failed real request | nothing: the carry stays, the ping's hour runs on. A pending mark is never confirmed, so it earns no tier |
| a 5-minute touch, a manual press | `<ms>` |

Reads do not slide the store's TTL (`store.PeekValue`): asking is not a touch.

## Identify the client

`agent.Identify(h http.Header) agent.Client` names the client behind a request. It reads the User-Agent and each client's own marks. It does not read the route path: Claude Code, Codex, OpenCode and Pi share routes, and a host can mount routes elsewhere. The path registry stays for an agent that owns a route (Bob's gateway).

- **Fields.** `Label` is the dashboard family. `Name` is the narrow identity that rules key on (`claude`, `bob`, `codex`, `opencode`, `pi`, or empty). `SDK` is the User-Agent family: for Pi it is the provider SDK's token, for the others it equals `Label`. `Entrypoint`, `SessionID`, `AgentID`, `AgentIDHeader`, `ParentID` come from headers.
- **Nil or empty header.** The result is the generic client: `Label` and `SDK` are "unknown", all else is empty. A host that passes no headers gets today's behavior.
- **Which field to read.** Take `Label` when the harness matters (the dashboard). The prediction model's agent feature reads `Client.ModelAgent(provider)` (`agent.ModelAgentOf(label, provider)`) on live requests, and `agent.ModelAgentOf` on stored rows, (`proxy/dashcapture.go`, `proxy/predictive.go`, `campaign/replay.go`), so the two values are equal for one request. Never pass the raw User-Agent to the model.
- **Proxy.** It calls `agent.Identify(r.Header)` once per request (`identify` in `proxy/clientid.go`) and uses the `Client`. It holds no client rules.
- **Bifrost adapter.** The transport must pass the request headers to `Identify`. A host that cannot pass them gets the generic client.
- **Cortex.** Call `apply.ExplicitSessionFor(pctx.Headers, nil, cl, body)`, where `cl` is `agent.Identify(pctx.Headers)`. It runs the full session-id order for you (see [Session keying](#session-keying)). Pass `route=nil` because Cortex has no route agent. When `pctx.SessionID` is set, pass it as the `apply.SessionHeader` value: the header wins over every other id (the body's `user_id`/`taskId`, a route agent id, and the client's own id), so Cortex's own session id takes precedence over, for example, a Codex `session-id` header on the same request. This is a precedence change from the order Cortex used before this doc update, where the client's own id won and `pctx.SessionID` only filled the gap when no other id was present — get a human developer's yes before shipping it, since it changes the session key a request with both ids resolves to. Do not reimplement the order by hand.
- **Library code** (`thread`, the compaction point, `waitcause`) takes the `Client` as a parameter, not a raw User-Agent.

### Readers of the client label

| Reader | Reads | Why |
|---|---|---|
| Dashboard request rows (`Event.Agent`, filters) | `Label` (`pi`) | the user wants the harness |
| Keep-alive ping rows (`main_run.go`, from `Record.Identity`) | `Label` (`pi`) | a ping row and a request row of one client carry the same label, so the agent filter does not split them. A Pi ping row said the SDK token before. |
| Trace spans (`proxy/recexport.go`, `internal/record`) | `Label`; no client gives `unknown` | a recorded session names its real client. Every span said `claude-code` before. |
| Prediction model, live (`LiveFacts.Agent`, `predictiveDecide`) | `Client.ModelAgent(provider)` | the same value training reads (#1349). A raw User-Agent never matched the one-hots. |
| Prediction model, stored rows (`campaign/replay.go`) | `agent.ModelAgentOf(label, provider)` | a stored Pi row says `pi`; the provider column gives a token back (`openai`, `anthropic`, or the provider string) |
| Compaction point (`compactionpoint.ClientOf`, called by `lifecycle.CompactionSource.For`) | `Name` | Pi and OpenCode have no setting |
| Entry point on the row | `Entrypoint` | Pi gets `other` |
| `dash/kvcache.go` (offline rows) | `Label` | the provider is its own column in the same row |

Rule: logic that depends on the provider reads the raw User-Agent, `SDK` or the provider field, never `Label`. One exception: the prediction model reads `Label` through `Client.ModelAgent(provider)`, which adds the provider back for Pi (see the "Prediction model, live" row above). A new reader picks one and adds a row here.

## Session keying

`session.Resolve(explicit, system, firstUser)`: an explicit host id wins; otherwise a stable
`sha256(system + firstUser)[:16]` so two turns of one conversation land on the same key.
Explicit id sources: proxy header `x-context-guru-session`, then the agent's own id in the request
metadata (`user_id` from Claude Code, `taskId` from Bob Shell; `session.Explicit`), then, on Bob's
model route only, the Bob IDE's `X-Task-Id` header (`agent/bob`, through `agent.Agent.SessionID`); then Codex's
`session-id` header (`agent/codex`, `codex.Identify`: read only when the User-Agent or `originator` starts with
`codex`, on any route, so the bifrost adapter and Cortex can call it on their own paths); the external
plugin's `pctx.Session`; eval-containers stamps it in the gateway. The bifrost adapter uses
`session.ExplicitStrict`: it takes `user_id` only in Claude Code's JSON form, because a plain
`user_id` may name a user, not a conversation.

A host with the request headers does not hand-roll this order. Call
`apply.ExplicitSessionFor(headers, route, cl, body)` and pass its return value into `apply` as
`Opts.Session`. If a route agent id or the client's own id is present, the function reads the body's
`user_id`/`taskId` itself (through `ExplicitSession`) before falling to that id, so it already runs
the full order. If neither is present, it returns the header as-is without touching the body; `apply`
reads the body on the host's behalf later, the same way for every host, once it has `Opts.Session`
(`sessionIDFrom`). Either way the end-to-end order every host gets is the full one above. `cl` is
`agent.Identify(headers)`. A host with no route agent (for example Cortex) passes `route=nil`. The
bifrost adapter is the one exception: it keeps calling `session.ExplicitStrict` by hand instead,
because `ExplicitSessionFor` takes a plain `user_id` as a conversation id and the adapter must not
(see above).

## Metrics

The pipeline depends only on the `Emitter` interface (`Component(Report)` + `Run(RunReport)`),
so it has no telemetry-backend dependency. Implementations: `Slog` (logs in `context_engineering.*`
vocabulary), `Aggregator` (in-process rollups behind `/stats`), `Tee` (fan-out), `NopEmitter`.

`/stats` savings are **token-weighted** (Σ saved / Σ before), not a mean of per-request percentages.
It also reports:
- `wasted_tokens` / `bounces` / `adjusted_saved` — content offloaded then re-served via expand (a
  premature offload), and saved minus wasted;
- `top_passthrough` — components that ran but never changed a request: dead weight to drop;
- `discarded_changes` (per component) / `top_discarded` — changes the writeback layer threw away;
- `sse_streamed` / `sse_buffered` / `sse_buffered_pct` / `sse_expand_after_stream` /
  `sse_ttfb_ms_avg` / `sse_ttfb_ms_avg_buffered` — streaming health, since a response that opens
  with an expand call must be buffered whole for the continuation loop to inspect;
- `frozen_hits` / `frozen_misses` / `frozen_dropped` / `frozen_repaired` / `frozen_flips` — the
  cache-write cost line (see [Freeze lifetime](#freeze-lifetime-and-which-way-to-fail));
- `cmdfilter_families` / `cmdfilter_filters` / `cmdfilter_selector_misses` — which command families
  and filters pay off, and which output shapes matched nothing;
- `saved_tokens` vs `saved_tokens_unique` and `overcount_ratio` — cumulative vs distinct (the agent
  re-sends history every turn, so cumulative double-counts; quote the unique one);
- `mode` / `sync_enforced`, and the `potential_*` / `projected_*` observe namespace;
- the four provider-billed token tiers (`fresh_input_tokens`, `cache_read_tokens`,
  `cache_write_tokens`, `output_tokens`), plus `attempted_tokens` / `frozen_tokens` and the two
  ratios derived from them (`savings_pct_attempted`, `savings_pct_new_input`).

`/stats` is **append-only by contract** — `deploy/harbor/*.py` parses it for every published
benchmark result, so a rename would invalidate the reproduction path silently. The full field list
is in [Routes](reference/reference.md#get-stats).

## Operating modes

Two modes, set explicitly by `mode:` (or `--mode` / `MODE`) and threaded onto
`components.Ctx` as `Ctx.Mode`, whose zero value resolves to `sync`. Never inferred. `sync`
reproduces pre-mode behavior byte for byte; a golden test compares the two entry points' output.
An `async` mode is implemented on a held branch and is **not** available — the loader accepts
only `sync` and `observe`.

See [Operating modes](how-to/operating-modes.md) for the operator's view. What follows is
the mechanism.

### Observe

The request path does **not** run the pipeline, and skips `expand.Inject` too, so no code path in
observe mode can alter a forwarded body. The off-path copy runs against `Handler.shadow`, observe's
own store: persistent (so a freeze can be replayed across later turns, where most of the sustained
saving lives) and disjoint from the live store (a decision observe made must never be replayable by
a real request). It also shares the `Tracker`, so its projection is gated by the same cached-prefix
boundary an enforcing mode would use — without that, the projection overstates savings.

Measurements run on `modes.Pool`, a bounded queue with a fixed set of drain goroutines: dedup by
key, drop-and-count rather than block when full, and fail-open on every path including a panicking
job.

### The cached-prefix boundary

`modes.Tracker` holds, per session, how many normalized messages the previous turn carried — the
boundary above which offloaders may mutate (`Ctx.MaxCachedIdx`). It is read and updated in one
locked call per turn, closing a race where two concurrent turns of one session could otherwise leave
the boundary describing neither. A boundary that's too high lets an offloader mutate content the
provider already cached, forcing a cache-write of the suffix; a shorter transcript under the same
key is the agent's own compaction, so the boundary resets to 0 and the new prefix is measured from
there. After a proxy restart the tracker's records are gone but the provider's cache entries are
not, so the first request of a thread the tracker no longer remembers reads as all-cached — but
only while that thread's cached prefix was last refreshed inside the request's cache lifetime
(5 minutes, 30 minutes on any OpenAI model, 1 hour on the extended tier). A refresh is the
thread's own last request or a keep-alive ping that read or wrote the cache, under either session id the
conversation uses (an explicit header on some turns, a content-derived id on others). The
refresh time comes from the dashboard's recorder, which reloads it per thread at startup; with
the dashboard off the fallback is the proxy's start time, and `--restart-grace=false` switches
the rule off in every case.

The recorder learns a refresh under BOTH session ids a conversation uses: the request's own
id, and the alias id — the id a HEADERLESS turn of the same body runs under: the metadata
session id when the body carries one (`metadata.user_id`, `metadata.taskId`), else the
content hash of the transformed head. One rule resolves it on both sides (`apply.graceAliasID`
on the ask side, `apply.EnforcedSessionIDFor`'s empty-explicit-id path on the record side,
over the pipeline's own envelope transform — because toolfilter's skills half rewrites the
head message the session hash reads, and a hash of the pristine body is a key no request
ever derives; the record side stores the alias on the row). That is what makes the alias
widening hold in both directions — a headerless turn asks for the alias id alone, because
its own derived id IS the alias, so the header turns' warmth must already sit under that
key. The cold decision's own alias clocks (idle, TTL) still key on the bare content hash
and do not bridge to a metadata id — old behavior, unchanged by #766. The startup seed
recovers both keys from the requests table, with two limits: a row written before the alias
column existed has no alias to recover, so a seesaw-id tenant's first headerless request
after an UPGRADE can read as expired (one turn, once), and a keep-alive ping carries no body
to derive an alias from, so a ping refreshes only the id it ran under. In hosted mode a
tenant running observe mode gets the start-time fallback instead of the lookup: its rows
carry no session id, so the lookup declines that tenant's keys rather than answering every
one with a miss.

The recorder holds that refresh time in a bounded map. Pruning runs only once it passes 20,000
entries, by age (two silent hours); if even that frees nothing, the last resort empties the map
wholesale. Every thread then reads as new until its next request refreshes it again, so the
first request of a warm thread is editable — a lost saving for one turn, never a wrong rewrite
in the other direction.

### Fail-open per mode

- `sync`: `apply` has a top-level recover, the pipeline has a per-component one, and the proxy
  backstops the whole pre-forward block — the pristine inbound body is always a valid fallback.
- `observe`: the forwarded body *is* the input, so there is nothing for a failure to damage.

## Observability: the dashboard store (D11)

`Aggregator` answers "what is happening now" and forgets everything on restart. The
[dashboard](dashboard.md) answers "what happened, and was it worth it" — which needs
durability, filtering and per-request detail. It is a **separate, additive layer**: the
aggregator is untouched and stays the fast in-process counter.

```mermaid
flowchart LR
  H[chat handler] -->|apply.BodyOpts| P[pipeline]
  P --> U[upstream]
  U --> C[client]
  H -. one struct,<br/>one non-blocking send .-> Q[[capture channel<br/>buffered · drops + counts]]
  Q --> W[writer goroutine<br/>batched transaction]
  W --> DB[(SQLite · WAL<br/>requests<br/>request_components<br/>request_content)]
  W --> S[SSE hub<br/>write timeout + eviction]
  DB --> A[/api/*<br/>filters · keyset paging · query-time buckets/]
  S --> A
  A --> UI[go:embed single-page UI]
```

Key decisions, and what each refuses:

- **Capture is off the hot path, and drops rather than blocks.** The handler does one
  non-blocking channel send; everything expensive (redaction, gzip, the DB insert, the SSE
  fan-out) happens on a separate writer goroutine. *Refuses:* observability that can add latency
  to, or fail, a request.
- **`apply.BodyOpts` is the capture point**, so the rewrite is byte-identical whether or not
  anyone is looking. *Refuses:* a parallel accounting path that could disagree with the
  pipeline's own.
- **Redaction before the database, never on read.** Request headers are never captured at all.
  Config keys are allowlisted, with credential-named keys always withheld. Captured message
  content can't be allowlisted (it's arbitrary agent output), so it gets pattern-based
  scrubbing — an imperfect, best-effort mechanism, which is why capture is gated behind two
  switches that both default differently: an operator-wide `--dashboard-content` (off by
  default) and a per-tenant consent flag behind it (on by default once the operator opens
  theirs). Either switch alone stops the writes.
- **Percentages at read time, cost at write time.** Ratios are derived per query; costs are
  priced when the row is written, so history doesn't reprice when a model's rate changes.
- **No rollup tables.** Time series are bucketed in SQL at query time.

Timestamps are epoch milliseconds throughout. Per-request content and effective configuration
are served to loopback/trusted CIDR only; aggregates are open.

## Config & registry

One strict YAML struct serves both hosts. `pipeline:` is an ordered name-list (order +
enablement); each component's typed block lives under `components:<name>` and is handed to its
constructor verbatim. A `preset` expands to a default pipeline; explicit fields override it.
Unknown keys are rejected.

```yaml
preset: conservative
pipeline: [format, dedup, failed_run, cmdfilter]   # order + enable
components:
  collapse:   { max_tokens: 2000, head_lines: 20, tail_lines: 20 }
  smartcrush: { min_items: 5, keep_first: 3, keep_last: 2 }
store: { ttl_seconds: 10000, max_entries: 5000 }
```

A component registers its constructor + config type via `init()`; adding one makes it
YAML-configurable with no core edit. See [components.md](components.md) for presets and every
component's config.

## LLM components

Most components are deterministic. Two call an LLM: `extract_llm` (`strategy: code`, a Starlark
filter run in a sandbox) and `summarize` (whole-transcript summary). The deterministic `extract` is a
separate component and never calls a model. They implement `NeedsModel` and
call `Ctx.Model` — a `ModelSpec` the host resolves per request:

```mermaid
flowchart LR
  cfg["component config<br/>model.source"] --> res{"ModelSpec.For(source)"}
  res -->|incoming| inc["Incoming: request's own<br/>model + upstream + key<br/>(built in proxy.chat)"]
  res -->|config| stat["Static: cheap model<br/>(CHEAP_MODEL* env)"]
  res -->|nil| deg["degrade: extract_llm→no-op,<br/>summarize→no-op"]
  inc --> complete["Model.Complete(ctx, prompt)"]
  stat --> complete
```

- **`incoming`** (default) reuses the proxied request's model + the gateway's key — zero extra config,
  works through the eval-containers gateway. **`config`** uses a dedicated cheap model (`cheapmodel.Anthropic`/`OpenAI`, pinned on the host's
  `dispatch.Dispatcher`). The external plugin host offers only `config` (its incoming key is a placeholder).
- The call is synchronous in the request path (in `sync` mode; in `observe` it happens off-path), so
  it's bounded (short timeout, retry) and **fail-open**: any error reverts the component (pipeline
  guarantee), and a missing model degrades gracefully.
- Reversibility is unchanged — the LLM output is still stashed under a `<<cg:HASH>>` marker for `expand`.

## Compaction point and rates for a host

A host (the proxy, Cortex) does not port the choice of `CompactionPoint` and the rates. It passes its
own settings and the request to two library entry points, then sets the result on `apply.Opts`.

1. **Compaction point.** Fill `lifecycle.CompactionSource`. Fill it once at start-up when `UserSettings` is fixed, and for each request when it is not (the proxy: it depends on the request). Call `For` for each request.
   - `UserSettings`: `true` for a local host and a real request. `false` for a hosted host.
   - `Settings`: the user's own client settings, read once. The host opens the files, because only the host can.
     Use `compactionpoint.ReadClaude`, `ReadBob` and `ReadCodex`, and pass your own `Open`.
   - `BobWindow`: Bob's own window for a model, or `nil`.
   - `Operator`: the `modelinfo.Resolver` with the operator's `compaction_point`, or `nil`.
   - `For(ctx, cl, model, window) compactionpoint.Point`: `cl` is `agent.Identify(headers)`. The order is the
     user's setting for that client, then the point learned from the client's own compactions (`Learned`, #1629), then the operator's value, then the assumption for a Claude Code model with a native 1M window (`ClaudeAssumed`, #1629), then the built-in table.
   - `LearnStore`, `Route`, `Learner`: the tenant's store, `lifecycle.LearnRoute(provider, upstreamPath)` and the clock. Nil learns nothing. On the write side, set `Fin.Compaction`, `Fin.Learn` (`compactionpoint.LearnKeyFor`) from the flag chat worked out once on the original body (`agent.IsClientCompaction`).
   - Set `Opts.CompactionPoint = p.Tokens(window)` and `Opts.CompactionPointSource = string(p.Source)` and `Opts.CompactionPointKind = p.Kind()`.
   After the run, `Trace.Limits.ForAccountant()` gives the `RequestMeta.Window` and `RequestMeta.CompactionPoint` for the accountant. Copy both and add no rule.
2. **Rates.** Call `self, byModel := lifecycle.RequestRates(selfCtx, forCtx, pricer, model)`. Set
   `Opts.SelfRates = self` and `Opts.RatesFor = byModel`. They come from the pricer the bill uses.
   `selfCtx` prices the request's model now. `byModel` keeps `forCtx` for later lookups. A host with one
   context passes it twice. A `nil` pricer gives the zero `self` and a `nil` `byModel` ("unknown").
