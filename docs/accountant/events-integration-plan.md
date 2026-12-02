# Events integration plan

Plan for wiring `accountant/events` (see accountant's `docs/events/events.md`, which the pinned
`v0.16.0` tag already carries, and `docs/events/implementation-plan.md`, Phase 2, which exists
only on accountant's `main`) into context-guru. The `events` module itself is done and merged
into `accountant` main; this repo does not yet depend on it. Not started; nothing here is
committed behavior.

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

- [ ] `config/config.go`: add `Events EventsConfig` with `Enabled bool`, `Endpoint`, `Token`,
      `HashKeyFile`, `HashKeyID`. Validate in a new `EventsConfig.validate()`, called the same way
      `CacheConfig.validate()` is.
- [ ] A persisted `service.instance.id` for the events producer: reuse
      `proxyapp/metricspush.MachineID(path)` (a second call with its own path, or share the one
      `metricspush` already keeps) rather than building a new persisted-id mechanism.
- [ ] New `events` host package (name TBD, avoid colliding with `accountant/events`): build
      `LoggerProvider` + OTLP/HTTP logs exporter + `events.NewProducer`/`ResourceAttributes`,
      construct the `events.Emitter`. Mirror `metricspush.Start/Shutdown`'s shape. Return a no-op
      when `Events.Enabled` is false, same as `metricspush` does when disabled.
- [ ] `proxyapp/main_run.go`: add `defer emitter.Close()` alongside the existing
      `defer stopMetrics()` / `defer traceRec.Close()` deferred-shutdown chain.

## Sub-plan B — timing points (the largest build; no existing per-request timing struct)

Today only `capStart` (`proxy/proxy.go:1323`, inside `chat`, "one moment for the dashboard row
and the accountant's At") and first-byte (`streamRecOn`'s `firstByte = time.Now()`,
`proxy/proxy.go:2452`) exist on the chat request path. `reqStart` (`proxy/proxy.go:1747`) is a
second point, taken after the pipeline already ran, per that line's own comment — not a raw
request-start time. (`proxy/proxy.go`'s only `start := time.Now()`, line 909, is inside the
unrelated `/compact` handler, not on the chat path; do not anchor on it.) There is no forward, connect, or
first-token point anywhere on the chat path. `predictive.go`'s `pc.pending[tk]` already keeps a
per-thread previous start/end, which the new per-thread "previous t0 / response end" memory for
the §6.4 gaps can extend rather than duplicate.

- [ ] Define a per-request timing struct (new) carrying t0, last-request-byte, forward, connect,
      first-byte, first-token, end.
- [ ] Add the forward/connect/first-token capture points along the existing request path in
      `proxy/proxy.go` (near `capStart` and `reqStart`).
- [ ] Extend (not duplicate) `predictive.go`'s `pc.pending[tk]` per-thread memory to also carry
      the previous forwarded body's t0/end, for the §6.4 timing-gap fields.

## Sub-plan C — HostFacts fill, Ping, Signal

- [ ] Fill `events.HostFacts` / `PingHostFacts` from the facts already available at the existing
      `proxy/accountant_wire.go` hook (`accCompute`, `capture.accEnd`/`accRun`), which holds
      `thread.Result`, the forwarded body, `Usage`, and `accountant.Result` after a request
      completes. By CLAUDE.md's Cortex test, the *mapping* from those library types to
      `HostFacts` is business logic Cortex would otherwise have to copy — it belongs in a
      library package (for example `accrec` or `lifecycle`), called from the existing
      `proxy/accountant_wire.go` hook, the same shape the plan already uses for `Ping`'s sink
      interface (`KeepAliveEmitter.KeepAlivePing`, `components/component.go:1352`). The PR that
      does this fill must state why it cannot live in a library package if it ends up in `proxy/`
      anyway.
- [ ] Emit `events.Ping` from the `KeepAlivePing(KeepAliveReport)` sink
      (`components/component.go:1352`), fed from `keepalive/keeper.go`, `substitute.go`,
      `manual.go`.
- [ ] Emit `events.Signal` from the existing `POST /signal` handler
      (`proxy/clientsignal.go:106`) and, if in scope, `POST /tool-search`
      (`toolSearchSignal`).

## Sub-plan D — Names allowlist and extras

No single consolidated allowlist exists today; this is aggregation work, not a single hook.

- [ ] Operators/components: `components/registry.go`'s `Register`/`Names()`, each component's
      `Name()` (`components/reformat/*`, `components/offload/*`, ...).
- [ ] Presets: `config/presetnames.go`'s `PresetNames()`.
- [ ] Per-component/plugin reasons and host enums: fields on `components.Report` /
      `RunReport` / `KeepAliveReport` (`GateReason`, `Agent`/`Preset`/`StopReason`/`Strategy`).
- [ ] Plugins: `bob-plugin/`, `context-guru-plugin/`.
- [ ] Builtin tools: `config`'s `KeepAliveTerminalTools`.
- [ ] §6.12 extras: the `booked.*` dollar figures (open question 7 in accountant's
      `docs/events/events.md` §12), declared as extras for now.

## Suggested PR split

Roughly one PR per sub-plan above (A, B, C, D), in that order: A is the smallest, self-contained
scaffold with no behavior change; B is the largest and most invasive (touches the hot request
path, so it gets its own careful review); C depends on A's `Emitter` existing; D can land any time
after A, independently of B/C, and may be split further if the aggregation turns out large.

Every sub-plan C/D PR sends new facts off-host (identity hashes, model ids, component names,
reasons, booked dollars). Each one adds or edits its row under `docs/data-dependence/` and runs
`go run ./cmd/gen-datadep`, per CLAUDE.md's *Metadata first* rule.

## Open question carried over from accountant's plan

Phase 2 cannot emit a real event until `accountant`'s `events` module is released as a versioned
dependency context-guru can import. That release has not happened yet and is a separate decision
for a human to make — not assumed here.
