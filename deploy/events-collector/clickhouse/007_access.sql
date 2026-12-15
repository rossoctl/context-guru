-- Access (events.md §9.1):
--   1. Each researcher: one read-only account.
--   2. Only the Collector's own account writes.
--   3. Per-researcher settings profile: max_execution_time, max_memory_usage, hourly query quota.
--   4. The hash key (§5) is never stored in the DB, never given to a researcher account.
--
-- Point 4, confirmed by construction: no table or view in 001-006 has a `hash_key` column -- only
-- `hash_key_id` (§6.1, the KEY'S OWN ID, not the key itself) exists anywhere, and `hash_key_id` is
-- not surfaced by any curated view (006). Only the 4 typed tables and otel_logs carry it, and
-- `events_researcher` below is granted no SELECT on any of those -- only on the curated views.
--
-- Account CREATION is an install.sh/operator runtime step (one `CREATE USER` per researcher,
-- `install.sh account add <name>`), not static DDL: a name isn't known at DDL-apply time, and a
-- user's password/hash must never sit in a file this DDL script's history. This file only
-- defines the SHARED role and profile every such account is granted.

CREATE SETTINGS PROFILE IF NOT EXISTS events_researcher_profile SETTINGS
    max_execution_time = 60,
    max_memory_usage = 4000000000,          -- 4 GiB per query
    max_result_rows = 1000000,
    readonly = 1                             -- belt-and-braces: no DDL/DML even if a GRANT is wrong
    TO NONE;

-- One query quota, shared by every researcher account under this profile: 200 queries/hour,
-- no row/result-size tracking beyond the profile's own max_result_rows above.
CREATE QUOTA IF NOT EXISTS events_researcher_quota
    FOR INTERVAL 1 HOUR MAX queries = 200
    TO NONE;

CREATE ROLE IF NOT EXISTS events_researcher;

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
--   ALTER QUOTA events_researcher_quota TO <name>;
-- Only the Collector's own write account (created by install.sh at first install, point 2 above)
-- gets INSERT on otel_logs; it is never granted events_researcher or any SELECT on the typed
-- tables -- a write-only identity, same split as the researcher accounts being read-only.
