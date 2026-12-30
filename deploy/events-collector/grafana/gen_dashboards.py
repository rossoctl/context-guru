#!/usr/bin/env python3
"""Generate the events-collector Grafana dashboards. Run it, and commit the JSON it writes.

Why a generator, same reasoning as deploy/central/grafana/gen_dashboards.py: a Grafana dashboard
is a long JSON file in which a wrong query looks exactly like a right one. Here every panel is one
short function call with its SQL as one readable string, so a review can read every query.

    python3 grafana/gen_dashboards.py            # writes grafana/dashboards/*.json (see DASHBOARDS)
    python3 grafana/gen_dashboards.py --check    # exit 1 if any committed JSON is out of date
    python3 grafana/gen_dashboards.py --emit-sql # NUL-separated, every panel/variable's rawSql,
                                                  # Grafana macros replaced with literal ClickHouse
                                                  # SQL (context-guru#1854 item 6): for a CI step
                                                  # to pipe each query at a live ClickHouse and
                                                  # fail on the first one that errors, catching a
                                                  # SQL mistake like ILLEGAL_AGGREGATION or
                                                  # UNKNOWN_IDENTIFIER before it reaches a dashboard.
    python3 grafana/gen_dashboards.py --emit-variable-sql
                                                  # NUL-separated, only each templating VARIABLE's
                                                  # own rawSql (producer_id, download_url) --
                                                  # context-guru#1887: ci-dashboard-sql-test.sh
                                                  # runs these, specifically, as the read-only
                                                  # `events_grafana` account, not the superuser, to
                                                  # prove the dashboard's own account can run them
                                                  # (getMacro() under readonly=2 included).

Every panel queries one of the curated views (clickhouse/006_curated_views.sql) -- the same views
a researcher's own account is granted SELECT on (clickhouse/007_access.sql). The dashboards' own
ClickHouse account carries no more access than that: see README.md, "Dashboard and event
download" for why the dashboard account and the download-event account are two separate,
narrowly-scoped credentials.
"""
from __future__ import annotations

import json
import os
import sys

# Pinned in grafana/provisioning/datasources/events.yml; a dashboard panel names the datasource by
# this uid, so changing one without the other loses every panel's data source.
DS = {"type": "grafana-clickhouse-datasource", "uid": "events-clickhouse"}

# The time-range macro the ClickHouse plugin expands against the panel's own time picker.
TIME_FILTER = "$__timeFilter(at)"

# Same AND clause in every panel query, so a request that doesn't match the chosen machine(s)
# never reaches a panel. ${producer_id:singlequote} expands to a comma-separated, single-quoted
# list -- every listed value when "All" is selected, since ClickHouse (unlike the central stack's
# Prometheus) has no `.*`-regex equivalent for a query-type variable's "All".
PRODUCER_FILTER = "producer_id IN (${producer_id:singlequote})"

# "locale" (Grafana's Intl.NumberFormat-backed unit), not "short": "short" abbreviates a count to
# "7.4 K", which hides the exact figure a researcher reading a stat tile or a bar wants; "locale"
# keeps every digit and groups them ("7,383"). A caller passes unit="currencyUSD" for money, which
# already groups digits on its own.
NUMBER_UNIT = "locale"


def target(ref_id: str, sql: str, fmt: int) -> dict:
    """fmt: 0 = time series (two leading columns time, value), 1 = table."""
    return {"refId": ref_id, "datasource": DS, "rawSql": sql, "format": fmt}


def panel(pid: int, title: str, kind: str, x: int, y: int, w: int, h: int, targets: list,
          desc: str = "", extra: dict | None = None) -> dict:
    d = {
        "id": pid, "type": kind, "title": title, "description": desc, "datasource": DS,
        "gridPos": {"x": x, "y": y, "w": w, "h": h},
        "targets": targets,
        "fieldConfig": {"defaults": {}, "overrides": []},
        "options": {},
    }
    if extra:
        for k, v in extra.items():
            if isinstance(v, dict) and isinstance(d.get(k), dict):
                d[k].update(v)
            else:
                d[k] = v
    return d


def timeseries(pid: int, title: str, sql: str, x: int, y: int, w: int = 24, h: int = 8, desc: str = "",
                unit: str = NUMBER_UNIT) -> dict:
    return panel(pid, title, "timeseries", x, y, w, h, [target("A", sql, 0)], desc,
                 extra={"fieldConfig": {"defaults": {"unit": unit}},
                        "options": {"legend": {"displayMode": "table", "placement": "bottom"}}})


def piechart(pid: int, title: str, sql: str, x: int, y: int, w: int = 8, h: int = 8, desc: str = "") -> dict:
    return panel(pid, title, "piechart", x, y, w, h, [target("A", sql, 1)], desc)


def bargauge(pid: int, title: str, sql: str, x: int, y: int, w: int = 8, h: int = 8, desc: str = "",
             unit: str = NUMBER_UNIT) -> dict:
    return panel(pid, title, "bargauge", x, y, w, h, [target("A", sql, 1)], desc,
                 extra={"fieldConfig": {"defaults": {"unit": unit}},
                        "options": {"orientation": "horizontal", "displayMode": "basic",
                                     "showUnfilled": True, "reduceOptions": {"calcs": ["lastNotNull"]}}})


