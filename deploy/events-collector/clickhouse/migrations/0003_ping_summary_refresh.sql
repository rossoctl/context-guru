-- Migration 0003: the keeper's own keep-alive refresh decision, reported on the ping instead of
-- the request (context-guru #1910 follow-up; accountant#261). A fresh install already has this
-- shape (003's CREATE TABLE), so the statement below is a no-op there.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS skips a column that exists. Safe to run on every install.
--
-- Run it through ../upgrade-sql.sh, not alone: the MV queries that fill this column
-- (ping_events_mv from cg.ping.summary_refresh, ping_events_call_mv from
-- call.keepalive.summary_refresh) change in the same pass, from 003's own CREATE MATERIALIZED
-- VIEW statements (upgrade-sql.sh step 3).
--
-- request_events keeps its own cg_summary_refresh column (002_request_events.sql) for rows from
-- before this move: this migration only adds ping_events' column, it does not touch or drop that
-- one.
ALTER TABLE ping_events ADD COLUMN IF NOT EXISTS
    cg_ping_summary_refresh LowCardinality(Nullable(String)) AFTER cg_ping_currency;
