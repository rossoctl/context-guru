-- Typed table + materialized view for `accountant.signal` (events.md §6.1, §6.2 minus
-- request_hash/thread, and §6.13).

CREATE TABLE IF NOT EXISTS signal_events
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
    tenant_hash   Nullable(String),
    project_hash  Nullable(String),

    signal_event   LowCardinality(String),
    signal_kind    LowCardinality(String),
    signal_effect  LowCardinality(String),

    at DateTime64(3)
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(at)
ORDER BY (session_hash, at)
TTL toDateTime(at) + INTERVAL 180 DAY  -- SIGNAL_EVENTS_RETENTION_DAYS, sed'd by install.sh
SETTINGS nullable_serialization_version = 'allow_sparse';

CREATE MATERIALIZED VIEW IF NOT EXISTS signal_events_mv
TO signal_events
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

    LogAttributes['session_hash']                 AS session_hash,
    nullIf(LogAttributes['tenant_hash'], '')         AS tenant_hash,
    nullIf(LogAttributes['project_hash'], '')          AS project_hash,

    LogAttributes['signal.event']   AS signal_event,
    LogAttributes['signal.kind']     AS signal_kind,
    LogAttributes['signal.effect']    AS signal_effect,

    Timestamp AS at
FROM otel_logs
WHERE EventName = 'accountant.signal';
