-- Typed table + materialized view for `accountant.stats` (events.md §6.1 + §6.11). Sort key is
-- producer identity + seq, not session/thread: a stats event is per-producer-run, not per-request.

CREATE TABLE IF NOT EXISTS stats_events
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

    stats_emitted       UInt64,
    stats_refused        UInt64,
    stats_export_errors   UInt64,
    stats_uptime_s          UInt64,
    stats_extra_dropped      UInt64,
    extras Array(Tuple(
        key  String,
        type LowCardinality(String),
        enum Nullable(String),
        unit Nullable(String)
    )),

    at DateTime64(3)
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(at)
ORDER BY (producer_id, producer_run_id, producer_seq)
TTL toDateTime(at) + INTERVAL 180 DAY  -- STATS_EVENTS_RETENTION_DAYS, sed'd by install.sh
SETTINGS nullable_serialization_version = 'allow_sparse';

CREATE MATERIALIZED VIEW IF NOT EXISTS stats_events_mv
TO stats_events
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

    toUInt64OrZero(LogAttributes['stats.emitted'])        AS stats_emitted,
    toUInt64OrZero(LogAttributes['stats.refused'])          AS stats_refused,
    toUInt64OrZero(LogAttributes['stats.export_errors'])     AS stats_export_errors,
    toUInt64OrZero(LogAttributes['stats.uptime_s'])           AS stats_uptime_s,
    toUInt64OrZero(LogAttributes['stats.extra_dropped'])        AS stats_extra_dropped,
    JSONExtract(LogAttributes['extras'], 'Array(Tuple(key String, type String, enum Nullable(String), unit Nullable(String)))') AS extras,

    Timestamp AS at
FROM otel_logs
WHERE EventName = 'accountant.stats';
