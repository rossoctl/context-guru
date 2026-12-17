#!/usr/bin/env python3
"""Small stdlib-only HTTP server: downloads one raw event from otel_logs by event_id.

Why this exists instead of a dashboard link straight to ClickHouse's own HTTP interface: the link
must carry no ClickHouse credential (it ends up in the dashboard JSON and the browser's history),
and otel_logs is not something a researcher's own account -- or the dashboard's own account -- may
read (clickhouse/007_access.sql: events_researcher gets the curated views only). This process holds
a THIRD, narrowly-scoped credential (events_download: SELECT on otel_logs, nothing else) so neither
of the other two ever needs that access. See README.md, "Dashboard and event download".

    EVENTS_DOWNLOAD_PASSWORD=... python3 download-event.py
      [--port 8124] [--clickhouse-url http://clickhouse:8123] [--clickhouse-user events_download]

GET /events/download?id=<32 lowercase hex chars>
  200  the matching otel_logs row (Timestamp, EventName, ResourceAttributes, LogAttributes) as one
       JSON object, Content-Disposition: attachment.
  400  id is not a well-formed event_id (events.md Sec6.1: "random 128-bit id, hex"). Never reaches
       ClickHouse -- the query is parameterized too (ClickHouse HTTP's own {id:String}/param_id,
       never string-formatted SQL), so this check is defence in depth, not the only guard.
  404  no row matches. otel_logs keeps 7 days (events.md Sec9.1); an event_id older than that, or
       one that was never a real event_id, looks the same from here -- not a bug to fix.
  502  ClickHouse itself could not be reached or refused the query. The body is a fixed string, so
       no ClickHouse error text (which could name an internal host or a query) reaches the client.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

# \Z, not $: Python's $ matches just before a trailing \n too, so an id sent with one would
# wrongly pass this shape check (harmless today since the query is parameterized and no row would
# match it, but the docstring above claims this check is exact).
EVENT_ID_RE = re.compile(r"^[0-9a-f]{32}\Z")

QUERY = (
    "SELECT Timestamp, EventName, ResourceAttributes, LogAttributes FROM otel_logs "
    "WHERE LogAttributes['event_id'] = {id:String} LIMIT 1 FORMAT JSONEachRow"
)


class Config:
    def __init__(self, port: int, clickhouse_url: str, clickhouse_user: str, clickhouse_password: str):
        self.port = port
        self.clickhouse_url = clickhouse_url.rstrip("/")
        self.clickhouse_user = clickhouse_user
        self.clickhouse_password = clickhouse_password


def fetch_event(cfg: Config, event_id: str) -> dict | None:
    """Runs QUERY with event_id bound through ClickHouse HTTP's own param_<name> mechanism, never
    by formatting event_id into the SQL text. Credentials travel as headers, not query-string
    user=/password=, so they don't sit next to the query in a access log line the same way."""
    qs = urllib.parse.urlencode({"query": QUERY, "param_id": event_id})
    req = urllib.request.Request(
        f"{cfg.clickhouse_url}/?{qs}",
        headers={
            "X-ClickHouse-User": cfg.clickhouse_user,
            "X-ClickHouse-Key": cfg.clickhouse_password,
        },
    )
    with urllib.request.urlopen(req, timeout=10) as resp:
        body = resp.read().decode("utf-8").strip()
    if not body:
        return None
    # FORMAT JSONEachRow with LIMIT 1 gives at most one line.
    return json.loads(body.splitlines()[0])


def make_handler(cfg: Config):
    class Handler(BaseHTTPRequestHandler):
        server_version = "events-download/1"

        def log_message(self, fmt, *args):  # noqa: A002 - matches BaseHTTPRequestHandler's signature
            sys.stderr.write("%s - %s\n" % (self.address_string(), fmt % args))

        def _error(self, code: int, message: str) -> None:
            self.send_response(code)
            self.send_header("Content-Type", "text/plain; charset=utf-8")
            body = message.encode("utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self) -> None:  # noqa: N802 - BaseHTTPRequestHandler's naming
            parsed = urllib.parse.urlparse(self.path)
            if parsed.path != "/events/download":
                self._error(404, "not found")
                return
            event_id = urllib.parse.parse_qs(parsed.query).get("id", [""])[0]
            if not EVENT_ID_RE.match(event_id):
                self._error(400, "id must be a 32-character lowercase hex event_id")
                return
            try:
                row = fetch_event(cfg, event_id)
            except (urllib.error.URLError, TimeoutError, json.JSONDecodeError):
                # JSONDecodeError too: a malformed/truncated 200 body from ClickHouse must not
                # kill the handler thread with a raw traceback instead of the documented 502.
                self._error(502, "ClickHouse is not reachable")
                return
            if row is None:
                self._error(404, "no event with this id (otel_logs keeps events for 7 days)")
                return
            payload = json.dumps(row, indent=2).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Disposition", f'attachment; filename="event-{event_id}.json"')
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

    return Handler


def parse_args(argv: list[str]) -> Config:
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--port", type=int, default=int(os.environ.get("PORT", "8124")))
    p.add_argument("--clickhouse-url", default=os.environ.get("CLICKHOUSE_URL", "http://clickhouse:8123"))
    p.add_argument("--clickhouse-user", default=os.environ.get("CLICKHOUSE_USER", "events_download"))
    args = p.parse_args(argv)
    password = os.environ.get("EVENTS_DOWNLOAD_PASSWORD", "")
    if not password:
        sys.exit("EVENTS_DOWNLOAD_PASSWORD must be set")
    return Config(args.port, args.clickhouse_url, args.clickhouse_user, password)


def main(argv: list[str]) -> int:
    cfg = parse_args(argv)
    server = ThreadingHTTPServer(("0.0.0.0", cfg.port), make_handler(cfg))
    print(f"events-download listening on :{cfg.port}, clickhouse={cfg.clickhouse_url}", file=sys.stderr)
    server.serve_forever()
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