def stat(pid: int, title: str, sql: str, x: int, y: int, w: int = 8, h: int = 8, unit: str = NUMBER_UNIT,
         desc: str = "") -> dict:
    return panel(pid, title, "stat", x, y, w, h, [target("A", sql, 1)], desc,
                 extra={"fieldConfig": {"defaults": {"unit": unit, "noValue": "no data"}}})


def download_link() -> dict:
    """A data link on the `event_id` column: GET /events/download?id=<event_id>, proxied by
    download-event.py (never a direct link to ClickHouse -- see README.md). ${__value.raw} is the
    clicked cell's own value, so the link always names the row it was opened from.

    ${download_url} (download_url_var(), below) is the hidden variable's own resolved value --
    each host's own ClickHouse server macro `events_download_url` (context-guru#1887), read with
    `getMacro()`. This makes the link host-neutral: this committed dashboard JSON is now the SAME
    file for context-guru's VM install (install.sh writes the macro with its real
    EVENTS_DOWNLOAD_PORT) and Cortex's cluster deployment (its own macro XML, the cluster's own
    Route URL) -- neither hardcodes a port or a host here. The link must still be an ABSOLUTE url
    (what the macro's own value already is): a root-relative link resolves against the dashboard's
    own origin (Grafana's), a different port/host than download-event.py's, and 404s there --
    confirmed live, this was the shape of the bug in an earlier version of this dashboard."""
    return {
        "matcher": {"id": "byName", "options": "event_id"},
        "properties": [{"id": "links", "value": [{
            "title": "Download this event (otel_logs, 7-day TTL)",
            "url": "${download_url}/events/download?id=${__value.raw}",
            "targetBlank": True,
        }]}],
    }


def table(pid: int, title: str, sql: str, x: int, y: int, w: int = 24, h: int = 10, desc: str = "",
          overrides: list | None = None) -> dict:
    return panel(pid, title, "table", x, y, w, h, [target("A", sql, 1)], desc,
                 extra={"fieldConfig": {"overrides": overrides or []},
                        "options": {"showHeader": True}})


def number_columns(*names: str, unit: str = NUMBER_UNIT) -> list:
    """One override per named table column, so a count column shows grouped digits ("7,383") the
    same way a stat tile or a bar chart does. A table has no single `fieldConfig.defaults.unit`
    the way a stat panel does -- ClickHouse gives each column its own field, so each needs its own
    matcher."""
    return [{"matcher": {"id": "byName", "options": name}, "properties": [{"id": "unit", "value": unit}]}
            for name in names]


def barchart(pid: int, title: str, sql: str, x: int, y: int, w: int = 24, h: int = 8, desc: str = "",
             unit: str = NUMBER_UNIT) -> dict:
    """One bar per time bucket, split into one series per non-time/non-value column (here,
    producer_id) -- the ClickHouse datasource's "time series" response format turns any extra
    string column alongside `time`/a numeric value into a series label, the same long-to-wide
    pivot Prometheus does per label set."""
    return panel(pid, title, "barchart", x, y, w, h, [target("A", sql, 0)], desc,
                 extra={"fieldConfig": {"defaults": {"unit": unit}},
                        "options": {"legend": {"displayMode": "table", "placement": "bottom"},
                                    "xField": "time"}})


