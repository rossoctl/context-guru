# Events collector

This folder holds the server side of the structural-events spec (`docs/events/events.md` in
`rossoctl/accountant`, accountant#85/#150 Phase 4). Both hosts (Cortex and context-guru) export
their `accountant.request`/`.ping`/`.signal`/`.stats` events here, over OTLP/HTTP, to one shared
database. A researcher queries ClickHouse directly; there is no dashboard layer.

This is a DIFFERENT stack from `deploy/central/` (the push-based metrics/dashboards stack): no
Prometheus, no Alertmanager, no Grafana. `deploy/central/` carries aggregate counters for
operational dashboards; this carries one structured record per event, for research queries.

ClickHouse must be **25.12 or newer** (`install.sh`/`compose.yaml` pin `25.12`): the typed tables'
`nullable_serialization_version = 'allow_sparse'` setting (events.md §9.1) does not exist before
that version. Confirmed against both `24.12` (fails with `UNKNOWN_SETTING`) and `25.12` (applies
cleanly) while validating this stack's own DDL end to end.

```
Cortex        --OTLP/HTTP over HTTPS--\
                                        +--> TLS front end --> Collector --> ClickHouse
context-guru  --OTLP/HTTP over HTTPS--/
```

One shared collector and one shared ClickHouse database serve BOTH hosts (events.md §9.1: "one
live ClickHouse DB, shared by all researchers of a deployment") -- unlike `deploy/central/`,
which gives each proxy its own receiver port. The events schema itself (`producer.id`,
`producer.kind`) already says which host sent a record, so there's nothing to split here.

## What is here

| File | What it does |
|---|---|
| `otel-collector.yml` | Receives exports. Enforces E3 (run-id required, attribute allowlist). Checks the bearer token. Sends to ClickHouse. |
| `clickhouse/001_otel_logs.sql` | The Collector's own landing table. TTL 7 days. |
| `clickhouse/002-005_*_events.sql` | The 4 typed tables + their materialized views (request/ping/signal/stats). |
| `clickhouse/006_curated_views.sql` | The views a researcher actually queries (`requests`, `threads`, `savings`, etc). |
| `clickhouse/007_access.sql` | The read-only role, settings profile and quota every researcher account gets. |
| `clickhouse/check_allowlist.py` | Checks `otel-collector.yml`'s E3 allowlist against every key `002-005_*.sql` reads (see Tests, below). |
| `compose.yaml` | The whole stack on one machine, for development. |
| `install.sh` | Installs the stack on a server (also `status`, `token`, `account`, `nginx`, `remove`). |
| `deploy.sh` | Runs `install.sh` on the server from your laptop, over ssh. |
| `nginx.example.conf`, `events-proxy.inc` | The TLS front end. |
| `dev-collector-account.sql` | Dev-only: creates the collector's write-only ClickHouse account with a fixed, published password, for `compose.yaml`. Production generates a real one at install time (`install.sh`). |

## What is stored

Every field in `docs/events/events.md` §6 that each host chooses to send: identity hashes
(`session_hash`, `thread.id`, ...; never a raw session id or prompt text), client/route/model
metadata, timing, structure counts and byte counts (never prompt/response TEXT), tokens, cost,
cache-engine results, and the `cg.*`/`plugins`/`acct.ops` detail each host's own events carry.
**The hash key (events.md §5) is never stored here** -- only `hash_key_id`, the key's own id, and
`hash_key_id` isn't surfaced by any curated view. See `clickhouse/007_access.sql`'s header comment
for how that's confirmed by construction, not just by policy.

`otel_logs` (the landing table) keeps raw attribute strings for 7 days, fixed by the spec. The 4
typed tables keep typed, nullable-correct columns for `${*_RETENTION_DAYS}` days each (default 180;
an `install.sh`/`deploy.sh` setting, not a spec number). To stop the storage entirely, remove the
stack (`install.sh remove`) and delete `/var/lib/events-collector`.

Changing a `*_RETENTION_DAYS` setting after the first install is currently a silent no-op: the
typed tables' `CREATE TABLE IF NOT EXISTS` does not alter an existing table's `TTL`, so a
re-install with a new retention value keeps whichever TTL the table already had. There is no
migration tool here yet -- an operator who needs a real retention change today runs `ALTER TABLE
... MODIFY TTL` by hand against the live table.

## Deploy from your laptop

```
./deploy.sh --dry-run alice@events-host deploy      # show what it will do
./deploy.sh alice@events-host deploy                # check, copy, install, status
EVENTS_HOST=events.example.com TLS_CERT=/etc/ssl/events-collector/fullchain.pem TLS_KEY=/etc/ssl/events-collector/privkey.pem \
  ./deploy.sh alice@events-host nginx               # TLS front end with your company certificate
./deploy.sh alice@events-host token add cortex
./deploy.sh alice@events-host token add context-guru
./deploy.sh alice@events-host account add researcher1
EVENTS_HOST=events.example.com ./deploy.sh alice@events-host check
./deploy.sh alice@events-host status
```

Same idiom as `deploy/central/deploy.sh`: it targets a RHEL 9 server with sudo for the ssh user,
validates locally first, preflights the remote host, and stages a timestamped release before
installing.

## Install on a server

1. Copy this repository to the server. Install `podman` or `docker`.
2. Run `sudo ./install.sh install`.
3. Put TLS in front (see below).
4. Run `sudo ./install.sh token add cortex` and `sudo ./install.sh token add context-guru` (or
   whatever names you use for each exporting process). Each prints a token exactly once.
5. Run `sudo ./install.sh status`.

Each host needs the collector's URL and its own token:

| Host | URL | Setting |
|---|---|---|
| context-guru | `https://events.example.com/v1/logs` | `events.endpoint` / `events.token` |
| Cortex | `https://events.example.com/v1/logs` | `events.endpoint` / `events.token` |

(Both point at the SAME URL, with their own token. See `docs/events/implementation-plan.md`
Phase 2/3 for each host's own config wiring.)

## TLS is required, and the installer does not do it

A host refuses to export over plain `http` to a remote host (same rule `deploy/central/`
documents for proxies). The collector speaks plain HTTP. So any remote host needs a TLS front
end. `nginx.example.conf` is one. Copy it, set the server name and the two certificate paths, and
install `events-proxy.inc` beside it. A host must also trust the certificate.

The installer binds the collector to loopback by default (`BIND=127.0.0.1`), so the front end
must run on the same host. Set `BIND=0.0.0.0` only if the front end is on another machine.

## Authentication is ON

Unlike `deploy/central/` (authentication off by design, tracked separately), events.md §9.1
requires a bearer token per deployment, and this collector enforces it from day one:
`otel-collector.yml`'s `bearertokenauth` extension is wired into the receiver, not left
commented out. `install.sh token add|revoke|list` manages the token file; each export host gets
its own named token, shown exactly once at creation.

## Access (events.md §9.1)

1. Each researcher gets one ClickHouse account, created with `install.sh account add NAME`. It
   is read-only: `SELECT` on the curated views only (`clickhouse/006_curated_views.sql`), never on
   `otel_logs` or the 4 typed tables directly, and never on the hash key (there is none to grant).
2. Only the Collector's own account (`events_collector`, created automatically by `install.sh
   install`, `INSERT` on `otel_logs` only) writes to `otel_logs`. No researcher account has
   `INSERT` anywhere; `events_collector` has no `SELECT` anywhere.
3. Every researcher account carries `events_researcher_profile`
   (`max_execution_time`, `max_memory_usage`, `max_result_rows`) and a shared hourly query quota,
   `events_researcher_quota` (`clickhouse/007_access.sql`) -- the quota is attached directly to the
   `events_researcher` role, so `account add` only has to grant the role; there is no separate
   per-account quota step to forget. Add a ClickHouse read replica if load grows past what one
   instance's quota budget can serve.
4. ClickHouse itself sits on a private container network; a researcher reaches it through an ssh
   tunnel or your own VPN/SSO front end -- this stack ships no public ClickHouse port.

A researcher connects with any ClickHouse client: `clickhouse-client`, DataGrip, DBeaver, or
`clickhouse-connect` from Python (pandas/Polars). There is no bundled dashboard tool here (see
"What is stored" above for why that's by design, not a gap).

## What is lost when something fails

| Event | Effect |
|---|---|
| Collector down for a while | A host's own export queue is in-memory only (events.md §9, non-goal 4: no disk spool). An export that fails while the collector is down is lost; `producer.seq` surfaces the resulting gap (see the `gaps` view) so a researcher can see it happened, rather than silently undercounting. |
| ClickHouse down for a while | The collector's own retry (`retry_on_failure` in `otel-collector.yml`) holds exports in memory for a bounded time and retries; a longer outage still loses whatever didn't fit in that window. |
| A host restarts mid-session | `producer.run_id` changes; `producer.seq` restarts at 0 for the new run. No event is corrupted, but a researcher correlating across the restart needs both run ids. |

## Tests

| Test | How to run | What it proves |
|---|---|---|
| Collector config | `otelcol-contrib validate --config=otel-collector.yml` | The config is valid. |
| Shell syntax | `bash -n install.sh && bash -n deploy.sh` | The scripts parse. |
| Shell lint | `shellcheck -x install.sh deploy.sh` | No obvious shell bugs. |
| DDL applies | `docker compose -f compose.yaml up -d`, then check `clickhouse-client --query 'SHOW TABLES'` | The schema in `clickhouse/*.sql` applies cleanly end to end. |
| Allowlist/view agreement | `python3 clickhouse/check_allowlist.py` | Every `LogAttributes[...]` key the SQL reads matches `otel-collector.yml`'s E3 allowlist regex -- the two layers cannot silently drift apart. |

## Not built yet

- **The `x.*` extras value-shape check (events.md §7, E3).** The spec requires keeping an extra
  only when its VALUE is an int/double/bool, or a string matching a hash/enum pattern. The OTel
  Collector's `transform` processor (OTTL) can check an attribute's value shape for a FIXED key,
  but not cleanly for every key in an arbitrary, per-record extras map. `otel-collector.yml`'s
  `transform/e3_allowlist` only checks that an extra attribute's NAME looks like `x.*`; the VALUE
  check happens one level later, in `002_request_events.sql`'s `x_num`/`x_str` extraction
  (`mapFilter`/`mapApply` over `LogAttributes`, keeping only the `x.` keys whose value is a
  number/bool or a hash/enum-shaped string, dropping everything else) -- this is exactly what
  events.md §7 calls out as allowed ("checked one level later, by the materialized views").
  Documented again in `otel-collector.yml`'s own header comment.
- **The attribute allowlist (§7, E3) only covers `log.attributes`.** `transform/e3_allowlist`
  (and `check_allowlist.py`, above) only filter/check `log.attributes`; `resource.attributes` pass
  through the collector unfiltered today. A sender could still add an unlisted RESOURCE attribute
  without being caught here. Consider a resource allowlist too, once a real need for one shows up.
- **`ping_windows.held_bytes`** comes from the same placeholder join as `pings.opening_model_sent`/
  `.opening_route_provider` just below (session/thread only, not the exact window) -- it inherits
  the same imprecision, just with no separate `-- TODO` of its own since it's the same join.
- **`request_shape.defer_rebuild` and `.defer_turned_off`** (events.md §9.1's derived columns).
  Both formulas need the PREVIOUS request on the same thread, which needs a self-join or window
  function this view doesn't yet have wired in a way that scales; left as `NULL` placeholders with
  a `-- TODO` in `006_curated_views.sql`.
  `requests.gap_prev_start_ms`/`.gap_prev_end_ms`/`.gap_last_ping_ms` DO have this wired (as a
  correlated subquery) -- the same pattern should extend to these two once a real query shows the
  subquery cost is acceptable at scale.
- **`pings.opening_model_sent`/`.opening_route_provider`** currently join on session/thread only,
  not on the actual window id (`cg.ping.window`) -- `request_events` has no column that names
  which window a request's own ops opened. `ping_windows`' equivalent join (on `acct_ops.change`)
  is the one that works; see the `-- TODO` in `006_curated_views.sql`.
- **`savings`'s keepalive term** (`booked_keepalive` minus `cg.ping.cost` of sent non-manual
  pings) needs a join against `ping_events` this single-table view doesn't yet do; `booked_preset`
  minus spend-op cost IS computed. See the `-- TODO` in `006_curated_views.sql`.
- **A schema-migration tool.** `install.sh`'s `apply_ddl` re-runs every `.sql` file on every
  `install`, relying on `CREATE ... IF NOT EXISTS`. A column-shape change to an existing
  materialized view needs a manual `DROP VIEW`/`CREATE VIEW` (or `CREATE OR REPLACE`) -- there's no
  automated migration path yet.
- **A read replica for researcher load.** §9.1 allows one; none is wired here. Add it the same way
  as any other ClickHouse read-replica setup once load data says it's needed.
- **Dashboards.** By design (see `deploy/central/` for that). A researcher wanting a chart points
  Grafana or Superset at this same ClickHouse instance themselves (events.md §9.1, "Clients").
