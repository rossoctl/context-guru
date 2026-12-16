-- DEV ONLY. Not applied in production: `install.sh`'s `render_ddl` only copies `clickhouse/*.sql`
-- into the deployed config, never this file. `compose.yaml` mounts it as an EXTRA
-- docker-entrypoint-initdb.d script, alongside (not inside) `clickhouse/`, so production's own DDL
-- directory stays exactly what 001-007 define -- a stray password-bearing file must never land
-- there.
--
-- Production creates this same account at install time, with a real generated password
-- (`install.sh`'s `create_collector_account`, see `clickhouse/007_access.sql`'s header comment).
-- This dev-only copy uses a fixed, published, not-a-secret password so `docker compose up` works
-- out of the box; `compose.yaml` passes the same literal value to the collector container as
-- `CLICKHOUSE_COLLECTOR_PASSWORD`.
CREATE USER IF NOT EXISTS events_collector IDENTIFIED WITH sha256_password BY 'dev-only-not-a-secret-clickhouse-password';
GRANT INSERT, SELECT ON default.otel_logs TO events_collector;