def xychart(pid: int, title: str, sql: str, x: int, y: int, w: int = 24, h: int = 12, desc: str = "",
            x_field: str = "x", y_field: str = "y",
            size_field: str | None = None, y_unit: str = NUMBER_UNIT, x_unit: str = NUMBER_UNIT,
            x_min: float | None = None, x_max: float | None = None,
            y_min: float | None = None, y_max: float | None = None) -> dict:
    """A scatter plot, one point per row the query returns (here, one point per machine): manual
    series mapping, since auto/table mode plots every other numeric column as its own y-series
    rather than the one x/y pair this needs.

    This deliberately writes Grafana 11.6.0's *pre-11.1* `xychart` schema (`panelcfgold.gen.ts`
    in the deployed image: top-level `seriesMapping`/`series[]` with bare `x`/`y` field-name
    strings and a `pointSize: {field, min, max}` object), not the "new" schema
    (`panelcfg.gen.ts`: `options.mapping`/`series[].x` as `{matcher: {id, options}}`). Two
    earlier versions of this helper wrote the new schema directly -- one guessed the wrong
    field names and hung forever on "Loading plugin panel..." with no error; the next matched
    `panelcfg.gen.ts` exactly (confirmed against that file) but every panel still rendered "Err"
    in both edit and view mode, with `options.series[].x.matcher.options` double-wrapped in an
    extra `{matcher: {...}}` layer in Inspect > Panel JSON even right after writing clean JSON
    straight to the ConfigMap/DB/on-disk file -- i.e. something in Grafana's own load path
    corrupts the new schema's matcher objects, not anything this generator wrote. The old schema
    sidesteps that: `migrations.ts`'s `xyChartMigrationHandler` runs `migrateOptions()` (pure
    TS, builds the correct nested-matcher `XYSeriesConfig[]` directly) whenever a panel's
    *stored* `pluginVersion` is `''` or < 11.1 -- so this helper never sets `pluginVersion`,
    deliberately leaving it unset so migration always re-runs on load instead of trusting
    whatever's already in `options`. No per-point text label is written (`XYChartTooltip.tsx`
    only ever reads `x`/`y`/`size`/`color` field values, never an arbitrary extra column), so a
    reader finds which point is which machine by hovering (x/y show in the tooltip) or by
    cross-referencing the table below it, sorted the same way.

    `x_min`/`x_max`/`y_min`/`y_max` pin an axis's domain instead of leaving it to
    auto-range. When every row has the same value on an axis (for example, a share that is
    0% for every machine in today's traffic), Grafana's auto-range picks a fallback domain
    that a `percentunit`-formatted axis then displays multiplied by 100 again (a fallback
    "100" reads as "10000%") -- pin the real domain (0 to 1 for a share) to avoid that."""
    series: dict = {"x": x_field, "y": y_field, "show": "points"}
    if size_field:
        series["pointSize"] = {"field": size_field, "min": 5, "max": 40}
    else:
        series["pointSize"] = {"fixed": 8}

    def axis_props(unit: str, lo: float | None, hi: float | None) -> list:
        props = [{"id": "unit", "value": unit}]
        if lo is not None:
            props.append({"id": "min", "value": lo})
        if hi is not None:
            props.append({"id": "max", "value": hi})
        return props

    return panel(pid, title, "xychart", x, y, w, h, [target("A", sql, 1)], desc, extra={
        "fieldConfig": {"defaults": {"custom": {}, "unit": NUMBER_UNIT},
                         "overrides": [
                             {"matcher": {"id": "byName", "options": x_field},
                              "properties": axis_props(x_unit, x_min, x_max)},
                             {"matcher": {"id": "byName", "options": y_field},
                              "properties": axis_props(y_unit, y_min, y_max)},
                         ]},
        "options": {
            "seriesMapping": "manual",
            "series": [series],
            "tooltip": {"mode": "single"},
            "legend": {"showLegend": False},
        },
    })


def category_barchart(pid: int, title: str, sql: str, x: int, y: int, w: int = 24, h: int = 10,
                       desc: str = "", x_field: str = "x", y_field: str = "y",
                       split_field: str = "producer_id", unit: str = NUMBER_UNIT,
                       stacking: str = "none") -> dict:
    """One bar group per `x_field` value (here, one per component), split into one bar per
    `split_field` value (here, one per machine) -- unlike `barchart()`, `x_field` is a plain
    category, not a time bucket, so the ClickHouse "time series" long-to-wide pivot does not
    apply. The `partitionByValues` core transformation does the same long-to-wide pivot Grafana's
    own UI "Partition by values" does: one output field per distinct `split_field` value, each
    named after it. `stacking`: "none" for a grouped bar (compare machines side by side) or
    "normal" for a stacked bar (compare each machine's share of the total)."""
    return panel(pid, title, "barchart", x, y, w, h, [target("A", sql, 1)], desc, extra={
        "fieldConfig": {"defaults": {"unit": unit}},
        "transformations": [{
            "id": "partitionByValues",
            "options": {"fields": [split_field], "keepFields": False,
                        "naming": {"asLabels": True}},
        }],
        "options": {
            "legend": {"displayMode": "table", "placement": "bottom"},
            "xField": x_field,
            "stacking": stacking,
        },
    })


def producer_id_var() -> dict:
    """Filters every panel to the chosen machine(s). producer_id (events.md Sec6.1) is the random
    id of one install, kept on disk by the host -- not derived from the host name. "All" expands to
    every value this query returns, since ClickHouse's variable editor has no `.*`-regex escape
    hatch the way the central stack's Prometheus `$machine` variable does -- which also means the
    values query must actually have run at least once, unlike Prometheus's literal `.*`. `refresh:
    1` ("on dashboard load"), not `2` ("on time range change"): with `2`, a dashboard opened
    without ever changing its time range leaves "All" with no resolved values to expand into,
    which ${producer_id:singlequote} then renders as an empty `IN ()` -- every panel matches no
    rows, with no error, confirmed live against the deployed dashboard."""
    return {
        "name": "producer_id", "label": "Machine (producer_id)", "type": "query", "datasource": DS,
        # `rawSql`/`format`, not a bare `query` string: this is the SAME shape a panel's own
        # target() uses (format 1 = table) -- the ClickHouse plugin's variable editor never
        # recognized a plain `{"query": ...}` object as SQL, so the values query was silently
        # never issued at all (confirmed live: zero matching rows in ClickHouse's own
        # system.query_log, even after a dashboard reload).
        "query": {"rawSql": "SELECT DISTINCT producer_id FROM requests ORDER BY producer_id", "format": 1},
        "refresh": 1, "sort": 1, "includeAll": True, "multi": True,
        "current": {"selected": True, "text": "All", "value": "$__all"},
    }


