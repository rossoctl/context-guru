-- Typed table + materialized view for `accountant.ping` (events.md §6.1, the ping subset of
-- §6.2, and §6.10). Same retention-knob convention as 002_request_events.sql: install.sh seds
-- the INTERVAL below.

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

    session_hash  String,
    request_hash  Nullable(String),   -- §6.2: a ping's own identity subset omits some request-only fields
    thread_id     String,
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

    LogAttributes['session_hash']                   AS session_hash,
    nullIf(LogAttributes['request_hash'], '')         AS request_hash,
    LogAttributes['thread.id']                         AS thread_id,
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

    Timestamp AS at
FROM otel_logs
WHERE EventName = 'accountant.ping';
