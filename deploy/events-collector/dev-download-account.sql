-- DEV ONLY. Same idiom as dev-collector-account.sql: mounted as an EXTRA docker-entrypoint-initdb.d
-- script (not inside clickhouse/), a fixed published password so `docker compose up` works out of
-- the box. `compose.yaml` passes the same literal value to the download-event container as
-- EVENTS_DOWNLOAD_PASSWORD.
--
-- Production creates this same account at install time, with a real generated password
-- (install.sh's create_download_account, mirroring create_collector_account).
--
-- events_download is SELECT-only on otel_logs, nothing else -- NOT events_researcher (which
-- cannot read otel_logs at all, clickhouse/007_access.sql), and no researcher account is ever
-- granted this. download-event.py is the only thing besides the collector itself that may read
-- otel_logs' raw attributes; see README.md, "Dashboard and event download".
--
-- SETTINGS PROFILE events_download_profile caps execution time/memory/rows. The ALTER QUOTA
-- line attaches events_download_quota: that quota is `TO NONE` in 007_access.sql because
-- events_download doesn't exist yet when that DDL runs -- this file (and install.sh's
-- create_download_account, for production) attaches it afterwards instead.
CREATE USER IF NOT EXISTS events_download IDENTIFIED WITH sha256_password BY 'dev-only-not-a-secret-download-password'
    SETTINGS PROFILE events_download_profile;
GRANT SELECT ON default.otel_logs TO events_download;
ALTER QUOTA events_download_quota TO events_download;