def download_url_var() -> dict:
    """Hidden variable (never shown on the dashboard, `hide: 2`): each host's own ClickHouse
    server macro `events_download_url` (context-guru#1887), set in that host's own `config.d` XML
    -- context-guru: install.sh renders clickhouse-config/download-url.xml with the real
    EVENTS_DOWNLOAD_PORT; Cortex: its own macro XML, merged into events-clickhouse-config with
    `behavior: merge` (CX-2). Read with `getMacro()`, confirmed to run under the dashboard's own
    read-only `events_grafana` account (`readonly = 2`, clickhouse/007_access.sql) --
    ci-dashboard-sql-test.sh runs this exact query as that account, not as the superuser, to keep
    that proof live. `download_link()` (above) expands `${download_url}` against whatever this
    variable resolves to."""
    return {
        "name": "download_url", "label": "Download URL", "type": "query", "datasource": DS,
        "query": {"rawSql": "SELECT getMacro('events_download_url')", "format": 1},
        "hide": 2, "refresh": 1, "sort": 0, "includeAll": False, "multi": False,
    }


def events_overview() -> dict:
    panels = [
        timeseries(
            1, "Requests over time",
            "SELECT toStartOfMinute(at) AS time, count() AS requests "
            f"FROM requests WHERE {TIME_FILTER} AND {PRODUCER_FILTER} GROUP BY time ORDER BY time",
            0, 0,
            desc="One point per minute, over the dashboard's own time range.",
        ),
        piechart(
            2, "Requests by cache phase",
            f"SELECT cache_phase, count() AS requests FROM requests WHERE {TIME_FILTER} "
            f"AND {PRODUCER_FILTER} GROUP BY cache_phase",
            0, 8,
            desc="cache.phase (events.md Sec6.8): hot, cold or unknown.",
        ),
        bargauge(
            3, "Requests by trigger kind",
            f"SELECT trigger_kind, count() AS requests FROM requests WHERE {TIME_FILTER} "
            f"AND {PRODUCER_FILTER} GROUP BY trigger_kind ORDER BY requests DESC",
            8, 8,
            desc="trigger.kind (events.md Sec6.5.1): what made the client send this request.",
        ),
        stat(
            4, "Net tokens saved (cg, unique)",
            f"SELECT sum(cg_saved_unique) AS tokens_saved FROM requests WHERE {TIME_FILTER} "
            f"AND {PRODUCER_FILTER}",
            16, 8,
            desc="cg.saved_unique summed over the range: tokens context-guru removed, deduplicated "
                 "across overlapping operations.",
        ),
        table(
            5, "Recent requests",
            "SELECT at, event_id, producer_kind, model_sent, cache_phase, trigger_kind, "
            f"cg_saved_unique, cost_amount FROM requests WHERE {TIME_FILTER} AND {PRODUCER_FILTER} "
            "ORDER BY at DESC LIMIT 100",
            0, 16,
            desc="Click a row's event_id to download that event's full raw attributes (while it is "
                 "still inside otel_logs' 7-day TTL).",
            overrides=[download_link(), *number_columns("cg_saved_unique")],
        ),
        table(
            6, "Recent pings",
            "SELECT at, event_id, producer_kind, cg_ping_outcome, cg_ping_kind, cg_ping_cost, "
            f"idle_ms, opening_model_sent FROM pings WHERE {TIME_FILTER} AND {PRODUCER_FILTER} "
            "ORDER BY at DESC LIMIT 100",
            0, 26,
            desc="One row per keep-alive ping (events.md Sec6.1), from the pings curated view. "
                 "idle_ms: time since the previous ping or the window-opening request.",
            overrides=[download_link()],
        ),
        table(
            7, "Recent signals",
            "SELECT at, event_id, producer_kind, signal_event, signal_kind, signal_effect, "
            f"next_request_event_id FROM signals WHERE {TIME_FILTER} AND {PRODUCER_FILTER} "
            "ORDER BY at DESC LIMIT 100",
            0, 36,
            desc="One row per client signal (events.md Sec6.13), from the signals curated view, "
                 "joined to the session's next request if any.",
            overrides=[download_link()],
        ),
        table(
            8, "Recent producer stats",
            "SELECT at, event_id, producer_kind, producer_run_id, stats_emitted, stats_refused, "
            "stats_export_errors, stats_uptime_s, stats_extra_dropped "
            f"FROM stats WHERE {TIME_FILTER} AND {PRODUCER_FILTER} ORDER BY at DESC LIMIT 100",
            0, 46,
            desc="One row per producer.stats record (events.md Sec6.11), from the stats curated "
                 "view: a producer's own counters since its run_id started, every 60s and at "
                 "shutdown. stats_refused/stats_export_errors above 0 means lost events.",
            overrides=[download_link()],
        ),
        table(
            9, "Recent host calls",
            "SELECT at, event_id, producer_kind, source, reason, purpose, outcome, model, cost, "
            f"currency FROM calls WHERE {TIME_FILTER} AND {PRODUCER_FILTER} "
            "ORDER BY at DESC LIMIT 100",
            0, 56,
            desc="One row per model call that the host made itself (events.md Sec6.15), from the "
                 "calls curated view: each call once. source: call (an accountant.call event), op "
                 "(a spend entry of the request event_id, from a host with no call event) or ping "
                 "(a legacy accountant.ping).",
            overrides=[download_link()],
        ),
    ]
    return {
        "uid": "events-collector-overview",
        "title": "Events collector — overview",
        "description": "Structural events (accountant#85/#150 Phase 4): request volume, cache "
                        "behaviour and token savings, from the requests curated view.",
        "tags": ["events-collector", "accountant"],
        "schemaVersion": 39,
        "version": 1,
        "editable": False,
        "refresh": "30s",
        "time": {"from": "now-24h", "to": "now"},
        "timezone": "browser",
        "links": [spec_link()],
        "templating": {"list": [producer_id_var(), download_url_var()]},
        "panels": panels,
    }


