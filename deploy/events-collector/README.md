# Events collector

This folder holds the server side of the structural-events spec (`docs/events/events.md` in
`rossoctl/accountant`, accountant#85/#150 Phase 4). Both hosts (Cortex and context-guru) export
their `accountant.request`/`.ping`/`.signal`/`.stats` events here, over OTLP/HTTP, to one shared
database. A researcher queries ClickHouse directly, with any client, or uses the committed
Grafana dashboard for the common charts (see "Dashboard and event download", below).

This is a DIFFERENT stack from `deploy/central/` (the push-based metrics/dashboards stack):
different Prometheus-vs-ClickHouse storage, a different Grafana instance and a different
dashboard. `deploy/central/` carries aggregate counters for operational dashboards; this carries
one structured record per event, for research queries -- the dashboard here is one view onto that
same per-event data, not a replacement for querying it directly.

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
| `otel-collector.yml` | Receives exports. Enforces E3 (run-id required, attribute allowlist). Checks no token (authentication is off). Sends to ClickHouse (`CLICKHOUSE_HOST`, default `clickhouse` -- Cortex sets its own ClickHouse Service name instead; context-guru#1887). |
| `clickhouse/001_otel_logs.sql` | The Collector's own landing table. TTL 7 days. |
| `clickhouse/002-005_*_events.sql` | The 5 typed tables + their materialized views (request/ping/signal/call/stats). `ping_events` has 2 MVs: `accountant.ping`, and `accountant.call` with reason `keepalive`. |
| `clickhouse/006_curated_views.sql` | The views a researcher actually queries (`requests`, `threads`, `calls`, `savings`, etc). |
| `clickhouse/007_access.sql` | The read-only role, settings profile and quota every researcher account gets. |
| `clickhouse/check_allowlist.py` | Checks `otel-collector.yml`'s E3 allowlist against every key `002-005_*.sql` reads (see Tests, below). |
| `clickhouse-config/system-logs.xml`, `clickhouse-config/no-query-profiler.xml` | ClickHouse server config (`config.d`, `users.d`) that limits ClickHouse's own system logs. Not DDL. See "ClickHouse system logs". |
| `clickhouse-config/small-pod.xml`, `clickhouse-config/small-pod-profile.xml` | ClickHouse server config (`config.d`, `users.d`) that sizes ClickHouse for a small pod instead of the image's node-sized defaults. Not DDL. See "Sizing for a small pod". |
| `clickhouse-config/download-url.xml` | ClickHouse server config (`config.d`): the `events_download_url` macro the dashboard's download link reads. Per host; not in `kustomization.yaml`. See "Dashboard and event download" and "Kubernetes base (Cortex)". |
| `kustomization.yaml` | The kustomize base every other host (Cortex) reads by a remote `?ref=<tag>` URL. See "Kubernetes base (Cortex)". |
| `compose.yaml` | The whole stack on one machine, for development. |
| `install.sh` | Installs the stack on a server (also `status`, `account`, `nginx`, `remove`). |
| `deploy.sh` | Runs `install.sh` on the server from your laptop, over ssh. |
| `nginx.example.conf`, `events-proxy.inc` | The TLS front end: the OTLP ingest path, `/events/download`. |
| `dev-collector-account.sql` | Dev-only: creates the collector's write-only ClickHouse account with a fixed, published password, for `compose.yaml`. Production generates a real one at install time (`install.sh`). |
| `dev-grafana-account.sql`, `dev-download-account.sql` | Dev-only: same idiom as `dev-collector-account.sql`, for the dashboard's and the download service's own ClickHouse accounts. |
| `grafana/gen_dashboards.py`, `grafana/dashboards/*.json` | Generates (and checks) the committed dashboards. Never hand-edit the JSON. |
| `grafana/provisioning/` | Grafana's datasource (ClickHouse) and dashboard-provider config, auto-loaded on startup. |
| `test-calls.sh` | SQL test of `call_events`, `ping_events`, `calls` and `savings` in a throwaway ClickHouse container (see Tests). |
| `download-event.py`, `download-event_test.py` | Small stdlib-only HTTP server: the dashboard's "download this event" link, and its functional tests. See "Dashboard and event download". |
| `ci-dashboard-sql-test.sh`, `ci-upgrade-test.sh`, `ci-kustomize-test.sh` | Run by `.github/workflows/events-collector.yaml` on every PR that touches this folder: every dashboard query against a live ClickHouse (including the templating-variable queries, as `events_grafana`), `upgrade-sql.sh`'s result against a fresh install, and the kustomize base. See "Tests". |

## What is stored

Every field in `docs/events/events.md` §6 that each host chooses to send: identity hashes
(`session_hash`, `thread.id`, ...; never a raw session id or prompt text), client/route/model
metadata, timing, structure counts and byte counts (never prompt/response TEXT), tokens, cost,
cache-engine results, and the `cg.*`/`plugins`/`acct.ops` detail each host's own events carry.
**The hash key (events.md §5) is never stored here** -- only `hash_key_id`, the key's own id, and
`hash_key_id` isn't surfaced by any curated view. See `clickhouse/007_access.sql`'s header comment
for how that's confirmed by construction, not just by policy.

`otel_logs` (the landing table) keeps raw attribute strings for 7 days, fixed by the spec. The 5
typed tables keep typed, nullable-correct columns for `${*_RETENTION_DAYS}` days each (default 180;
an `install.sh`/`deploy.sh` setting, not a spec number). To stop the storage entirely, remove the
stack (`install.sh remove`) and delete `/var/lib/events-collector`.

Changing a `*_RETENTION_DAYS` setting after the first install is currently a silent no-op: the
typed tables' `CREATE TABLE IF NOT EXISTS` does not alter an existing table's `TTL`, so a
re-install with a new retention value keeps whichever TTL the table already had. `upgrade-sql.sh`
(see "Upgrade a running server") does not change a `TTL` either -- an operator who needs a real
retention change today runs `ALTER TABLE ... MODIFY TTL` by hand against the live table.

## ClickHouse system logs

ClickHouse writes its own logs into `system.*_log` tables. **With the image defaults, these logs
filled the server.** `clickhouse-config/` limits them. Both files are server config, not DDL, so
they live outside `clickhouse/` (every file there runs as an init script).

What we saw in one production deployment (8Gi memory limit), after 5.5 days:

- `system.trace_log` 4.20 GiB (242M rows), `text_log` 977 MiB, `asynchronous_metric_log`
  299 MiB (1.24 billion rows), `part_log` 232 MiB, `metric_log` 128 MiB.
- The event tables together: less than 10 MiB.
- The merges of the system logs used 2.4 CPU cores. The server reached its memory limit
  (427,385 `MEMORY_LIMIT_EXCEEDED` errors). The collector's INSERTs into `otel_logs` failed
  about once an hour.

What the two files do (each choice has its reason in a comment in the file):

| Log or setting | New value | Default |
|---|---|---|
| `trace_log`, `text_log`, `metric_log`, `asynchronous_metric_log`, `query_metric_log`, `processors_profile_log`, `query_views_log`, `query_thread_log`, `opentelemetry_span_log`, `background_schedule_pool_log`, `instrumentation_trace_log` | off (`remove="1"`) | on |
| `query_log`, `part_log`, `error_log` | TTL 7 days | no TTL |
| `global_profiler_real_time_period_ns`, `global_profiler_cpu_time_period_ns` (server-wide profiler) | 0 (off) | 10 s |
| `query_profiler_real_time_period_ns`, `query_profiler_cpu_time_period_ns` (`users.d`, `default` profile) | 0 (off) | 1 s |
| Server log file (`logger`) | `warning`, 5 files of 100M | `trace`, 10 files of 1000M |

`compose.yaml` and `install.sh` mount both files. `deploy.sh` copies them with the rest of the
folder.

### What happens to the old tables

ClickHouse does not drop a system log table when you change its config. Checked on 25.12:

- A **removed** log keeps its old table. ClickHouse stops writing to it. The data stays on disk.
- A log whose **definition changed** (here: the new TTL) gets a new table. ClickHouse renames the
  old one to `<name>_0` (for example `query_log_0`). The old table keeps the old data and has no
  TTL.

To get the disk space back, drop the old tables after the restart:

```sql
DROP TABLE IF EXISTS system.trace_log SYNC;
DROP TABLE IF EXISTS system.text_log SYNC;
DROP TABLE IF EXISTS system.metric_log SYNC;
DROP TABLE IF EXISTS system.asynchronous_metric_log SYNC;
DROP TABLE IF EXISTS system.query_metric_log SYNC;
DROP TABLE IF EXISTS system.processors_profile_log SYNC;
DROP TABLE IF EXISTS system.query_views_log SYNC;
DROP TABLE IF EXISTS system.query_thread_log SYNC;
DROP TABLE IF EXISTS system.opentelemetry_span_log SYNC;
DROP TABLE IF EXISTS system.background_schedule_pool_log SYNC;
DROP TABLE IF EXISTS system.instrumentation_trace_log SYNC;
DROP TABLE IF EXISTS system.query_log_0 SYNC;
DROP TABLE IF EXISTS system.part_log_0 SYNC;
DROP TABLE IF EXISTS system.error_log_0 SYNC;
```

A later change of a definition makes `_1`, and so on. To list all the renamed tables, run
`SELECT name FROM system.tables WHERE database = 'system' AND match(name, '_log_[0-9]+$')`.

### OpenShift

The OpenShift manifests are not in this repo. A cluster that already builds its
`events-clickhouse-config` ConfigMap from this repo's own kustomize base (see "Kubernetes base
(Cortex)", below) gets these four files automatically on the next `?ref=` bump -- the steps below
are for a Deployment that does not yet use that base, or for a one-off manual check.

To add these files to an existing `events-clickhouse` Deployment (the same steps apply to
`small-pod.xml`/`small-pod-profile.xml`, see "Sizing for a small pod", below):

1. Create a ConfigMap from all four files:

   ```
   oc -n <ns> create configmap events-clickhouse-config \
     --from-file=deploy/events-collector/clickhouse-config/system-logs.xml \
     --from-file=deploy/events-collector/clickhouse-config/no-query-profiler.xml \
     --from-file=deploy/events-collector/clickhouse-config/small-pod.xml \
     --from-file=deploy/events-collector/clickhouse-config/small-pod-profile.xml
   ```

2. Mount it in the `clickhouse` container. Each file goes to its own folder, so use `subPath`.
   **The 4 `add` ops below are for a fresh Deployment with no `clickhouse-config` mounts yet.**
   On a Deployment that already has `system-logs.xml`/`no-query-profiler.xml` mounted (#1853),
   drop those two ops and keep only the `small-pod.xml`/`small-pod-profile.xml` ones -- the
   `-` path appends, so all 4 apply without error, but the API server then rejects the pod spec
   for a duplicate volume name and duplicate `mountPath`s:

   ```
   oc -n <ns> patch deployment events-clickhouse --type=json -p '[
     {"op":"add","path":"/spec/template/spec/volumes/-",
      "value":{"name":"clickhouse-config","configMap":{"name":"events-clickhouse-config"}}},
     {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts/-",
      "value":{"name":"clickhouse-config","mountPath":"/etc/clickhouse-server/config.d/system-logs.xml","subPath":"system-logs.xml","readOnly":true}},
     {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts/-",
      "value":{"name":"clickhouse-config","mountPath":"/etc/clickhouse-server/users.d/no-query-profiler.xml","subPath":"no-query-profiler.xml","readOnly":true}},
     {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts/-",
      "value":{"name":"clickhouse-config","mountPath":"/etc/clickhouse-server/config.d/small-pod.xml","subPath":"small-pod.xml","readOnly":true}},
     {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts/-",
      "value":{"name":"clickhouse-config","mountPath":"/etc/clickhouse-server/users.d/small-pod-profile.xml","subPath":"small-pod-profile.xml","readOnly":true}}
   ]'
   ```

   Container index 0 must be the `clickhouse` container. Check it first with
   `oc -n <ns> get deploy events-clickhouse -o jsonpath='{.spec.template.spec.containers[*].name}'`.
   The patch changes the pod template, so OpenShift starts a new pod.

3. Wait for the new pod: `oc -n <ns> rollout status deploy/events-clickhouse`.
4. Check the result:

   ```
   oc -n <ns> exec deploy/events-clickhouse -c clickhouse -- clickhouse-client -q \
     "SELECT name, value FROM system.server_settings WHERE name LIKE 'global_profiler%'"
   oc -n <ns> exec deploy/events-clickhouse -c clickhouse -- clickhouse-client -q \
     "SHOW CREATE TABLE system.query_log" | grep -o 'TTL event_date[^\\]*'
   ```

   Expect both profiler values to be 0, and `TTL event_date + toIntervalDay(7)`.
5. Drop the old tables (see above).

A `subPath` mount does not follow a later change to the ConfigMap. After you change a file,
update the ConfigMap and run `oc -n <ns> rollout restart deploy/events-clickhouse`.

## Sizing for a small pod

`small-pod.xml` (`config.d`) and `small-pod-profile.xml` (`users.d`) size ClickHouse for a small
pod instead of the image's node-sized defaults (context-guru#1854 item 5):

| Setting | New value | Default | Why |
|---|---|---|---|
| `background_pool_size` | 4 | 16 | Sized for a multi-core bare-metal node, not a pod's CPU share. |
| `number_of_free_entries_in_pool_to_execute_mutation` (`config.d`, `merge_tree`) | 8 | 20 | ClickHouse 25.12 refuses to start (Code 36 BAD_ARGUMENTS) when this exceeds `background_pool_size` * `background_merges_mutations_concurrency_ratio` (4 * 2 = 8 here). Set to the whole budget: a mutation (a schema upgrade, `upgrade-sql.sh`'s backfill) is rare here, so it waits for the pool to be fully free instead of taking a thread from steady-state merges. |
| `number_of_free_entries_in_pool_to_execute_optimize_entire_partition` (`config.d`, `merge_tree`) | 8 | 25 | Same start-up check as above, for a full-partition `OPTIMIZE`. Also rare and operator-triggered here, so it gets the same whole-budget treatment. |
| `max_threads` (`users.d`, `default` profile) | 4 | `auto(N)` | `auto(N)` reads the NODE's core count, not the pod's CPU request/limit. |
| `max_memory_usage` (`users.d`, `default` profile) | 1 GiB | unbounded | Caps one query instead of letting it alone push the server to its pod memory limit -- the failure mode #1853 and this file both guard against. |

`compose.yaml` and `install.sh` mount both files the same way as `system-logs.xml` and
`no-query-profiler.xml` (see "OpenShift", above, for the ConfigMap/patch pattern).

**A later profile wins on a setting both set.** `max_threads` reaches every account (none of
`clickhouse/007_access.sql`'s three profiles set it), but `max_memory_usage` reaches only an
account with no profile of its own (`default`, `events_collector`): `events_researcher_profile`,
`events_grafana_profile` and `events_download_profile` each already set their own
`max_memory_usage` (4 GiB) and keep it. A researcher, Grafana or download query can still take up
to 4 GiB on this small pod. Lowering those three profiles too is a behavior change for researcher
accounts and needs a human developer's yes first (see RELEASING.md); not done in this PR.

**Not done here:** the pod's own memory request/limit (making the pod QoS `Guaranteed` by
setting the request equal to the limit). That is a Kubernetes/OpenShift pod spec field, and the
OpenShift manifests are not in this repo yet (see "OpenShift", above) -- it has nowhere to live
until context-guru#1854 item 1 lands.

## Deploy from your laptop

```
./deploy.sh --dry-run alice@events-host deploy      # show what it will do
./deploy.sh alice@events-host deploy                # check, copy, install, status
EVENTS_HOST=events.example.com TLS_CERT=/etc/ssl/events-collector/fullchain.pem TLS_KEY=/etc/ssl/events-collector/privkey.pem \
  ./deploy.sh alice@events-host nginx               # TLS front end with your company certificate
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
4. Run `sudo ./install.sh status`.

Each host needs the collector's URL. Authentication is off (see below), so no token setting is
needed:

| Host | URL | Setting |
|---|---|---|
| context-guru | `https://events.example.com/v1/logs` | `events.endpoint` |
| Cortex | `https://events.example.com/v1/logs` | `events.endpoint` |

(Both point at the SAME URL. See `docs/events/implementation-plan.md` Phase 2/3 for each host's
own config wiring.)

## Kubernetes base (Cortex)

`kustomization.yaml`, in this folder, is a kustomize base: it holds only `configMapGenerator`s for
the files every host shares (the ClickHouse schema, the collector config and the dashboards),
with no `resources:` of its own. This is context-guru#1887: before this base existed, Cortex's own
cluster deployment kept a hand-made SECOND copy of these files, and nothing kept the two in sync
-- a schema change here had to be copied there by hand, in the right order, or a dependent view
broke.

A consumer such as Cortex's own `deploy/central/components/events/kustomization.yaml` (a `kind:
Component`) lists this base under its own `resources:`, by a remote, tag-pinned URL:

```yaml
resources:
  - https://github.com/rossoctl/context-guru//deploy/events-collector?ref=v0.7.27
```

The double slash (`//`) is kustomize's own remote-base syntax: everything before it is the repo,
everything after it is the path inside that repo to the `kustomization.yaml` to use.

**The 5 ConfigMaps this base generates** (`kubectl kustomize deploy/events-collector` to see the
rendered result): `events-clickhouse-ddl` (the 8 `clickhouse/*.sql` files), `events-clickhouse-config`
(`system-logs.xml`, `no-query-profiler.xml`, `small-pod.xml`, `small-pod-profile.xml` --
NOT `download-url.xml`: that file's value is a localhost URL, meaningless off this VM, so Cortex
carries its own macro XML and merges it into its own copy of this ConfigMap with `behavior: merge`
instead), `events-otel-collector-config` (`otel-collector.yml`, as `config.yml`),
`events-download-script` (`download-event.py`) and `events-grafana-dashboards` (the 3 dashboard
JSON files). The ConfigMap names match what Cortex's own kustomization already named them before
this base existed, so adopting the base is a drop-in `resources:` change, not a rename --
kustomize appends a content-hash suffix to each name at build time (for example
`events-clickhouse-ddl-c4gc59576c`), but a reference to the ConfigMap in the same kustomize build
(a Deployment's `envFrom`/`volumes`, Cortex's own overlay) resolves that suffix automatically, so
the fixed name above is still what you write in `resources:`/`patches:`.

**The dashboard's download link needs the `events_download_url` macro.** Any host that uses
`events-grafana-dashboards` (the dashboard JSON) must also set ClickHouse's
`events_download_url` macro for its own cluster -- see "Dashboard and event download", below. A
host that mounts the dashboard but never sets the macro gets a broken download link: the hidden
variable reads empty, so the link resolves against Grafana's own origin instead of the download
server and 404s. The compose dev stack (`compose.yaml`) mounts `download-url.xml` with a fixed,
committed value; if you change `EVENTS_DOWNLOAD_PORT` there, update that file to match, or the
link breaks the same way (`install.sh`'s VM install renders the macro from the real port
instead, so it stays correct there).

**Bump the pinned tag.** Cortex pins a release tag (`?ref=v0.7.27` above), the same way it pins
the Go module version -- one database serves both hosts, so the schema must follow the newest
sender:

1. Raise `?ref=` in Cortex's `kustomization.yaml` to the new tag, as a normal PR, reviewed and
   merged the same way as any Cortex change.
2. Apply it (`oc apply -k` or your own pipeline). The DDL files' own `CREATE ... IF NOT EXISTS`
   make this safe on an already-running cluster: a re-apply only adds what's missing.
3. Run `./upgrade-sql.sh` (see "Upgrade a running server", below) against the LIVE cluster
   database. A ConfigMap only builds a new, empty database from `CREATE ... IF NOT EXISTS` --
   it does not alter an existing table or materialized view, so a schema change needs this step
   on every bump that touches `clickhouse/`, the same as on a VM upgrade.

Each release note that changes `clickhouse/*.sql` lists the schema changes, so this step is never
missed -- see `RELEASING.md`, "Write the release notes".

**This base has no Deployment, so it cannot gate the collector's start on ClickHouse.** See "What
is lost when something fails", "The collector starts before ClickHouse answers": the fix for
Cortex's own Deployment (an `initContainer` that waits for ClickHouse, or an equivalent readiness
gate) has to live in Cortex's `deploy/central/components/events/kustomization.yaml` overlay, as
its own change.

**What stays Cortex's own.** Everything this repo has no concept of: Deployments, Services,
Routes, the PVC, the NetworkPolicy, the ClickHouse backup CronJob, the Grafana datasource/
dashboard-provider ConfigMaps (its own cluster URLs), and `restrict-default.xml`/its own macro
XML (cluster-specific ClickHouse config). None of that belongs in a generic base; Cortex's own
`kustomization.yaml` keeps it as `resources:`/`patches:` layered on top of this one.

**Network access.** A remote kustomize base needs GitHub access at build/apply time (`kubectl
kustomize` or `oc apply -k` fetches it over HTTPS). Cortex applies from an operator's laptop
(GitHub access) and runs its own CI checks (`kubeconform`) on GitHub runners -- both already have
it, so nothing here needs to vendor the base locally.

## Upgrade a running server

The DDL files use `CREATE ... IF NOT EXISTS`. A re-run skips a table or a materialized view (MV)
that exists, so a schema change in `clickhouse/` does not reach a running server by itself.
`upgrade-sql.sh` prints the SQL that does. It never connects to a server: pipe its output into
`clickhouse-client`.

- `install.sh install` runs it after the DDL (step "Schema upgrade"). Every step is idempotent.
- It prints `clickhouse/migrations/*.sql` (column changes), then each `00[2-5]` file whole (its
  `CREATE ... IF NOT EXISTS` makes only a new table or MV, for example `call_events`), then
  `ALTER TABLE <mv> MODIFY QUERY` for each MV of each `00[2-5]` file, then `006_curated_views.sql`.
  `MODIFY QUERY` swaps the MV query in one step, so no insert into `otel_logs` is missed.
- A new table made this way gets the retention in the file: 180 days, unless `install.sh` sed'd it.
- On a server installed earlier, `install.sh` runs the upgrade before and after the DDL: a `00N`
  file can need a migration first (003's `ping_events_call_mv` writes the column that 0002 adds).
- A new column change goes in a new `migrations/NNNN_*.sql` file. It must be idempotent
  (`ADD COLUMN IF NOT EXISTS`, `MODIFY COLUMN` to the same type as in the `00N` file).

On a server where `install.sh` does not run (for example OpenShift), do the same by hand:

1. Run the upgrade:
   `./upgrade-sql.sh | oc -n <ns> exec -i -c clickhouse <pod> -- clickhouse-client --multiquery`
2. Write down the UTC time after step 1 finishes. Wait 5 minutes, so that late exports reach the
   new MV.
3. Backfill the old rows (see below):
   `./upgrade-sql.sh --backfill-requests '<time from step 2>' | oc ... clickhouse-client --multiquery`
4. Backfill the call rows (see "Backfill of `call_events`" below):
   `./upgrade-sql.sh --backfill-calls '<time from step 2>' | oc ... clickhouse-client --multiquery`
5. Apply `clickhouse/007_access.sql` again, so the roles get `SELECT` on a new view (`calls`).
6. Check that no event has 2 rows. Each query must print nothing:
   `SELECT event_id, count() c FROM request_events GROUP BY event_id HAVING c > 1`
   `SELECT event_id, count() c FROM call_events GROUP BY event_id HAVING c > 1`
   `SELECT event_id, count() c FROM ping_events GROUP BY event_id HAVING c > 1`

### Backfill of `request_events`

An MV only reads new inserts. After an upgrade, the rows written before it keep the old
extraction. `--backfill-requests CUTOFF` re-derives them from `otel_logs`:

1. It deletes each `request_events` row before `CUTOFF` whose `event_id` is still in `otel_logs`.
2. It inserts those events again with the MV's own SELECT, one row for each `event_id`
   (`LIMIT 1 BY event_id`, because `otel_logs` can hold an exporter retry twice).

Why this method:

- **It reuses the MV's SELECT.** No second copy of the extraction can drift from `002`.
- **No duplicates.** Step 1 removes every copy of an event before step 2 inserts one. A re-run
  deletes and inserts the same set again, so it is idempotent. If step 2 fails, run both again.
- **A row newer than `CUTOFF` is not touched.** The new MV query wrote it.
- **Limits.** `otel_logs` keeps 7 days. A row older than that stays as it is. An event with a time
  before `CUTOFF` that arrives during the backfill can get 2 rows; the wait in step 2 above makes
  this unlikely, and the check in step 4 finds it.
- Not chosen: `ALTER TABLE ... UPDATE` cannot read `otel_logs` without an extra Join table, and a
  rebuild into a new table plus `EXCHANGE TABLES` must also copy the rows older than 7 days.

### Backfill of `call_events`

`--backfill-calls CUTOFF` does the same as `--backfill-requests` for `call_events`, and for the
`ping_events` rows of the keep-alive calls (`event_name = 'accountant.call'`). It uses the
SELECT of `call_events_mv` and of `ping_events_call_mv`.

- **The collector dropped `call.*` until #1844 Phase 0 reached it.** A call row from that time has
  only the envelope and the identity. The backfill gives it a `call_events` row with every
  `call_*` column NULL, as the live MV does. So its `producer.seq` is not a false gap in `gaps`.
- Such a row adds no cost and no call id. Its keep-alive, if it was one, gets no `ping_events` row,
  because its `call.reason` is gone.
- An inline call of such a row still counts once: the `calls` view takes the request's spend entry
  when `call_events` has no row with its `call.id`. A late call of such a row has no other record,
  so its cost is lost.

### Migration 0002 (context-guru #1844, Phase 4)

- New table `call_events` and its MV `call_events_mv` (in `005_call_events.sql`).
- New MV `ping_events_call_mv` (in `003_ping_events.sql`) and the column `ping_events.event_name`
  (`'accountant.ping'` or `'accountant.call'`). Old rows read `'accountant.ping'`.
- `acct_ops` gains `call_id`, `call_reason` and `applied_call`. Migration 0002 now holds the one
  `acct_ops` `MODIFY COLUMN`; 0001 no longer has it, because an older copy would cast the column back.
- New view `calls` (one row for each host call, each counted once, events.md §6.15.2). The views
  `savings` and `gaps` read it or `call_events`.

### Migration 0001 (context-guru #1844, Phase 0)

- `acct_ops` now reads the nested `call`, `size_before`, `size_after` and `at` objects that the
  sender writes. Before, every `call_*`, `size_*` and `at_*` member was NULL.
- `acct_ops` gains `call_input_tokens`, `call_cache_read_tokens`, `call_cache_write_5m_tokens` and
  `call_cache_write_1h_tokens`, next to `call_output_tokens`.
- New columns `out_breakpoints` and `out_prefix_at_breakpoints` hold the forwarded body's cache
  marks (`body.out.*`). `breakpoints` and `prefix_at_breakpoints` stay the received body
  (`body.in.*`).
- `prefix_at_messages` (#1842) shipped with no migration. 0001 adds it too.

## TLS is required, and the installer does not do it

A host refuses to export over plain `http` to a remote host (same rule `deploy/central/`
documents for proxies). The collector speaks plain HTTP. So any remote host needs a TLS front
end. `nginx.example.conf` is one. Copy it, set the server name and the two certificate paths, and
install `events-proxy.inc` beside it. A host must also trust the certificate.

The installer binds the collector to loopback by default (`BIND=127.0.0.1`), so the front end
must run on the same host. Set `BIND=0.0.0.0` only if the front end is on another machine.

## Authentication is off

Same choice `deploy/central/` already made. The collector accepts any push that reaches it. A
host may still send an `Authorization` header (`events.token`), and the collector ignores it.
Today the protection is TLS in front of the collector and the private network.

What this means:
- Anyone who can reach the host can write events, under any `producer.id`/`producer.kind`. The
  data is structural metadata only (never prompt/response text), so the harm is wrong dashboards
  and wrong research queries, not a content leak.
- The collector cannot say which install sent an export. `producer.run_id`/`producer.kind` are
  the sender's own claim.
- Do not expose the front end beyond the network you trust.

The design for real authentication (tokens for each install, binding a token to a machine,
mutual TLS, and how a consumer is given its credential) is tracked in
[context-guru#1777](https://github.com/rossoctl/context-guru/issues/1777) (see also "Not built
yet", below). `otel-collector.yml` keeps the `bearertokenauth` block, commented out, and
`install.sh` keeps `cmd_token` (dormant, not wired to any command) so that work can reuse both.

This is a deliberate divergence from events.md §9, not an oversight: events.md allows a
deployment to turn the bearer token off and rely on TLS and the private network alone, as a
recorded choice for its first rollout (accountant#226).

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
5. The dashboard's own ClickHouse account (`grafana`, role `events_grafana`) and the download
   service's own account (`events_download`) are TWO MORE credentials, created automatically at
   install time, never handed to a researcher and never usable as a researcher's own login. See
   "Dashboard and event download", below, for what each is allowed to read, their own settings
   profiles and quotas, and why they are kept apart from each other and from a human researcher's
   own account.

A researcher connects with any ClickHouse client: `clickhouse-client`, DataGrip, DBeaver, or
`clickhouse-connect` from Python (pandas/Polars) -- or the committed Grafana dashboard, for the
common charts.

## Dashboard and event download

**Requires [PR #1775](https://github.com/rossoctl/context-guru/pull/1775) (`SQL SECURITY DEFINER`
on the curated views).** Without it every panel and `download-event.py` query fails with
`ACCESS_DENIED`, because the `grafana`/`events_download` accounts have no direct table grants --
only the curated views do, and only once they run as their definer.

Two Grafana dashboards are committed here, in the `events-collector` folder. "Events collector --
overview": request volume, cache phase, trigger kind, net tokens saved, and a table of recent
requests. "Events collector -- sessions": sessions, messages, tokens and spend per machine, per
day, filterable by machine (`$producer_id`), plus a scatter plot of session count vs. average
session cost per machine -- a point low-right runs many cheap sessions, one high-left runs few
expensive ones. Dev: `http://localhost:3002` (`compose.yaml`'s `GRAFANA_PORT`). Production: behind
the TLS front end, the same way a researcher reaches ClickHouse (ssh tunnel or your own VPN/SSO) --
`install.sh install` starts Grafana on `$BIND:$GRAFANA_PORT` (loopback by default), it is not put
behind `nginx.example.conf` by this repo.

Both dashboards' JSON is generated (`grafana/gen_dashboards.py`, one function and one output file
per dashboard in its `DASHBOARDS` dict), never hand-edited, the same reason
`deploy/central/grafana/gen_dashboards.py` is: a wrong query looks exactly like a right one in raw
JSON. `grafana/provisioning/dashboards/events.yml` sets `allowUiUpdates: false` -- a dashboard
edited in Grafana's own UI is overwritten on the next deploy; the files are the source of truth.

Every panel queries a curated view (mostly `requests`), through both dashboards' OWN ClickHouse
account (`grafana`, created automatically at install time). That account carries `events_grafana`
(`clickhouse/007_access.sql`): the exact same `SELECT` grants `events_researcher` has, byte for
byte, so the dashboards can see nothing a researcher's own account cannot -- but a SEPARATE role,
not `events_researcher` itself, with its own quota (`events_grafana_quota`, 6000 queries/hour).
Reusing `events_researcher`'s shared, role-wide `events_researcher_quota` (200/hour, no `KEYED BY`
-- ClickHouse's default key type `NONE` means one counter shared by every account carrying the
role) was tried first and confirmed live to fail: the overview dashboard's own `30s` refresh
across 8 panels alone is 960 queries/hour from one open browser tab, which burns the shared
200/hour bucket in a few minutes and then starves every human researcher's own query too. The account
also carries a DIFFERENT settings profile, `events_grafana_profile`: confirmed live that the
Grafana ClickHouse plugin sends a per-query `max_execution_time` setting on every connection
check, and `events_researcher_profile`'s `readonly = 1` refuses ANY settings change in a query,
even one that matches the profile's own value. `events_grafana_profile` uses `readonly = 2`
instead (still refuses every DDL/DML statement; it additionally allows a query to set its own
session settings) -- a separate profile, not a change to `events_researcher_profile`, since no
human researcher's own tool has needed this.

**Downloading one event.** The "Recent requests" panel's `event_id` column carries a link to
`download-event.py`, a small stdlib-only HTTP server with its OWN, third ClickHouse account
(`events_download`): `SELECT` on `otel_logs` ONLY, the landing table's raw attributes -- the one
thing `events_researcher`/`events_grafana` are explicitly never granted (see "Access", point 1).
Nothing else on this stack, besides the collector itself, can read `otel_logs`'s raw attributes.
`events_download` carries its own capped settings profile (`events_download_profile`:
`max_result_rows = 1`, since the query always asks for exactly one row by construction) and its
own quota (`events_download_quota`, 500 queries/hour -- a judgement-call abuse ceiling for a
single internal service account, not derived from a measured usage figure). `otel_logs` also
carries a dedicated secondary index on this lookup (`idx_event_id` in
`clickhouse/001_otel_logs.sql`, a bloom filter on the `event_id` VALUE, not just attribute names
the way the table's other map indexes are) -- without it, every download click scans the whole
7-day table. `install.sh`'s `add_missing_indexes` runs `ALTER TABLE ... ADD INDEX IF NOT EXISTS`,
then `MATERIALIZE INDEX` (no `IF NOT EXISTS` of its own -- ClickHouse's grammar refuses it -- but
re-materializing an already-current index is a cheap no-op, so running it on every install is
still safe), on every install, fresh or upgraded, since the index inside `CREATE TABLE IF NOT
EXISTS` is a no-op on a server that already has the table. `MATERIALIZE` only reaches data
already on disk when it runs; any part written before that still has no index
until its own 7-day TTL ages it out -- an upgraded server's download links stay slow for existing
events for up to 7 days after the upgrade, not instantly. The link never carries a ClickHouse
credential: `download-event.py` holds one,
server-side, and the browser only ever sees `/events/download?id=<event_id>`, answered with
`Content-Disposition: attachment` so the browser downloads rather than renders it.

The download link is an ABSOLUTE url, `${download_url}/events/download?id=<event_id>`, where
`${download_url}` is a hidden Grafana variable (`grafana/gen_dashboards.py`'s
`download_url_var()`) that reads the ClickHouse server macro `events_download_url` with
`SELECT getMacro('events_download_url')` -- context-guru#1887. It is deliberately NOT
root-relative: a root-relative link resolves against the dashboard's own origin (Grafana's), a
different port/host than `download-event.py`'s, and 404s there -- confirmed live, this was the
shape of the bug in an earlier version of this dashboard. Each host sets the macro's value in its
own ClickHouse `config.d`: here, `clickhouse-config/download-url.xml`, rendered by `install.sh`
(`render_download_url_macro`) with the real `EVENTS_DOWNLOAD_PORT`; Cortex carries its own macro
XML with its own cluster Route URL. Making the macro's value match `EVENTS_DOWNLOAD_PORT`
automatically is what lets `install.sh` write a working link even when an operator changes that
port -- no separate templating step, and no longer a limitation (see "Kubernetes base (Cortex)"
for Cortex's own copy of this macro). In production, reach BOTH ports with one ssh tunnel command,
alongside the `$GRAFANA_PORT` tunnel for the dashboard itself:

```
ssh -L 3002:localhost:$GRAFANA_PORT -L $EVENTS_DOWNLOAD_PORT:localhost:$EVENTS_DOWNLOAD_PORT alice@events-host
```

**Who the download link trusts.** `download-event.py` checks no caller identity at all -- the
`event_id` in the URL is the only thing it checks. This is deliberate, not an oversight: an
`event_id` (events.md §6.1) is a random 128-bit value, effectively a capability, the same
security model as an unlisted document link -- not independently guessable or enumerable from
outside, and only ever learned by something that already has `events_researcher`-or-stronger
access to the `requests` view. The account/index limits above (profile, quota, index) and
`nginx.example.conf`'s rate limit on `/events/download` are defence in depth on top of that
model, not a substitute for it; this endpoint has no separate login of its own.

The download link works only while the event is still inside `otel_logs`'s 7-day TTL (see "What is
stored", above, and the "What is lost when something fails" table, below) -- an older `event_id`
gives a 404, same as one that was never real. A malformed id (not a 32-character hex string) never
reaches ClickHouse at all: `download-event.py` rejects it with a 400 first, and the query itself is
parameterized (ClickHouse HTTP's own `{id:String}`/`param_id`), never string-formatted SQL,
belt-and-braces against the same class of bug either guard alone would catch.

## What is lost when something fails

| Event | Effect |
|---|---|
| Collector down for a while | A host's own export queue is in-memory only (events.md §9, non-goal 4: no disk spool). An export that fails while the collector is down is lost; `producer.seq` surfaces the resulting gap (see the `gaps` view) so a researcher can see it happened, rather than silently undercounting. The `gaps` view only reports a loss between two stored rows -- a loss at the very start of a run, before its first stored row, is not reported (the view would otherwise mistake retention or a run older than this table for lost data; `006_curated_views.sql`'s own header comment). |
| ClickHouse down for a while | The collector's own retry (`retry_on_failure` in `otel-collector.yml`) retries for up to 1h (`max_elapsed_time`), queued on disk (`sending_queue`'s `file_storage/events_queue`, context-guru#1854 item 7) so queued batches also survive the collector itself restarting during the outage; an outage longer than min(1h, the time to fill the queue's 1000-batch capacity, `sending_queue`'s own `queue_size` default) still loses whatever didn't fit. |
| The collector starts before ClickHouse answers | The `clickhouseexporter` probes ClickHouse's schema once, in its own `start()`, not on retry (otelcol-contrib 0.165.0, `exporter/clickhouseexporter/exporter_logs.go`). If that probe fails, the exporter logs `schema detection failed` and never asks again: every row it inserts for the rest of that process's life has `EventName = ''`, so `request_events`, `ping_events` and `call_events` (they select by `EventName`) get no rows, even once ClickHouse comes back and the retry queue drains. `compose.yaml` now gates `otel-collector` on ClickHouse's `healthcheck` (`condition: service_healthy`, not `service_started`), and `install.sh`'s `wait_for_clickhouse` already runs before `start_collector`, so ClickHouse answers queries before the collector's first start. **This is not fixed for Cortex's own Deployment** (see "Kubernetes base (Cortex)"): this repo's `kustomization.yaml` has no `resources:`, so the Deployment, its probes and any `initContainer` are Cortex's own and need their own fix there. **Operator check after any restart where the collector and ClickHouse could have raced** (this includes a plain collector crash-restart while ClickHouse is down: Docker's `restart: unless-stopped` restarts the container on its own, without ever re-checking `depends_on` -- that check, and the `healthcheck` it waits on, only run on `docker compose up`): `SELECT countIf(EventName != ''), count() FROM otel_logs WHERE Timestamp > now() - INTERVAL 10 MINUTE`. If the first column is 0 and the second is not, restart only the collector -- a ClickHouse-only restart does not help: ClickHouse is already back; the collector's schema detection failed once and never re-runs, so only a collector restart fixes it. |
| A host restarts mid-session | `producer.run_id` changes; `producer.seq` restarts at 0 for the new run. No event is corrupted, but a researcher correlating across the restart needs both run ids. |
| An `event_id` is older than `otel_logs`' 7-day TTL | The download link gives a 404. The event's typed columns are still in the 4 typed tables (180-day default) and the curated views -- only the raw, full-attribute download is gone. |

## Tests

| Test | How to run | What it proves |
|---|---|---|
| Collector config | `otelcol-contrib validate --config=otel-collector.yml` | The config is valid. |
| Shell syntax | `bash -n install.sh && bash -n deploy.sh && bash -n upgrade-sql.sh` | The scripts parse. |
| Shell lint | `shellcheck -x install.sh deploy.sh upgrade-sql.sh` | No obvious shell bugs. |
| ClickHouse config is well-formed | `xmllint --noout clickhouse-config/*.xml` | Every server config file parses as XML. |
| Upgrade applies | Apply the old `clickhouse/*.sql` to an empty ClickHouse, then pipe `./upgrade-sql.sh` into it twice | The migrations and `MODIFY QUERY` apply, and a second run changes nothing. |
| Upgraded schema matches a fresh install (CI) | `./ci-upgrade-test.sh OLD_CLICKHOUSE_DIR` (`.github/workflows/events-collector.yaml`, every PR that touches this folder) | `upgrade-sql.sh` brings the base branch's real schema to the SAME state (every table/view's `SHOW CREATE TABLE`) as a fresh install of this PR's schema -- not just that it runs without an error. context-guru#1854 item 8. |
| DDL applies | `docker compose -f compose.yaml up -d`, then check `clickhouse-client --query 'SHOW TABLES'` | The schema in `clickhouse/*.sql` applies cleanly end to end. |
| Dashboard variable queries run as the dashboard's own account (CI) | part of `./ci-dashboard-sql-test.sh` | `gen_dashboards.py --emit-variable-sql`'s queries (`producer_id`, `download_url`) run under the real `events_grafana` account and its settings profile (`readonly = 2`), not the superuser -- context-guru#1887. Proves `getMacro('events_download_url')` actually works for that account, not only that the SQL is valid. |
| Kustomize base renders, every shared file is listed (CI) | `./ci-kustomize-test.sh` (`.github/workflows/events-collector.yaml`, every PR that touches this folder) | `kubectl kustomize deploy/events-collector` renders, and every top-level `clickhouse/*.sql`, `clickhouse-config/*.xml` (besides `download-url.xml`) and dashboard JSON file is listed in `kustomization.yaml` -- a new file cannot be forgotten. See "Kubernetes base (Cortex)". |
| Call tables and views | `./test-calls.sh` (needs docker or podman) | `call_events`, the 2 MVs into `ping_events`, `calls`, `savings`, `ping_windows` and `gaps` give the expected numbers for an inline call, a late call, keep-alive calls, a legacy ping, a committed substitute and spend entries with and without `call.id`; each dollar counts once, also after both backfills. |
| Allowlist/view agreement | `python3 clickhouse/check_allowlist.py` | Every `LogAttributes[...]` key the SQL reads matches `otel-collector.yml`'s E3 allowlist regex -- the two layers cannot silently drift apart. |
| Dashboard JSON is current | `python3 grafana/gen_dashboards.py --check` | The committed dashboard matches what the generator makes from its own source. |
| Every dashboard query runs (CI) | `./ci-dashboard-sql-test.sh` (`.github/workflows/events-collector.yaml`, every PR that touches this folder) | Every panel's and every variable's `rawSql` (`gen_dashboards.py --emit-sql`) runs against a live ClickHouse without error -- empty tables are enough to catch a SQL mistake like `ILLEGAL_AGGREGATION` or `UNKNOWN_IDENTIFIER` (context-guru#1854 item 6), though it proves nothing about a panel's numbers on real data. Run from a clean checkout only: its cleanup runs `docker compose down -v`, which drops any local `clickhouse` stack's volumes too. |
| Download service parses | `python3 -m py_compile download-event.py` | The script is at least syntactically valid Python. |
| Download service behaves | `python3 -m unittest deploy/events-collector/download-event_test.py` | The 400/404/502/200 outcomes, the `Content-Disposition` header, and that the ClickHouse query uses `param_id` rather than string-formatting the id in. |

## Not built yet

- **Real authentication.** Off today, same choice `deploy/central/` made (see "Authentication is
  off", above). Tracked in
  [context-guru#1777](https://github.com/rossoctl/context-guru/issues/1777). A token for each
  install, binding a token to a machine, mutual TLS, and how a consumer is given its credential
  are all undesigned. `otel-collector.yml`'s `bearertokenauth` block and `install.sh`'s
  `cmd_token` are kept, commented out/dormant, for this work to reuse.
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
- **A full schema-migration tool.** `upgrade-sql.sh` (see "Upgrade a running server") applies
  hand-written, idempotent `migrations/*.sql` files and re-syncs the MV queries. It does not
  compare a live table with the `00N` files, and it does not change a `TTL`.
- **A read replica for researcher load.** §9.1 allows one; none is wired here. Add it the same way
  as any other ClickHouse read-replica setup once load data says it's needed.
- **A Superset (or any second BI tool) integration.** Only Grafana is committed. A researcher
  wanting a different tool points it at this same ClickHouse instance themselves, with their own
  account (events.md §9.1, "Clients") -- the same way a researcher could always do, dashboard or
  not.
