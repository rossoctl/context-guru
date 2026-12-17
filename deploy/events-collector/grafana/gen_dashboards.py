#!/usr/bin/env python3
"""Generate the events-collector Grafana dashboard. Run it, and commit the JSON it writes.

Why a generator, same reasoning as deploy/central/grafana/gen_dashboards.py: a Grafana dashboard
is a long JSON file in which a wrong query looks exactly like a right one. Here every panel is one
short function call with its SQL as one readable string, so a review can read every query.

    python3 grafana/gen_dashboards.py          # writes grafana/dashboards/events-overview.json
    python3 grafana/gen_dashboards.py --check  # exit 1 if the committed JSON is out of date

Every panel queries the `requests` curated view (clickhouse/006_curated_views.sql) only -- the
same view a researcher's own account is granted SELECT on (clickhouse/007_access.sql). The
dashboard's own ClickHouse account carries no more access than that: see README.md, "Dashboard
and event download" for why the dashboard account and the download-event account are two
separate, narrowly-scoped credentials.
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


def timeseries(pid: int, title: str, sql: str, x: int, y: int, w: int = 24, h: int = 8, desc: str = "") -> dict:
    return panel(pid, title, "timeseries", x, y, w, h, [target("A", sql, 0)], desc,
                 extra={"options": {"legend": {"displayMode": "table", "placement": "bottom"}}})


def piechart(pid: int, title: str, sql: str, x: int, y: int, w: int = 8, h: int = 8, desc: str = "") -> dict:
    return panel(pid, title, "piechart", x, y, w, h, [target("A", sql, 1)], desc)


def bargauge(pid: int, title: str, sql: str, x: int, y: int, w: int = 8, h: int = 8, desc: str = "") -> dict:
    return panel(pid, title, "bargauge", x, y, w, h, [target("A", sql, 1)], desc,
                 extra={"options": {"orientation": "horizontal", "displayMode": "basic",
                                     "showUnfilled": True, "reduceOptions": {"calcs": ["lastNotNull"]}}})


def stat(pid: int, title: str, sql: str, x: int, y: int, w: int = 8, h: int = 8, unit: str = "short",
         desc: str = "") -> dict:
    return panel(pid, title, "stat", x, y, w, h, [target("A", sql, 1)], desc,
                 extra={"fieldConfig": {"defaults": {"unit": unit, "noValue": "no data"}}})


# download-event.py's own default port (compose.yaml's and install.sh's EVENTS_DOWNLOAD_PORT
# default). The link below MUST be absolute, not root-relative: a root-relative url resolves
# against the dashboard's own origin (Grafana's), a different port/host than download-event.py's,
# and 404s there. Hardcoding this port means the link only works as committed when an operator
# leaves EVENTS_DOWNLOAD_PORT at its default -- see README.md, "Dashboard and event download", for
# the second ssh-tunnel leg production needs and this known limitation if that port is changed.
DOWNLOAD_PORT = 8124


def download_link() -> dict:
    """A data link on the `event_id` column: GET /events/download?id=<event_id>, proxied by
    download-event.py (never a direct link to ClickHouse -- see README.md). ${__value.raw} is the
    clicked cell's own value, so the link always names the row it was opened from. The url is
    absolute (http://localhost:<DOWNLOAD_PORT>/...) -- see that constant's comment for why."""
    return {
        "matcher": {"id": "byName", "options": "event_id"},
        "properties": [{"id": "links", "value": [{
            "title": "Download this event (otel_logs, 7-day TTL)",
            "url": f"http://localhost:{DOWNLOAD_PORT}/events/download?id=${{__value.raw}}",
            "targetBlank": True,
        }]}],
    }


def table(pid: int, title: str, sql: str, x: int, y: int, w: int = 24, h: int = 10, desc: str = "",
          overrides: list | None = None) -> dict:
    return panel(pid, title, "table", x, y, w, h, [target("A", sql, 1)], desc,
                 extra={"fieldConfig": {"overrides": overrides or []},
                        "options": {"showHeader": True}})


def dashboard() -> dict:
    panels = [
        timeseries(
            1, "Requests over time",
            "SELECT toStartOfMinute(at) AS time, count() AS requests "
            f"FROM requests WHERE {TIME_FILTER} GROUP BY time ORDER BY time",
            0, 0,
            desc="One point per minute, over the dashboard's own time range.",
        ),
        piechart(
            2, "Requests by cache phase",
            f"SELECT cache_phase, count() AS requests FROM requests WHERE {TIME_FILTER} GROUP BY cache_phase",
            0, 8,
            desc="cache.phase (events.md Sec6.8): hot, cold or unknown.",
        ),
        bargauge(
            3, "Requests by trigger kind",
            f"SELECT trigger_kind, count() AS requests FROM requests WHERE {TIME_FILTER} "
            "GROUP BY trigger_kind ORDER BY requests DESC",
            8, 8,
            desc="trigger.kind (events.md Sec6.5.1): what made the client send this request.",
        ),
        stat(
            4, "Net tokens saved (cg, unique)",
            f"SELECT sum(cg_saved_unique) AS tokens_saved FROM requests WHERE {TIME_FILTER}",
            16, 8,
            desc="cg.saved_unique summed over the range: tokens context-guru removed, deduplicated "
                 "across overlapping operations.",
        ),
        table(
            5, "Recent requests",
            "SELECT at, event_id, producer_kind, model_sent, cache_phase, trigger_kind, "
            f"cg_saved_unique, cost_amount FROM requests WHERE {TIME_FILTER} ORDER BY at DESC LIMIT 100",
            0, 16,
            desc="Click a row's event_id to download that event's full raw attributes (while it is "
                 "still inside otel_logs' 7-day TTL).",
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


def main() -> int:
    out_dir = os.path.join(os.path.dirname(os.path.abspath(__file__)), "dashboards")
    os.makedirs(out_dir, exist_ok=True)
    path = os.path.join(out_dir, "events-overview.json")
    text = json.dumps(dashboard(), indent=2, sort_keys=False) + "\n"
    if "--check" in sys.argv:
        if not os.path.exists(path) or open(path).read() != text:
            print(f"out of date: {path}")
            return 1
        print(f"{path} is up to date")
        return 0
    with open(path, "w") as f:
        f.write(text)
    print("wrote", path)
    return 0


if __name__ == "__main__":
    sys.exit(main())