# Shared sub-expressions, so the per-day panels and the per-machine aggregates below count
# "a message" and "a token" the same way every time they appear.
MESSAGES_EXPR = "messages_in_count + messages_out_count"
TOKENS_EXPR = ("tokens_input + tokens_output + tokens_cache_read + "
               "tokens_cache_write_5m + tokens_cache_write_1h")

# One row per (machine, session): request count, total cost, total messages and wall-clock span.
# A session has no explicit end event (events.md has no "session closed" record) -- its span is
# approximated as the time between the session's first and last request, same as the `threads`
# curated view does for a thread.
SESSION_AGG_CTE = (
    "WITH session_agg AS ("
    "SELECT producer_id, session_hash, "
    "count() AS requests, "
    "sum(cost_amount) AS session_cost, "
    f"sum({MESSAGES_EXPR}) AS session_messages, "
    f"sum({TOKENS_EXPR}) AS session_tokens, "
    "dateDiff('second', min(at), max(at)) AS session_duration_s "
    "FROM requests "
    f"WHERE {TIME_FILTER} AND {PRODUCER_FILTER} "
    "GROUP BY producer_id, session_hash) "
)

# Per machine, over the dashboard's own time range: how many sessions, and on average how
# expensive/long/chatty each one was. Feeds both the summary table and the scatter plot below --
# a session that is expensive because it is long will show high avg_messages_per_session and high
# avg_session_duration_s alongside its high avg_cost_per_session; one that is expensive per
# message (e.g. a single huge tool call) will not.
MACHINE_SESSION_STATS_SQL = (
    SESSION_AGG_CTE +
    "SELECT producer_id, "
    "count() AS sessions, "
    "sum(session_cost) AS total_cost, "
    "avg(session_cost) AS avg_cost_per_session, "
    "avg(session_messages) AS avg_messages_per_session, "
    "avg(session_tokens) AS avg_tokens_per_session, "
    "avg(session_duration_s) AS avg_session_duration_s "
    "FROM session_agg GROUP BY producer_id ORDER BY sessions DESC"
)


def sessions() -> dict:
    panels = [
        stat(1, "Sessions", f"SELECT uniqExact(session_hash) AS sessions FROM requests "
                            f"WHERE {TIME_FILTER} AND {PRODUCER_FILTER}", 0, 0, w=6, h=6,
             desc="Distinct session_hash across every selected machine. If one session_hash "
                  "sent requests under two machines (a user who moved laptops mid-session), "
                  "this tile counts it once; the per-machine summary table below counts it "
                  "once per machine, so the two totals can disagree."),
        stat(2, "Messages", f"SELECT sum({MESSAGES_EXPR}) AS messages FROM requests "
                            f"WHERE {TIME_FILTER} AND {PRODUCER_FILTER}", 6, 0, w=6, h=6),
        stat(3, "Tokens", f"SELECT sum({TOKENS_EXPR}) AS tokens FROM requests "
                          f"WHERE {TIME_FILTER} AND {PRODUCER_FILTER}", 12, 0, w=6, h=6),
        stat(4, "Spend", f"SELECT sum(cost_amount) AS dollars FROM requests "
                         f"WHERE {TIME_FILTER} AND {PRODUCER_FILTER}", 18, 0, w=6, h=6,
             unit="currencyUSD"),
        barchart(5, "Sessions per day, by machine",
                 "SELECT toDate(at) AS time, producer_id, uniqExact(session_hash) AS sessions "
                 f"FROM requests WHERE {TIME_FILTER} AND {PRODUCER_FILTER} "
                 "GROUP BY time, producer_id ORDER BY time",
                 0, 6, w=12, h=8),
        barchart(6, "Messages per day, by machine",
                 f"SELECT toDate(at) AS time, producer_id, sum({MESSAGES_EXPR}) AS messages "
                 f"FROM requests WHERE {TIME_FILTER} AND {PRODUCER_FILTER} "
                 "GROUP BY time, producer_id ORDER BY time",
                 12, 6, w=12, h=8),
        barchart(7, "Tokens per day, by machine",
                 f"SELECT toDate(at) AS time, producer_id, sum({TOKENS_EXPR}) AS tokens "
                 f"FROM requests WHERE {TIME_FILTER} AND {PRODUCER_FILTER} "
                 "GROUP BY time, producer_id ORDER BY time",
                 0, 14, w=12, h=8),
        barchart(8, "Spend per day, by machine",
                 "SELECT toDate(at) AS time, producer_id, sum(cost_amount) AS dollars "
                 f"FROM requests WHERE {TIME_FILTER} AND {PRODUCER_FILTER} "
                 "GROUP BY time, producer_id ORDER BY time",
                 12, 14, w=12, h=8, unit="currencyUSD"),
        xychart(
            9, "Session cost vs. session count, by machine", MACHINE_SESSION_STATS_SQL,
            0, 22, w=24, h=12,
            x_field="sessions", y_field="avg_cost_per_session",
            size_field="avg_session_duration_s", y_unit="currencyUSD",
            desc="One point per machine, over the dashboard's own time range: x is how many "
                 "sessions it ran, y is the average cost of one of them, point size is the "
                 "average session's wall-clock length. A point low-right (many sessions, cheap "
                 "each) runs many short sessions; a point high-left (few sessions, expensive "
                 "each, large point) runs few long, expensive ones. Hover a point for its exact "
                 "x/y, or match it to a row in the table below (sorted by sessions, same as this "
                 "plot's x axis) to see which machine it is.",
        ),
        table(
            10, "Per-machine session summary", MACHINE_SESSION_STATS_SQL,
            0, 34, w=24, h=10,
            desc="sessions: distinct session_hash values this machine sent requests for. "
                 "avg_*_per_session: that total divided by sessions, so a machine with fewer, "
                 "pricier sessions and one with more, cheaper sessions can show the same "
                 "total_cost but different avg_cost_per_session.",
            overrides=[
                *number_columns("sessions", "avg_messages_per_session", "avg_tokens_per_session",
                                 "avg_session_duration_s"),
                *number_columns("total_cost", "avg_cost_per_session", unit="currencyUSD"),
            ],
        ),
    ]
    return {
        "uid": "events-collector-sessions",
        "title": "Events collector — sessions",
        "description": "Sessions, messages, tokens and spend per machine (accountant#85/#150), "
                        "from the requests curated view. A session has no end event; its span is "
                        "approximated from its first and last request, as the threads curated "
                        "view does for a thread.",
        "tags": ["events-collector", "accountant"],
        "schemaVersion": 39,
        "version": 1,
        "editable": False,
        "refresh": "1m",
        "time": {"from": "now-30d", "to": "now"},
        "timezone": "browser",
        "links": [spec_link()],
        "templating": {"list": [producer_id_var()]},
        "panels": panels,
    }


