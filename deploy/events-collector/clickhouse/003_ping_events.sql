-- Typed table + materialized views for the keep-alive pings (events.md §6.1, the ping subset of
-- §6.2, §6.10 and §6.15.3). Same retention-knob convention as 002_request_events.sql: install.sh
-- seds the INTERVAL below.
--
-- Two MVs fill ping_events, one for each event name of a keep-alive:
--   - ping_events_mv: `accountant.ping` (deprecated, §6.10), the default mode of a run;
--   - ping_events_call_mv: `accountant.call` with call.reason `keepalive`, from a run with
--     WithKeepAliveCalls. It maps each call.* / call.keepalive.* field to the cg_ping_* column of
--     the same meaning (§6.15, the mapping table).
-- One run sends each keep-alive under one event name only (§6.15.3), so no keep-alive gets two
-- rows. `event_name` says which MV wrote a row. The `calls` view (006) reads only the
-- `accountant.ping` rows, because call_events already holds the other ones.

CREATE TABLE IF NOT EXISTS ping_events
(
    schema_version              UInt32,
    event_id                    String,
    hash_key_id                 String,
    producer_seq                UInt64,
    producer_id                 String,
    producer_run_id              String,
    producer_kind                LowCardinality(String),
    producer_version              String,
    producer_accountant_version    String,
    cg_engine_version               Nullable(String),
    -- The event the row came from: 'accountant.ping', or 'accountant.call' for a keep-alive call.
    -- The DEFAULT gives the rows from before migration 0002 their real value.
    event_name                      LowCardinality(String) DEFAULT 'accountant.ping',

    -- §6.2 identity: context-guru#1915 adds tenant_hash, user_hash, project_hash and
    -- thread_parent, the same subset request_events and call_events already carry. No producer
    -- sets any of the four on a ping today (#1915's own finding); a hosted proxy will.
    user_hash     Nullable(String),
    session_hash  String,
    request_hash  Nullable(String),   -- §6.2: a ping's own identity subset omits some request-only fields
    tenant_hash   Nullable(String),
    project_hash  Nullable(String),
    thread_id     String,
    thread_parent Nullable(String),
    thread_turn   Nullable(UInt32),

    cg_ping_window              String,
    cg_ping_kind                LowCardinality(String),
    cg_ping_index               UInt32,
    cg_ping_outcome             LowCardinality(String),
    cg_ping_refuse_reason       LowCardinality(Nullable(String)),
    cg_ping_scheduled_offset_ms Nullable(UInt32),
    cg_ping_prefix_tokens       Nullable(UInt32),
    cg_ping_projected_cost      Nullable(Float64),
    cg_ping_status              Nullable(UInt32),
    cg_ping_error_kind          LowCardinality(Nullable(String)),
    cg_ping_latency_ms          Nullable(UInt32),
    cg_ping_tokens_input          Nullable(UInt32),
    cg_ping_tokens_cache_read      Nullable(UInt32),
    cg_ping_tokens_cache_write_5m   Nullable(UInt32),
    cg_ping_tokens_cache_write_1h    Nullable(UInt32),
    cg_ping_tokens_output              Nullable(UInt32),
    cg_ping_cost                 Nullable(Float64),
    cg_ping_currency             LowCardinality(Nullable(String)),
    -- The keeper's own refresh decision for this one ping (events.md §6.10, §6.15; context-guru
    -- #1910 follow-up): 'paid' | 'not_worth_it' | 'other'. NULL when this ping was never a
    -- refresh decision at all (no candidate, or not an existing reserve to refresh). From
    -- cg.ping.summary_refresh on an `accountant.ping` row, call.keepalive.summary_refresh on an
    -- `accountant.call` row (ping_events_call_mv) -- both land in this one column.
    cg_ping_summary_refresh      LowCardinality(Nullable(String)),

    -- Extras (§6.12, context-guru#1916): the same x_num/x_str rule as 002_request_events.sql and
    -- 005_call_events.sql, so a ping can carry one too (for example x.thread_kind). A ping had no
    -- extras before #1916; every row from before it reads an empty map, the Map type's own zero
    -- value, no DEFAULT needed.
    x_num Map(String, Float64),
    x_str Map(String, String),

    at DateTime64(3)
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(at)
ORDER BY (session_hash, thread_id, at)
TTL toDateTime(at) + INTERVAL 180 DAY  -- PING_EVENTS_RETENTION_DAYS, sed'd by install.sh
SETTINGS nullable_serialization_version = 'allow_sparse';

CREATE MATERIALIZED VIEW IF NOT EXISTS ping_events_mv
TO ping_events
AS
SELECT
    toUInt32OrZero(LogAttributes['schema_version'])    AS schema_version,
    LogAttributes['event_id']                            AS event_id,
    LogAttributes['hash_key_id']                          AS hash_key_id,
    toUInt64OrZero(LogAttributes['producer.seq'])          AS producer_seq,
    -- events.md §6.1's resource table: OTel-standard `service.*` names, not an
    -- accountant-specific one (round-5 review finding 3); cg_engine_version is the resource
    -- attribute `cg.engine.version`, not the record attribute `cg.engine.config_hash` (finding 4).
    ResourceAttributes['service.instance.id']                AS producer_id,
    ResourceAttributes['producer.run_id']                     AS producer_run_id,
    ResourceAttributes['service.name']                         AS producer_kind,
    ResourceAttributes['service.version']                        AS producer_version,
    ResourceAttributes['producer.accountant.version']               AS producer_accountant_version,
    nullIf(ResourceAttributes['cg.engine.version'], '')               AS cg_engine_version,
    EventName                                                            AS event_name,

    nullIf(LogAttributes['user_hash'], '')           AS user_hash,
    LogAttributes['session_hash']                   AS session_hash,
    nullIf(LogAttributes['request_hash'], '')         AS request_hash,
    nullIf(LogAttributes['tenant_hash'], '')           AS tenant_hash,
    nullIf(LogAttributes['project_hash'], '')           AS project_hash,
    LogAttributes['thread.id']                         AS thread_id,
    nullIf(LogAttributes['thread.parent'], '')          AS thread_parent,
    toUInt32OrNull(LogAttributes['thread.turn'])        AS thread_turn,

    LogAttributes['cg.ping.window']                        AS cg_ping_window,
    LogAttributes['cg.ping.kind']                            AS cg_ping_kind,
    toUInt32OrZero(LogAttributes['cg.ping.index'])             AS cg_ping_index,
    LogAttributes['cg.ping.outcome']                             AS cg_ping_outcome,
    nullIf(LogAttributes['cg.ping.refuse_reason'], '')             AS cg_ping_refuse_reason,
    toUInt32OrNull(LogAttributes['cg.ping.scheduled_offset_ms'])     AS cg_ping_scheduled_offset_ms,
    toUInt32OrNull(LogAttributes['cg.ping.prefix_tokens'])             AS cg_ping_prefix_tokens,
    toFloat64OrNull(LogAttributes['cg.ping.projected_cost'])             AS cg_ping_projected_cost,
    toUInt32OrNull(LogAttributes['cg.ping.status'])                        AS cg_ping_status,
    nullIf(LogAttributes['cg.ping.error_kind'], '')                          AS cg_ping_error_kind,
    toUInt32OrNull(LogAttributes['cg.ping.latency_ms'])                        AS cg_ping_latency_ms,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['cg.ping.tokens'], 'input'))      AS cg_ping_tokens_input,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['cg.ping.tokens'], 'cache_read'))  AS cg_ping_tokens_cache_read,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['cg.ping.tokens'], 'cache_write_5m')) AS cg_ping_tokens_cache_write_5m,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['cg.ping.tokens'], 'cache_write_1h')) AS cg_ping_tokens_cache_write_1h,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['cg.ping.tokens'], 'output'))          AS cg_ping_tokens_output,
    toFloat64OrNull(LogAttributes['cg.ping.cost'])                                       AS cg_ping_cost,
    nullIf(LogAttributes['cg.ping.currency'], '')                                          AS cg_ping_currency,
    nullIf(LogAttributes['cg.ping.summary_refresh'], '')                                     AS cg_ping_summary_refresh,

    -- Extras (§6.12, context-guru#1916): the same rule as 002_request_events.sql's own comment.
    mapApply(
        (k, v) -> (splitByChar('.', k)[-1], multiIf(v = 'true', 1.0, v = 'false', 0.0, toFloat64OrZero(v))),
        mapFilter((k, v) -> startsWith(k, 'x.') AND (v IN ('true', 'false') OR toFloat64OrNull(v) IS NOT NULL), LogAttributes)
    ) AS x_num,
    mapApply(
        (k, v) -> (splitByChar('.', k)[-1], v),
        mapFilter((k, v) -> startsWith(k, 'x.') AND v NOT IN ('true', 'false') AND toFloat64OrNull(v) IS NULL
            AND (match(v, '^[0-9a-f]{32}$') OR match(v, '^[a-z][a-z0-9_]{0,31}$')), LogAttributes)
    ) AS x_str,

    Timestamp AS at
FROM otel_logs
WHERE EventName = 'accountant.ping';

-- A keep-alive sent as `accountant.call` (§6.15.3). A call carries no request_hash and no
-- thread.turn (§6.2), so both are NULL, as on an `accountant.ping` row. cg.ping.outcome, .status,
-- .error_kind, .latency_ms, .tokens, .cost and .currency are the generic call.* fields; the rest
-- are call.keepalive.* (§6.15).
CREATE MATERIALIZED VIEW IF NOT EXISTS ping_events_call_mv
TO ping_events
AS
SELECT
    toUInt32OrZero(LogAttributes['schema_version'])    AS schema_version,
    LogAttributes['event_id']                            AS event_id,
    LogAttributes['hash_key_id']                          AS hash_key_id,
    toUInt64OrZero(LogAttributes['producer.seq'])          AS producer_seq,
    ResourceAttributes['service.instance.id']                AS producer_id,
    ResourceAttributes['producer.run_id']                     AS producer_run_id,
    ResourceAttributes['service.name']                         AS producer_kind,
    ResourceAttributes['service.version']                        AS producer_version,
    ResourceAttributes['producer.accountant.version']               AS producer_accountant_version,
    nullIf(ResourceAttributes['cg.engine.version'], '')               AS cg_engine_version,
    EventName                                                            AS event_name,

    nullIf(LogAttributes['user_hash'], '')           AS user_hash,
    LogAttributes['session_hash']                   AS session_hash,
    CAST(NULL AS Nullable(String))                   AS request_hash,
    nullIf(LogAttributes['tenant_hash'], '')           AS tenant_hash,
    nullIf(LogAttributes['project_hash'], '')           AS project_hash,
    LogAttributes['thread.id']                         AS thread_id,
    nullIf(LogAttributes['thread.parent'], '')          AS thread_parent,
    CAST(NULL AS Nullable(UInt32))                      AS thread_turn,

    LogAttributes['call.keepalive.window']                        AS cg_ping_window,
    LogAttributes['call.keepalive.kind']                            AS cg_ping_kind,
    toUInt32OrZero(LogAttributes['call.keepalive.index'])             AS cg_ping_index,
    LogAttributes['call.outcome']                                       AS cg_ping_outcome,
    nullIf(LogAttributes['call.keepalive.refuse_reason'], '')             AS cg_ping_refuse_reason,
    toUInt32OrNull(LogAttributes['call.keepalive.scheduled_offset_ms'])     AS cg_ping_scheduled_offset_ms,
    toUInt32OrNull(LogAttributes['call.keepalive.prefix_tokens'])             AS cg_ping_prefix_tokens,
    toFloat64OrNull(LogAttributes['call.keepalive.projected_cost'])             AS cg_ping_projected_cost,
    toUInt32OrNull(LogAttributes['call.status'])                                  AS cg_ping_status,
    nullIf(LogAttributes['call.error_kind'], '')                                    AS cg_ping_error_kind,
    toUInt32OrNull(LogAttributes['call.latency_ms'])                                  AS cg_ping_latency_ms,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'input'))                AS cg_ping_tokens_input,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'cache_read'))            AS cg_ping_tokens_cache_read,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'cache_write_5m'))         AS cg_ping_tokens_cache_write_5m,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'cache_write_1h'))          AS cg_ping_tokens_cache_write_1h,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'output'))                   AS cg_ping_tokens_output,
    toFloat64OrNull(LogAttributes['call.cost'])                                                AS cg_ping_cost,
    nullIf(LogAttributes['call.currency'], '')                                                   AS cg_ping_currency,
    nullIf(LogAttributes['call.keepalive.summary_refresh'], '')                                     AS cg_ping_summary_refresh,

    -- Extras (§6.12, context-guru#1916): the same rule as 002_request_events.sql's own comment.
    -- A keep-alive sent as accountant.call carries the SAME call.* extras any other call does
    -- (events/emitter.go's own Call, not a separate ping-only path), so this MV reads them the
    -- same way 005_call_events.sql does.
    mapApply(
        (k, v) -> (splitByChar('.', k)[-1], multiIf(v = 'true', 1.0, v = 'false', 0.0, toFloat64OrZero(v))),
        mapFilter((k, v) -> startsWith(k, 'x.') AND (v IN ('true', 'false') OR toFloat64OrNull(v) IS NOT NULL), LogAttributes)
    ) AS x_num,
    mapApply(
        (k, v) -> (splitByChar('.', k)[-1], v),
        mapFilter((k, v) -> startsWith(k, 'x.') AND v NOT IN ('true', 'false') AND toFloat64OrNull(v) IS NULL
            AND (match(v, '^[0-9a-f]{32}$') OR match(v, '^[a-z][a-z0-9_]{0,31}$')), LogAttributes)
    ) AS x_str,

    Timestamp AS at
FROM otel_logs
WHERE EventName = 'accountant.call' AND LogAttributes['call.reason'] = 'keepalive';
