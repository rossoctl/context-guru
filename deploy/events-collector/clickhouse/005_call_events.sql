-- Typed table + materialized view for `accountant.call` (events.md §6.1, §6.2 without
-- request_hash and thread.turn, §6.6.2 and §6.15). One row for each model call that the HOST
-- made itself: an inline call, a late call, and (with WithKeepAliveCalls) a keep-alive.
-- Same retention-knob convention as 002_request_events.sql: install.sh seds the INTERVAL below.
--
-- The file name shares the 005 prefix with 005_stats_events.sql on purpose: the curated views in
-- 006 read this table, so it must be created before 006 on a fresh install (the ClickHouse
-- entrypoint runs the files in name order), and upgrade-sql.sh and check_allowlist.py read the
-- MVs of every 00[2-5]_*.sql file.
--
-- A keep-alive call also goes into ping_events, through ping_events_call_mv in
-- 003_ping_events.sql. So the ping views keep working for both event names (§6.15.3). The
-- `calls` view (006) counts each host call once (§6.15.2).

CREATE TABLE IF NOT EXISTS call_events
(
    -- §6.1 envelope + resource attributes
    schema_version              UInt32,
    event_id                    String,
    hash_key_id                 String,
    producer_seq                UInt64,
    producer_id                 String,
    producer_run_id             String,
    producer_kind               LowCardinality(String),
    producer_version            String,
    producer_accountant_version String,
    cg_engine_version           Nullable(String),

    -- §6.2 identity: a call carries no request_hash and no thread.turn. Its parent request is
    -- call_parent_request_hash.
    user_hash              Nullable(String),
    session_hash           String,
    provider_request_hash  Nullable(String),
    tenant_hash            Nullable(String),
    project_hash           Nullable(String),
    workload_hash          Nullable(String),
    thread_id              String,
    thread_parent          Nullable(String),

    -- §6.15 call.*
    call_id                  Nullable(String),   -- absent on a converted ping (§6.15.3)
    call_parent_request_hash Nullable(String),
    call_reason              LowCardinality(Nullable(String)),
    call_component           LowCardinality(Nullable(String)),
    call_purpose             LowCardinality(Nullable(String)),
    call_outcome             LowCardinality(Nullable(String)),
    call_model               Nullable(String),
    call_route_host_hash     Nullable(String),
    call_tokens_input          Nullable(UInt32),
    call_tokens_cache_read     Nullable(UInt32),
    call_tokens_cache_write_5m Nullable(UInt32),
    call_tokens_cache_write_1h Nullable(UInt32),
    call_tokens_output         Nullable(UInt32),
    call_detached            Bool,
    call_status              Nullable(UInt32),
    call_error_kind          LowCardinality(Nullable(String)),
    -- §6.6.2 provider error class, under call.error.*
    call_error_provider_type LowCardinality(Nullable(String)),
    call_error_class         LowCardinality(Nullable(String)),
    call_error_prompt_tokens Nullable(UInt32),
    call_error_max_tokens    Nullable(UInt32),
    call_error_limit_tokens  Nullable(UInt32),
    call_latency_ms          Nullable(UInt32),
    call_cost                Nullable(Float64),
    call_currency            LowCardinality(Nullable(String)),

    -- §6.15 call.keepalive.*: only when call_reason = 'keepalive'
    call_keepalive_window              Nullable(String),
    call_keepalive_kind                LowCardinality(Nullable(String)),
    call_keepalive_index               Nullable(UInt32),
    call_keepalive_refuse_reason       LowCardinality(Nullable(String)),
    call_keepalive_scheduled_offset_ms Nullable(UInt32),
    call_keepalive_prefix_tokens       Nullable(UInt32),
    call_keepalive_projected_cost      Nullable(Float64),

    -- §6.12 extras, as in request_events
    x_num Map(String, Float64),
    x_str Map(String, String),

    at DateTime64(3)
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(at)
ORDER BY (session_hash, thread_id, at)
TTL toDateTime(at) + INTERVAL 180 DAY  -- CALL_EVENTS_RETENTION_DAYS, sed'd by install.sh
SETTINGS nullable_serialization_version = 'allow_sparse';

CREATE MATERIALIZED VIEW IF NOT EXISTS call_events_mv
TO call_events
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

    nullIf(LogAttributes['user_hash'], '')               AS user_hash,
    LogAttributes['session_hash']                         AS session_hash,
    nullIf(LogAttributes['provider_request_hash'], '')      AS provider_request_hash,
    nullIf(LogAttributes['tenant_hash'], '')                 AS tenant_hash,
    nullIf(LogAttributes['project_hash'], '')                 AS project_hash,
    nullIf(LogAttributes['workload_hash'], '')                 AS workload_hash,
    LogAttributes['thread.id']                                   AS thread_id,
    nullIf(LogAttributes['thread.parent'], '')                    AS thread_parent,

    nullIf(LogAttributes['call.id'], '')                     AS call_id,
    nullIf(LogAttributes['call.parent_request_hash'], '')     AS call_parent_request_hash,
    nullIf(LogAttributes['call.reason'], '')                   AS call_reason,
    nullIf(LogAttributes['call.component'], '')                 AS call_component,
    nullIf(LogAttributes['call.purpose'], '')                    AS call_purpose,
    nullIf(LogAttributes['call.outcome'], '')                     AS call_outcome,
    nullIf(LogAttributes['call.model'], '')                        AS call_model,
    nullIf(LogAttributes['call.route.host_hash'], '')               AS call_route_host_hash,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'input'))          AS call_tokens_input,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'cache_read'))      AS call_tokens_cache_read,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'cache_write_5m'))  AS call_tokens_cache_write_5m,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'cache_write_1h'))  AS call_tokens_cache_write_1h,
    toUInt32OrNull(JSONExtractRaw(LogAttributes['call.tokens'], 'output'))          AS call_tokens_output,
    (LogAttributes['call.detached'] IN ('true','1'))                                 AS call_detached,
    toUInt32OrNull(LogAttributes['call.status'])                                      AS call_status,
    nullIf(LogAttributes['call.error_kind'], '')                                       AS call_error_kind,
    nullIf(LogAttributes['call.error.provider_type'], '')                               AS call_error_provider_type,
    nullIf(LogAttributes['call.error.class'], '')                                        AS call_error_class,
    toUInt32OrNull(LogAttributes['call.error.prompt_tokens'])                             AS call_error_prompt_tokens,
    toUInt32OrNull(LogAttributes['call.error.max_tokens'])                                 AS call_error_max_tokens,
    toUInt32OrNull(LogAttributes['call.error.limit_tokens'])                                AS call_error_limit_tokens,
    toUInt32OrNull(LogAttributes['call.latency_ms'])                                         AS call_latency_ms,
    toFloat64OrNull(LogAttributes['call.cost'])                                               AS call_cost,
    nullIf(LogAttributes['call.currency'], '')                                                 AS call_currency,

    nullIf(LogAttributes['call.keepalive.window'], '')                     AS call_keepalive_window,
    nullIf(LogAttributes['call.keepalive.kind'], '')                        AS call_keepalive_kind,
    toUInt32OrNull(LogAttributes['call.keepalive.index'])                    AS call_keepalive_index,
    nullIf(LogAttributes['call.keepalive.refuse_reason'], '')                 AS call_keepalive_refuse_reason,
    toUInt32OrNull(LogAttributes['call.keepalive.scheduled_offset_ms'])        AS call_keepalive_scheduled_offset_ms,
    toUInt32OrNull(LogAttributes['call.keepalive.prefix_tokens'])               AS call_keepalive_prefix_tokens,
    toFloat64OrNull(LogAttributes['call.keepalive.projected_cost'])              AS call_keepalive_projected_cost,

    -- The same extras rule as 002_request_events.sql (see its comment).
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
WHERE EventName = 'accountant.call';