# machine_traffic_mix (clickhouse/006_curated_views.sql) is pre-aggregated per producer_id/day, a
# `Date` column, not a `DateTime` -- $__timeFilter(at) does not apply to it (it compares against a
# DateTime literal). $__fromTime/$__toTime expand to DateTime literals on their own, so casting
# them to Date is the correct way to range-filter a per-day view, instead.
DAY_FILTER = "day >= toDate($__fromTime) AND day <= toDate($__toTime)"

MACHINE_TRAFFIC_SQL = (
    # A CTE, not one flat GROUP BY: ClickHouse resolves a bare column name in a second
    # aggregate as the first aggregate's own output alias when both share a name (here,
    # "requests"), so `sum(tokens_saved_gross) / sum(requests)` in the same SELECT as
    # `sum(requests) AS requests` nests sum() inside sum() and fails ILLEGAL_AGGREGATION.
    # Aggregating in the CTE and dividing in the outer SELECT keeps the two steps apart.
    "WITH agg AS ("
    "SELECT producer_id, "
    "sum(requests) AS requests, "
    "avg(avg_pipeline_share) AS avg_pipeline_share, "
    "avg(tool_loop_share) AS tool_loop_share, "
    "avg(cache_hot_share) AS cache_hot_share, "
    "avg(unreliable_rate) AS unreliable_rate, "
    "avg(fallback_rate) AS fallback_rate, "
    "avg(avg_tool_bytes) AS avg_tool_bytes, "
    "avg(avg_msg_bytes) AS avg_msg_bytes, "
    "avg(avg_msg_tokens) AS avg_msg_tokens, "
    "sum(tokens_saved_gross) AS tokens_saved_gross "
    "FROM machine_traffic_mix "
    f"WHERE {DAY_FILTER} AND {PRODUCER_FILTER} "
    "GROUP BY producer_id) "
    "SELECT producer_id, requests, avg_pipeline_share, tool_loop_share, cache_hot_share, "
    "unreliable_rate, fallback_rate, avg_tool_bytes, avg_msg_bytes, avg_msg_tokens, "
    "tokens_saved_gross / requests AS tokens_saved_per_request "
    "FROM agg ORDER BY requests DESC"
)

# component_mix (006_curated_views.sql) is one row per producer_id/day/component/action. The CTE
# collapses day and folds "acted" vs. "skipped" into one row per producer_id/component, since
# that's the breakdown that showed which component explains a savings-rate difference, not the
# daily trend.
_COMPONENT_AGG_CTE = (
    "WITH agg AS ("
    "SELECT component, producer_id, "
    "sum(n) AS seen, "
    "sumIf(n, action = 'acted') AS acted, "
    "sum(saved_gross) AS saved_gross, "
    "sum(saved_unique) AS saved_unique "
    "FROM component_mix "
    f"WHERE {DAY_FILTER} AND {PRODUCER_FILTER} "
    "GROUP BY component, producer_id) "
)

COMPONENT_SAVED_SQL = (
    _COMPONENT_AGG_CTE +
    "SELECT component, producer_id, saved_gross FROM agg ORDER BY saved_gross DESC"
)

COMPONENT_ACT_RATE_SQL = (
    _COMPONENT_AGG_CTE +
    "SELECT component, producer_id, acted / seen AS act_rate FROM agg ORDER BY act_rate DESC"
)

