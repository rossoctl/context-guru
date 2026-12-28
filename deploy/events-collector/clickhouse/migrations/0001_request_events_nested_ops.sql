-- Migration 0001: bring an EXISTING request_events table to the column shape of
-- 002_request_events.sql (context-guru #1844, Phase 0). A fresh install already has this shape
-- (002's CREATE TABLE), so every statement below is a no-op there.
--
-- Why it is needed: 002's `CREATE TABLE IF NOT EXISTS` skips a table that already exists, so a
-- new column in 002 never reaches a running server by itself.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS skips a column that exists, and MODIFY COLUMN to the type
-- the column already has changes nothing. Safe to run on every install.
--
-- Run it through ../upgrade-sql.sh, not alone: the materialized view must change in the same pass
-- (`ALTER TABLE request_events_mv MODIFY QUERY`), and upgrade-sql.sh emits that from 002 itself.

-- prefix_at_messages came with #1842 (body.out only). No migration shipped with it.
ALTER TABLE request_events ADD COLUMN IF NOT EXISTS
    prefix_at_messages Array(Tuple(hash String, bytes UInt32)) AFTER prefix_at_breakpoints;

-- The forwarded body's cache marks (body.out.*). The existing `breakpoints` and
-- `prefix_at_breakpoints` columns stay the received body (body.in.*).
ALTER TABLE request_events ADD COLUMN IF NOT EXISTS
    out_breakpoints Array(Tuple(section LowCardinality(String), index UInt32, ttl LowCardinality(String))) AFTER prefix_at_breakpoints;
ALTER TABLE request_events ADD COLUMN IF NOT EXISTS
    out_prefix_at_breakpoints Array(String) AFTER out_breakpoints;

-- acct_ops gains the call's token tiers. ClickHouse casts a named Tuple to a named Tuple BY NAME,
-- so the existing entries keep every old member and get NULL for the 4 new ones. The type below
-- must equal 002's `acct_ops` type exactly.
ALTER TABLE request_events MODIFY COLUMN acct_ops Array(Tuple(
    kind       LowCardinality(String),
    operator   LowCardinality(String),
    change     String,
    reapplied  Bool,
    dry_run    Bool,
    saved      Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32),
    caused     Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32),
    estimated  Bool,
    size_before_bytes       Nullable(Int64),
    size_before_tokens      Nullable(Int64),
    size_before_media_bytes Nullable(Int64),
    size_after_bytes        Nullable(Int64),
    size_after_tokens       Nullable(Int64),
    size_after_media_bytes  Nullable(Int64),
    marker_bytes  Nullable(UInt32),
    at_section    LowCardinality(Nullable(String)),
    at_index      Nullable(UInt32),
    call_model          Nullable(String),
    call_host_hash      Nullable(String),
    call_input_tokens          Nullable(UInt32),
    call_cache_read_tokens     Nullable(UInt32),
    call_cache_write_5m_tokens Nullable(UInt32),
    call_cache_write_1h_tokens Nullable(UInt32),
    call_output_tokens  Nullable(UInt32),
    call_detached       Nullable(Bool),
    call_component      LowCardinality(Nullable(String)),
    call_purpose        LowCardinality(Nullable(String)),
    call_cold           Nullable(Bool),
    call_escalated      Nullable(Bool),
    call_candidate_tokens Nullable(UInt32),
    call_accepted       Nullable(Bool),
    call_rejection      LowCardinality(Nullable(String)),
    call_latency_ms     Nullable(UInt32),
    call_cost           Nullable(Float64)
)) SETTINGS mutations_sync = 2;
