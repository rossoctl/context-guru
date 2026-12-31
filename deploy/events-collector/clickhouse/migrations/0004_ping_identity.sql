-- Migration 0004: tenant_hash, user_hash, project_hash and thread_parent on ping_events
-- (context-guru #1915). request_events and call_events already carry this identity subset
-- (events.md §6.2); ping_events stopped at thread_turn. A fresh install already has this shape
-- (003's CREATE TABLE), so every statement below is a no-op there.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS skips a column that exists. Safe to run on every install.
--
-- Run it through ../upgrade-sql.sh, not alone: the MV queries that fill these columns
-- (ping_events_mv from accountant.ping, ping_events_call_mv from accountant.call) change in the
-- same pass, from 003's own CREATE MATERIALIZED VIEW statements (upgrade-sql.sh step 3).
--
-- No producer sets any of the four on a ping today (#1915's own 7-day finding: 0 of 2,189 pings
-- carried tenant_hash or thread.parent), so this migration adds no backfill. A hosted proxy will
-- start sending them; a separate accountant/proxy PR sets thread_parent on a ping (#1915's own
-- "What it blocks" / Proposal item 3).
--
-- Column order after this migration matches 003_ping_events.sql's CREATE TABLE, so a fresh
-- install and an upgraded install end with the same column order.
ALTER TABLE ping_events ADD COLUMN IF NOT EXISTS
    user_hash Nullable(String) AFTER event_name;
ALTER TABLE ping_events ADD COLUMN IF NOT EXISTS
    tenant_hash Nullable(String) AFTER request_hash;
ALTER TABLE ping_events ADD COLUMN IF NOT EXISTS
    project_hash Nullable(String) AFTER tenant_hash;
ALTER TABLE ping_events ADD COLUMN IF NOT EXISTS
    thread_parent Nullable(String) AFTER thread_id;