COMPONENT_MIX_TABLE_SQL = (
    _COMPONENT_AGG_CTE +
    "SELECT component, producer_id, seen, acted, acted / seen AS act_rate, saved_gross, "
    "saved_unique FROM agg ORDER BY producer_id, saved_gross DESC"
)


def traffic_mix() -> dict:
    panels = [
        xychart(
            1, "Tokens saved per request vs. tool-loop traffic share, by machine", MACHINE_TRAFFIC_SQL,
            0, 0, w=12, h=12,
            x_field="tool_loop_share", y_field="tokens_saved_per_request",
            size_field="requests", x_unit="percentunit", y_unit=NUMBER_UNIT,
            x_min=0, x_max=1,
            desc="x: share of this machine's requests whose trigger.kind is tool_result or mixed "
                 "-- traffic shape that gives the engine removable tool-result bytes to sweep or "
                 "defer. Reads as 0 on Cortex-sourced traffic until context-guru#1833 lands (Cortex "
                 "does not yet fill trigger.kind beyond 'other'); the x-axis stays inert until "
                 "then. y: component-level engine tokens saved per request "
                 "(cg_components[].saved_gross, events.md Sec6.9.2 -- not bytes), not "
                 "avg_pipeline_share -- that reads 0 for Cortex-sourced traffic by design, since "
                 "booked_preset is a context-guru-proxy-only extra (context-guru#1833). Point "
                 "size: request volume. Hover a point for its exact x/y, or match it to the table "
                 "below (sorted by requests) to see which machine it is.",
        ),
        xychart(
            2, "Tokens saved per request vs. cache-hot traffic share, by machine", MACHINE_TRAFFIC_SQL,
            12, 0, w=12, h=12,
            x_field="cache_hot_share", y_field="tokens_saved_per_request",
            size_field="requests", x_unit="percentunit", y_unit=NUMBER_UNIT,
            x_min=0, x_max=1,
            desc="x: share of this machine's requests with cache.phase hot. A machine running "
                 "mostly cold-cache sessions (new threads, restarts, long idle gaps) has less room "
                 "for the cache-aware savings paths to apply, whatever the engine does. y: "
                 "component-level engine tokens saved per request (cg_components[].saved_gross, "
                 "events.md Sec6.9.2 -- not bytes) -- see the first panel's description for why "
                 "this is not avg_pipeline_share.",
        ),
        table(
            3, "Per-machine traffic mix", MACHINE_TRAFFIC_SQL,
            0, 12, w=24, h=10,
            desc="unreliable_rate: share of requests with a fatal failed check (requests.reliable "
                 "false) -- a high rate here means this machine's true savings may be "
                 "under-counted by avg_pipeline_share, not that the engine saved less. "
                 "fallback_rate: share where the proxy did not accept the accountant's own "
                 "measured figure (x.acc_fallback, events.md Sec6.12) -- a high rate means "
                 "avg_pipeline_share is not measuring the same thing across the machines being "
                 "compared. Every share column here is an unweighted average of each day's own "
                 "share, not a volume-weighted one -- a 3-request day counts the same as a "
                 "30,000-request day.",
            overrides=[
                *number_columns("requests"),
                *number_columns("avg_pipeline_share", "tool_loop_share", "cache_hot_share",
                                 "unreliable_rate", "fallback_rate", unit="percentunit"),
                *number_columns("tokens_saved_per_request", "avg_msg_tokens"),
                *number_columns("avg_tool_bytes", "avg_msg_bytes", unit="bytes"),
            ],
        ),
        category_barchart(
            4, "Engine tokens saved by component, by machine", COMPONENT_SAVED_SQL,
            0, 22, w=12, h=10, unit=NUMBER_UNIT, stacking="normal",
            desc="Which cg_components (events.md Sec6.9.x) account for each machine's "
                 "tokens_saved_per_request, above (engine tokens, not bytes). Stacked, so a "
                 "component's share of one machine's total is visible, not just its raw size "
                 "next to the other machine's.",
        ),
        category_barchart(
            5, "Act rate by component, by machine", COMPONENT_ACT_RATE_SQL,
            12, 22, w=12, h=10, unit="percentunit", stacking="none",
            desc="How often each component acted rather than skipped, one group of bars per "
                 "component: acted / seen, where seen also counts an error or a reverted run, "
                 "not only acted and skipped (events.md Sec6.9.2's action enum). A component "
                 "with a 0% bar for one machine and a real rate for the other is a structural "
                 "gap in that machine's traffic, not a tuning difference -- see "
                 "cache_aware_summarizer and extract_llm_sweep against cache_hot_share, two "
                 "panels up.",
        ),
        table(
            6, "Component savings and act rate, by machine", COMPONENT_MIX_TABLE_SQL,
            0, 32, w=24, h=10,
            desc="seen: times this component had a chance to run (acted, skipped, errored or "
                 "reverted). acted: times it changed something. act_rate: acted / seen. "
                 "saved_gross, saved_unique: cg_components[].saved_gross/.saved_unique, engine "
                 "tokens, summed.",
            overrides=[
                *number_columns("seen", "acted"),
                *number_columns("act_rate", unit="percentunit"),
                *number_columns("saved_gross", "saved_unique"),
            ],
        ),
    ]
    return {
        "uid": "events-collector-traffic-mix",
        "title": "Events collector — traffic mix",
        "description": "Per-machine traffic composition (accountant#85) alongside the pipeline's "
                        "savings share, to separate 'this machine's traffic has less to save' "
                        "from 'the engine saves less on this machine' -- see "
                        "clickhouse/006_curated_views.sql, machine_traffic_mix.",
        "tags": ["events-collector", "accountant"],
        "schemaVersion": 39,
        "version": 1,
        "editable": False,
        "refresh": "5m",
        "time": {"from": "now-30d", "to": "now"},
        "timezone": "browser",
        "links": [spec_link()],
        "templating": {"list": [producer_id_var()]},
        "panels": panels,
    }


