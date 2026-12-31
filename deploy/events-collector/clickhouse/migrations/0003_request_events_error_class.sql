-- Migration 0003: the provider error class on request_events (context-guru #1914). A fresh
-- install already has this shape (002's CREATE TABLE), so every statement below is a no-op
-- there.
--
-- call_events already has the matching call_error_* columns (005_call_events.sql, #1876). This
-- migration brings request_events to the same shape for resp.error.* (events.md §6.6.2).
--
-- Idempotent: ADD COLUMN IF NOT EXISTS skips a column that exists. Safe to run on every install.
--
-- Run it through ../upgrade-sql.sh, not alone: the materialized view must change in the same
-- pass (`ALTER TABLE request_events_mv MODIFY QUERY`), and upgrade-sql.sh emits that from 002
-- itself.

ALTER TABLE request_events ADD COLUMN IF NOT EXISTS
    resp_error_provider_type LowCardinality(Nullable(String)) AFTER resp_error_kind;
ALTER TABLE request_events ADD COLUMN IF NOT EXISTS
    resp_error_class LowCardinality(Nullable(String)) AFTER resp_error_provider_type;
ALTER TABLE request_events ADD COLUMN IF NOT EXISTS
    resp_error_prompt_tokens Nullable(UInt32) AFTER resp_error_class;
ALTER TABLE request_events ADD COLUMN IF NOT EXISTS
    resp_error_max_tokens Nullable(UInt32) AFTER resp_error_prompt_tokens;
ALTER TABLE request_events ADD COLUMN IF NOT EXISTS
    resp_error_limit_tokens Nullable(UInt32) AFTER resp_error_max_tokens;
