-- Migration 0002: the accountant.call event (context-guru #1844, Phase 4). A fresh install already
-- has this shape (002's and 003's CREATE TABLE), so every statement below is a no-op there.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS skips a column that exists, and MODIFY COLUMN to the type
-- the column already has changes nothing. Safe to run on every install.
--
-- Run it through ../upgrade-sql.sh, not alone: the materialized views must change in the same
-- pass, and the new table call_events and the new MVs call_events_mv and ping_events_call_mv
-- come from 003 and 005 (upgrade-sql.sh step 2).

-- ping_events gets a second source: a keep-alive sent as accountant.call (ping_events_call_mv).
-- event_name says which event a row came from. Each row from before this migration came from
-- accountant.ping, so the DEFAULT gives it the right value.
ALTER TABLE ping_events ADD COLUMN IF NOT EXISTS
    event_name LowCardinality(String) DEFAULT 'accountant.ping' AFTER cg_engine_version;

-- acct_ops: the current type (002's `acct_ops`, exactly). Only one migration holds the acct_ops
-- MODIFY COLUMN: an older copy would cast the column back to its old type on each run. A later
-- type change moves this statement to its own new migration and removes it here, as this one did
-- with 0001. ClickHouse casts a named Tuple
-- to a named Tuple BY NAME, so an existing entry keeps every member it has and gets NULL for a new
-- one: from 0001 the 4 call token tiers, from 0002 call_id, call_reason and applied_call.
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
        call_cost           Nullable(Float64),
        call_id             Nullable(String),
        call_reason         LowCardinality(Nullable(String)),
        applied_call        Nullable(String)
)) SETTINGS mutations_sync = 2;