def spec_link() -> dict:
    """A dashboard-level link to the wire schema every panel's query and column name comes from
    (accountant/docs/events/events.md), so a reader of a panel title/column can go straight to the
    field's own definition."""
    return {
        "title": "Event schema spec (events.md)",
        "type": "link",
        "url": "https://github.com/rossoctl/accountant/blob/main/docs/events/events.md",
        "icon": "external link",
        "targetBlank": True,
        "tooltip": "accountant's structural-events wire schema -- every field this dashboard "
                   "queries is defined there.",
    }


DASHBOARDS = {"events-overview.json": events_overview, "sessions.json": sessions,
              "traffic-mix.json": traffic_mix}

# Every macro a panel's rawSql or a variable's query can use (TIME_FILTER, PRODUCER_FILTER and
# DAY_FILTER above, plus $__fromTime/$__toTime, which DAY_FILTER itself expands to). Grafana's
# ClickHouse plugin expands these against the dashboard's own time picker and the resolved
# `producer_id` variable; a bare `clickhouse-client`/HTTP query has no dashboard to expand them,
# so --emit-sql substitutes a literal, syntactically valid stand-in for each -- enough to catch a
# SQL mistake (ILLEGAL_AGGREGATION, UNKNOWN_IDENTIFIER, ...) that a real time range and a real
# producer_id would hit too, though the VALUES themselves prove nothing about real data.
SQL_MACROS = {
    "$__timeFilter(at)": "at >= now() - INTERVAL 1 DAY",
    "$__fromTime": "(now() - INTERVAL 1 DAY)",
    "$__toTime": "now()",
    "${producer_id:singlequote}": "'ci-fixture-producer'",
}


def iter_raw_sql(obj):
    """Every `rawSql` string in a generated dashboard dict (a panel's target, or a templating
    variable's own query), in a fixed order given dict insertion order -- not sorted, since a
    test that fails on the FIRST bad query is more useful than one that reports all of them in a
    different order each run."""
    if isinstance(obj, dict):
        if "rawSql" in obj:
            yield obj["rawSql"]
        for v in obj.values():
            yield from iter_raw_sql(v)
    elif isinstance(obj, list):
        for v in obj:
            yield from iter_raw_sql(v)


def _emit(named_sql_iter) -> int:
    for name, sql in named_sql_iter:
        for macro, literal in SQL_MACROS.items():
            sql = sql.replace(macro, literal)
        if "$" in sql:
            print(f"unreplaced macro in {name}: {sql}", file=sys.stderr)
            return 1
        sys.stdout.write(sql + "\0")
    return 0


def emit_sql() -> int:
    return _emit((name, sql) for name, fn in DASHBOARDS.items() for sql in iter_raw_sql(fn()))


def iter_variable_sql():
    """Every templating VARIABLE's own `(dashboard name, query.rawSql)` pair, across every
    dashboard -- not a panel target's. `producer_id` and `download_url` (events_overview only)
    are the only two today."""
    for name, fn in DASHBOARDS.items():
        for var in fn().get("templating", {}).get("list", []):
            q = var.get("query")
            if isinstance(q, dict) and "rawSql" in q:
                yield name, q["rawSql"]


def emit_variable_sql() -> int:
    return _emit(iter_variable_sql())


def main() -> int:
    if "--emit-sql" in sys.argv:
        return emit_sql()
    if "--emit-variable-sql" in sys.argv:
        return emit_variable_sql()
    out_dir = os.path.join(os.path.dirname(os.path.abspath(__file__)), "dashboards")
    os.makedirs(out_dir, exist_ok=True)
    stale = False
    for name, fn in DASHBOARDS.items():
        path = os.path.join(out_dir, name)
        text = json.dumps(fn(), indent=2, sort_keys=False) + "\n"
        if "--check" in sys.argv:
            if not os.path.exists(path) or open(path).read() != text:
                print(f"out of date: {path}")
                stale = True
            else:
                print(f"{path} is up to date")
        else:
            with open(path, "w") as f:
                f.write(text)
            print("wrote", path)
    # A file in dashboards/ that DASHBOARDS does not name (left behind by a rename) would
    # otherwise go unnoticed: `--check` above only verifies the files DASHBOARDS lists.
    orphans = sorted(set(os.listdir(out_dir)) - set(DASHBOARDS))
    if orphans:
        print("orphan dashboard file(s), not written by this generator:", ", ".join(orphans))
        stale = True
    return 1 if stale else 0


if __name__ == "__main__":
    sys.exit(main())
