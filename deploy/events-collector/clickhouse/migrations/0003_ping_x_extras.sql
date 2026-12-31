-- Migration 0003: ping_events gets the §6.12 extras maps (context-guru#1916). A fresh install
-- already has this shape (003's CREATE TABLE), so the statements below are a no-op there.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS skips a column that exists. Safe to run on every install.
--
-- The file name sorts after 0003_ping_summary_refresh.sql on purpose: the x_num column goes AFTER
-- cg_ping_summary_refresh, so that column must exist first, and an upgraded table then has the same
-- column order as 003's CREATE TABLE.
--
-- Run it through ../upgrade-sql.sh, not alone: the MVs must change to the 003 file's own query in
-- the same pass, or the new columns stay empty.
--
-- A ping had no extras before #1916; every row from before this migration reads an empty map,
-- the Map type's own zero value -- no DEFAULT needed, unlike event_name in migration 0002.
ALTER TABLE ping_events ADD COLUMN IF NOT EXISTS x_num Map(String, Float64) AFTER cg_ping_summary_refresh;
ALTER TABLE ping_events ADD COLUMN IF NOT EXISTS x_str Map(String, String) AFTER x_num;
