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

-- acct_ops gained the call's token tiers here (call_input_tokens, call_cache_read_tokens,
-- call_cache_write_5m_tokens, call_cache_write_1h_tokens). Its MODIFY COLUMN moved to migration
-- 0002, which holds the current acct_ops type. Only ONE migration may hold that statement: an
-- older copy here would cast the column back to the old type on each run, and so drop the
-- members that a later migration added.
