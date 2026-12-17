-- Access (events.md §9.1):
--   1. Each researcher: one read-only account.
--   2. Only the Collector's own account writes.
--   3. Per-researcher settings profile: max_execution_time, max_memory_usage, hourly query quota.
--   4. The hash key (§5) is never stored in the DB, never given to a researcher account.
--
-- Point 4, confirmed by construction: no table or view in 001-006 has a `hash_key` column -- only
-- `hash_key_id` (§6.1, the KEY'S OWN ID, not the key itself) exists anywhere, on the 4 typed
-- tables and otel_logs. `events_researcher` below is granted no SELECT on any of those -- only on
-- the curated views -- and the three curated views that otherwise select a whole typed-table row
-- (`requests`, `pings`, `signals`) explicitly list `* EXCEPT (hash_key_id)`, not `*`, so the id
-- never reaches a researcher through those either.
--
-- Account CREATION is an install.sh/operator runtime step (one `CREATE USER` per researcher,
-- `install.sh account add <name>`), not static DDL: a name isn't known at DDL-apply time, and a
-- user's password/hash must never sit in a file this DDL script's history. This file only
-- defines the SHARED role, profile and quota every such account is granted.
--
-- The role is created FIRST (not last, as an earlier version of this file had it): the quota
-- below is assigned `TO events_researcher` directly, which needs the role to already exist.
-- `install.sh account add <name>` only has to `GRANT events_researcher TO <name>` -- the quota
-- and the profile then apply automatically, with no separate `ALTER QUOTA ... TO <name>` step to
-- remember per account.
CREATE ROLE IF NOT EXISTS events_researcher;

CREATE SETTINGS PROFILE IF NOT EXISTS events_researcher_profile SETTINGS
    max_execution_time = 60,
    max_memory_usage = 4000000000,          -- 4 GiB per query
    max_result_rows = 1000000,
    readonly = 1                             -- belt-and-braces: no DDL/DML even if a GRANT is wrong
    TO NONE;

-- The dashboard's own profile. readonly = 2, not 1: confirmed live that the Grafana ClickHouse
-- plugin's health/connection check sends a per-query `max_execution_time` setting on every
-- query, and ClickHouse's readonly = 1 refuses ANY settings change in a query, even one that
-- matches the profile's own value -- every query from the plugin failed with "Cannot modify
-- 'max_execution_time' setting in readonly mode" until this was added. readonly = 2 still
-- refuses every DDL/DML statement (the actual belt-and-braces goal above); it only additionally
-- allows a query to set its OWN session settings. A separate profile, not a change to
-- events_researcher_profile: a human researcher's own tool (clickhouse-client, DataGrip) has not
-- been seen needing this, and there is no reason to loosen everyone's profile for one tool's
-- behaviour.
CREATE SETTINGS PROFILE IF NOT EXISTS events_grafana_profile SETTINGS
    max_execution_time = 60,
    max_memory_usage = 4000000000,
    max_result_rows = 1000000,
    readonly = 2
    TO NONE;

-- One query quota, shared by every researcher account via the role: 200 queries/hour, no
-- row/result-size tracking beyond the profile's own max_result_rows above. Assigned `TO
-- events_researcher`, not `TO NONE`: a quota only enforces against the users/roles in its own
-- `TO` list, and is NOT inherited through a SETTINGS PROFILE -- a quota left `TO NONE` applies to
-- nobody no matter which profile a user carries.
CREATE QUOTA IF NOT EXISTS events_researcher_quota
    FOR INTERVAL 1 HOUR MAX queries = 200
    TO events_researcher;

-- SELECT on curated views ONLY. Explicitly never otel_logs, never the 4 typed tables: a
-- researcher who needs a column not in a curated view gets it added there (006), not direct
-- table access.
GRANT SELECT ON default.requests TO events_researcher;
GRANT SELECT ON default.request_shape TO events_researcher;
GRANT SELECT ON default.cg_requests TO events_researcher;
GRANT SELECT ON default.ops TO events_researcher;
GRANT SELECT ON default.failed_checks TO events_researcher;
GRANT SELECT ON default.cache_effects TO events_researcher;
GRANT SELECT ON default.components TO events_researcher;
GRANT SELECT ON default.plugin_calls TO events_researcher;
GRANT SELECT ON default.tool_decls TO events_researcher;
GRANT SELECT ON default.pings TO events_researcher;
GRANT SELECT ON default.ping_windows TO events_researcher;
GRANT SELECT ON default.threads TO events_researcher;
GRANT SELECT ON default.signals TO events_researcher;
GRANT SELECT ON default.gaps TO events_researcher;
GRANT SELECT ON default.savings TO events_researcher;

-- `install.sh account add <name>` runs (as an operator step, not here):
--   CREATE USER <name> IDENTIFIED WITH sha256_password BY '<random>' SETTINGS PROFILE events_researcher_profile;
--   GRANT events_researcher TO <name>;
-- (no separate ALTER QUOTA step: the quota above is already attached to the role.)
--
-- Only the Collector's own write account gets INSERT on otel_logs; it is never granted
-- events_researcher or any SELECT on the typed tables -- a write-only identity, same split as the
-- researcher accounts being read-only. Unlike a researcher account, the collector's account is
-- NOT created by a runtime `install.sh account add` step and is NOT created by this file either:
-- a real password cannot sit in a file this DDL script's git history carries. `install.sh`'s
-- `create_collector_account` function generates the password once (persisted at
-- $ETC/clickhouse-collector-credentials, 0600, read back on every later install so a reinstall
-- never resets it) and runs the statement below directly, with the real password substituted in
-- at run time -- never written to this tracked file. `IF NOT EXISTS` makes a reinstall idempotent:
--   CREATE USER IF NOT EXISTS events_collector IDENTIFIED WITH sha256_password BY '<random, persisted>';
--   GRANT INSERT ON default.otel_logs TO events_collector;
--   GRANT SELECT ON default.otel_logs TO events_collector;
-- The SELECT grant is required too, not just INSERT: each of the 4 materialized views (002-005)
-- pushes its new rows by running its own SELECT against the just-inserted block, as the inserting
-- user -- confirmed live, the collector's INSERT fails outright without it. `events_collector`
-- still has no SELECT anywhere else (not the typed tables, not the curated views) and no INSERT
-- anywhere else either.
