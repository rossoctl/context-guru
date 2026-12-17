-- Landing table for the OTel Collector's `clickhouse` exporter (contrib `clickhouseexporter`).
-- This is the exporter's OWN fixed logs-table schema (column names/types it writes regardless
-- of what's inside); do not rename or retype a column here without also changing the exporter's
-- `logs_table_name`/schema override, if any.
--
-- Researchers never query this table directly (events.md §9.1). It exists only so the
-- materialized views below (002-005) can turn each row into a typed column set. TTL 7 days,
-- fixed by events.md §9.1 ("otel_logs landing table (short TTL)") -- not meant to be a deploy
-- knob, unlike the typed tables' retention (see 002-005).

CREATE TABLE IF NOT EXISTS otel_logs
(
    Timestamp          DateTime64(9),
    TraceId            String CODEC(ZSTD(1)),
    SpanId             String CODEC(ZSTD(1)),
    TraceFlags         UInt32,
    SeverityText       LowCardinality(String),
    SeverityNumber     Int32,
    ServiceName        LowCardinality(String),
    Body               String CODEC(ZSTD(1)),
    ResourceSchemaUrl  String CODEC(ZSTD(1)),
    ResourceAttributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    ScopeSchemaUrl     String CODEC(ZSTD(1)),
    ScopeName          String CODEC(ZSTD(1)),
    ScopeVersion       String CODEC(ZSTD(1)),
    ScopeAttributes    Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    LogAttributes      Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    EventName          LowCardinality(String),

    INDEX idx_event_name EventName TYPE set(10) GRANULARITY 4,
    INDEX idx_res_attr_key mapKeys(ResourceAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_log_attr_key mapKeys(LogAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    -- download-event.py's own lookup needs this: idx_log_attr_key only prunes on attribute
    -- NAMES (mapKeys), not this VALUE, so a lookup by event_id without this index scans the
    -- whole 7-day table. install.sh's add_missing_indexes runs the same ADD INDEX/MATERIALIZE
    -- statement for a server that already has this table (CREATE TABLE IF NOT EXISTS is a no-op
    -- there) -- a change to this definition must be copied there too, nothing checks that they
    -- still match.
    INDEX idx_event_id LogAttributes['event_id'] TYPE bloom_filter(0.01) GRANULARITY 1
)
ENGINE = MergeTree
PARTITION BY toDate(Timestamp)
ORDER BY (ServiceName, EventName, toUnixTimestamp(Timestamp))
TTL toDateTime(Timestamp) + INTERVAL 7 DAY
SETTINGS index_granularity = 8192;
