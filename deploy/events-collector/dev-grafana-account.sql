-- DEV ONLY. Same idiom as dev-collector-account.sql: mounted as an EXTRA docker-entrypoint-initdb.d
-- script (not inside clickhouse/), a fixed published password so `docker compose up` works out of
-- the box. `compose.yaml` passes the same literal value to the grafana container as
-- EVENTS_GRAFANA_PASSWORD.
--
-- Production creates this same account automatically at install time, with a real generated
-- password (install.sh's create_grafana_account). The privileges are the SAME events_researcher
-- role every human researcher gets; only the settings profile differs (events_grafana_profile,
-- not events_researcher_profile -- see 007_access.sql's header comment for why). See README.md,
-- "Dashboard and event download".
CREATE USER IF NOT EXISTS grafana IDENTIFIED WITH sha256_password BY 'dev-only-not-a-secret-grafana-password'
    SETTINGS PROFILE events_grafana_profile;
GRANT events_researcher TO grafana;
