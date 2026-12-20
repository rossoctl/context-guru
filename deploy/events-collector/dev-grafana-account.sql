-- DEV ONLY. Same idiom as dev-collector-account.sql: mounted as an EXTRA docker-entrypoint-initdb.d
-- script (not inside clickhouse/), a fixed published password so `docker compose up` works out of
-- the box. `compose.yaml` passes the same literal value to the grafana container as
-- EVENTS_GRAFANA_PASSWORD.
--
-- Production creates this same account automatically at install time, with a real generated
-- password (install.sh's create_grafana_account). events_grafana carries the exact same SELECT
-- grants as events_researcher (every human researcher's role), but is a SEPARATE role with its
-- own quota: the dashboard's 30s refresh across 5 panels would otherwise exhaust the shared
-- events_researcher_quota in about 20 minutes and starve every researcher (clickhouse/007_access.sql).
-- See README.md, "Dashboard and event download".
CREATE USER IF NOT EXISTS grafana IDENTIFIED WITH sha256_password BY 'dev-only-not-a-secret-grafana-password'
    SETTINGS PROFILE events_grafana_profile;
GRANT events_grafana TO grafana;
