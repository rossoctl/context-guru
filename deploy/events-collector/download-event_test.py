#!/usr/bin/env python3
"""Functional tests for download-event.py: the 400/404/502/200 outcomes, and that the request to
ClickHouse uses param_id rather than string-formatting event_id into the SQL text.

Run: python3 -m unittest deploy/events-collector/download-event_test.py (from the repo root), or
python3 download-event_test.py from this directory.

Each test starts a real download-event.py server (make_handler/ThreadingHTTPServer, the actual
do_GET path -- not fetch_event in isolation) on an ephemeral port, points it at a stub ClickHouse
HTTP server (also a real http.server, not a mock of fetch_event), and makes a real HTTP request.
"""
from __future__ import annotations

import json
import threading
import unittest
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer, ThreadingHTTPServer

import importlib.util
import pathlib

_SPEC = importlib.util.spec_from_file_location(
    "download_event", pathlib.Path(__file__).with_name("download-event.py")
)
download_event = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(download_event)

REAL_EVENT_ID = "0123456789abcdef0123456789abcdef"


class StubClickHouse:
    """A real HTTP server standing in for ClickHouse's own HTTP interface. `body` is the exact
    response body FORMAT JSONEachRow would give: one JSON line for a match, empty for none.
    `captured` records the last request's full query string, so a test can assert param_id was
    used rather than a string-formatted query."""

    def __init__(self, body: bytes = b"", status: int = 200):
        self.body = body
        self.status = status
        self.captured_qs: str | None = None
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:  # noqa: N802
                outer.captured_qs = urllib.parse.urlparse(self.path).query
                self.send_response(outer.status)
                self.send_header("Content-Length", str(len(outer.body)))
                self.end_headers()
                self.wfile.write(outer.body)

            def log_message(self, *a):  # silence
                pass

        self._server = HTTPServer(("127.0.0.1", 0), Handler)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)

    @property
    def url(self) -> str:
        return f"http://127.0.0.1:{self._server.server_port}"

    def __enter__(self) -> "StubClickHouse":
        self._thread.start()
        return self

    def __exit__(self, *exc) -> None:
        self._server.shutdown()
        self._server.server_close()


class DownloadServer:
    """A real download-event.py server (the actual Handler/do_GET), on an ephemeral port,
    pointed at a given ClickHouse URL."""

    def __init__(self, clickhouse_url: str):
        cfg = download_event.Config(0, clickhouse_url, "events_download", "pw")
        self._server = ThreadingHTTPServer(("127.0.0.1", 0), download_event.make_handler(cfg))
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)

    @property
    def base_url(self) -> str:
        return f"http://127.0.0.1:{self._server.server_port}"

    def __enter__(self) -> "DownloadServer":
        self._thread.start()
        return self

    def __exit__(self, *exc) -> None:
        self._server.shutdown()
        self._server.server_close()


def _get(url: str) -> tuple[int, dict, bytes]:
    try:
        with urllib.request.urlopen(url, timeout=5) as resp:
            return resp.status, dict(resp.headers), resp.read()
    except urllib.error.HTTPError as e:
        return e.code, dict(e.headers), e.read()


class DownloadEventTests(unittest.TestCase):
    def test_malformed_id_is_400_and_never_reaches_clickhouse(self):
        with StubClickHouse() as ch, DownloadServer(ch.url) as srv:
            for bad in ["short", "0123456789ABCDEF0123456789ABCDEF", "x" * 32, "0" * 32 + "\n"]:
                status, _, body = _get(f"{srv.base_url}/events/download?id={urllib.parse.quote(bad)}")
                self.assertEqual(status, 400, bad)
                self.assertIn(b"event_id", body)
            self.assertIsNone(ch.captured_qs, "a malformed id must never reach ClickHouse")

    def test_unknown_id_is_404(self):
        with StubClickHouse(body=b"") as ch, DownloadServer(ch.url) as srv:
            status, _, body = _get(f"{srv.base_url}/events/download?id={REAL_EVENT_ID}")
            self.assertEqual(status, 404)
            self.assertIn(b"7 days", body)

    def test_clickhouse_unreachable_is_502(self):
        # A closed local port: connection refused -> urllib.error.URLError.
        dead_url = "http://127.0.0.1:1"
        with DownloadServer(dead_url) as srv:
            status, _, body = _get(f"{srv.base_url}/events/download?id={REAL_EVENT_ID}")
            self.assertEqual(status, 502)
            self.assertNotIn(b"Connection refused", body)  # no ClickHouse error text leaks

    def test_malformed_clickhouse_body_is_502_not_a_dropped_connection(self):
        with StubClickHouse(body=b"{not json") as ch, DownloadServer(ch.url) as srv:
            status, _, _ = _get(f"{srv.base_url}/events/download?id={REAL_EVENT_ID}")
            self.assertEqual(status, 502)

    def test_real_row_is_200_with_attachment_header_and_uses_param_id(self):
        row = {"Timestamp": "2026-12-17 00:00:00", "EventName": "accountant.request",
               "ResourceAttributes": {}, "LogAttributes": {"event_id": REAL_EVENT_ID}}
        body = (json.dumps(row) + "\n").encode()
        with StubClickHouse(body=body) as ch, DownloadServer(ch.url) as srv:
            status, headers, resp_body = _get(f"{srv.base_url}/events/download?id={REAL_EVENT_ID}")
            self.assertEqual(status, 200)
            self.assertEqual(headers.get("Content-Type"), "application/json")
            self.assertEqual(headers.get("Content-Disposition"),
                              f'attachment; filename="event-{REAL_EVENT_ID}.json"')
            self.assertEqual(json.loads(resp_body), row)
            self.assertIsNotNone(ch.captured_qs)
            qs = urllib.parse.parse_qs(ch.captured_qs)
            self.assertEqual(qs["param_id"], [REAL_EVENT_ID])
            # The id must never be formatted into the query text itself.
            self.assertNotIn(REAL_EVENT_ID, qs["query"][0])
            self.assertIn("{id:String}", qs["query"][0])


if __name__ == "__main__":
    unittest.main()
