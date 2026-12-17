#!/usr/bin/env python3
"""
Hardchats archive query service (stdlib only).

Serves the SQLite archive built by bouncer.archive_index over the
daemon's NDJSON logs, so the hub UI can scroll/search past the KV hot
window. A background thread re-scans logs/ every ARCHIVE_TAIL_SEC
(default 5s); offset tracking makes that nearly free, and new messages
become searchable within seconds.

Endpoints (all require `Authorization: Bearer <ARCHIVE_TOKEN>`):
  GET /archive/history?channel=<chan>&before_ts=<float>&limit=<n<=200>
      -> {ok, messages:[{id,ts,channel,nick,text,type,prefix,echo,
          is_art,burst_count,art_lines} ascending ts], has_more}
      Strictly before before_ts; omit before_ts for the latest page.
      Channel match is case-insensitive exact. art_lines is the raw
      collapsed lines for an art summary (capped 100/600/32k), null
      for normal chat and pre-art_lines summaries.
  GET /archive/search?q=<text>&channel=<optional>&limit=<n<=100>
          &before_ts=<float>
      -> {ok, results:[same shape, newest first], has_more}
      Matches summary/message text and terms inside art_lines.
  POST /archive/search {predicate:{...}, channel?, before_ts?,
          limit?} -> same shape. Structured predicate fields as
      data (bouncer.predicate), compiled parameterized and
      applied before limit. Spec: go/PREDICATE-SEARCH.md.
  GET /archive/health -> {ok, count, oldest_ts, newest_ts, fts5}

Env: ARCHIVE_TOKEN (required), ARCHIVE_DB (default archive/archive.db),
ARCHIVE_LOG_DIR (default logs), ARCHIVE_PORT (default 8014),
ARCHIVE_TAIL_SEC (default 5). Binds 127.0.0.1 only; caddy fronts it.
"""

import hmac
import json
import logging
import os
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlparse

from bouncer import archive_index
from bouncer.predicate import PredicateError

logger = logging.getLogger("archive_service")

BASE = Path(__file__).resolve().parent
DB_PATH = os.environ.get("ARCHIVE_DB", str(BASE / "archive" / "archive.db"))
LOG_DIR = os.environ.get("ARCHIVE_LOG_DIR", str(BASE / "logs"))
PORT = int(os.environ.get("ARCHIVE_PORT", "8014"))
TAIL_SEC = float(os.environ.get("ARCHIVE_TAIL_SEC", "5"))
TOKEN = os.environ.get("ARCHIVE_TOKEN", "")


def _tail_loop(stop: threading.Event) -> None:
    while not stop.is_set():
        try:
            conn = archive_index.connect(DB_PATH)
            try:
                stats = archive_index.import_log_dir(conn, LOG_DIR)
                if stats["inserted"]:
                    logger.info("tail import: %s", stats)
            finally:
                conn.close()
        except Exception as exc:  # keep serving; next tick retries
            logger.error("tail import failed: %s", exc)
        stop.wait(TAIL_SEC)


class Handler(BaseHTTPRequestHandler):
    server_version = "bownser-archive/1.0"

    def log_message(self, fmt, *args):  # quieter than stderr default
        logger.info("%s %s", self.address_string(), fmt % args)

    def _send(self, code: int, payload: dict) -> None:
        body = json.dumps(payload).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(body)

    def _authed(self) -> bool:
        header = self.headers.get("Authorization", "")
        scheme, _, presented = header.partition(" ")
        return (
            scheme.lower() == "bearer"
            and bool(TOKEN)
            and hmac.compare_digest(presented.strip(), TOKEN)
        )

    @staticmethod
    def _float_param(qs, name):
        raw = qs.get(name, [None])[0]
        if raw is None or raw == "":
            return None
        return float(raw)  # ValueError -> 400 in caller

    @staticmethod
    def _int_param(qs, name, default):
        raw = qs.get(name, [None])[0]
        if raw is None or raw == "":
            return default
        return int(raw)

    def do_GET(self):  # noqa: N802 (stdlib naming)
        parsed = urlparse(self.path)
        path = parsed.path.rstrip("/") or "/"
        if not self._authed():
            return self._send(401, {"ok": False, "error": "unauthorized"})
        qs = parse_qs(parsed.query)
        try:
            conn = archive_index.connect(DB_PATH)
            try:
                if path == "/archive/health":
                    return self._send(200, {"ok": True, **archive_index.health(conn)})
                if path == "/archive/history":
                    channel = qs.get("channel", [""])[0]
                    if not channel:
                        return self._send(400, {"ok": False, "error": "channel required"})
                    result = archive_index.history(
                        conn,
                        channel,
                        before_ts=self._float_param(qs, "before_ts"),
                        limit=self._int_param(qs, "limit", 100),
                    )
                    return self._send(200, {"ok": True, **result})
                if path == "/archive/search":
                    q = qs.get("q", [""])[0].strip()
                    if not q:
                        return self._send(400, {"ok": False, "error": "q required"})
                    result = archive_index.search(
                        conn,
                        q,
                        channel=qs.get("channel", [None])[0] or None,
                        before_ts=self._float_param(qs, "before_ts"),
                        limit=self._int_param(qs, "limit", 50),
                    )
                    return self._send(200, {"ok": True, **result})
                return self._send(404, {"ok": False, "error": "not found"})
            finally:
                conn.close()
        except ValueError:
            return self._send(400, {"ok": False, "error": "bad numeric parameter"})
        except Exception as exc:
            logger.error("request failed: %s", exc)
            return self._send(500, {"ok": False, "error": "internal"})


    def do_POST(self):  # noqa: N802
        parsed = urlparse(self.path)
        path = parsed.path.rstrip("/") or "/"
        if not self._authed():
            return self._send(401, {"ok": False, "error": "unauthorized"})
        if path != "/archive/search":
            return self._send(404, {"ok": False, "error": "not found"})
        try:
            length = int(self.headers.get("Content-Length") or 0)
        except ValueError:
            length = 0
        if length <= 0 or length > 65536:
            return self._send(400, {"ok": False, "error": "bad body size"})
        try:
            body = json.loads(self.rfile.read(length))
            if not isinstance(body, dict):
                raise ValueError("body must be an object")
            predicate = body.get("predicate") or {}
            if body.get("q"):
                predicate = {**predicate, "q": body["q"]}
            if not predicate:
                return self._send(400, {"ok": False,
                                        "error": "predicate required"})
            conn = archive_index.connect(DB_PATH)
            try:
                result = archive_index.search_predicate(
                    conn,
                    predicate,
                    channel=body.get("channel") or None,
                    before_ts=(float(body["before_ts"])
                               if body.get("before_ts") is not None
                               else None),
                    limit=int(body.get("limit") or 50),
                )
            finally:
                conn.close()
            return self._send(200, {"ok": True, **result})
        except PredicateError as exc:
            return self._send(400, {"ok": False, "error": str(exc)})
        except (ValueError, TypeError):
            return self._send(400, {"ok": False, "error": "bad request body"})
        except Exception as exc:
            logger.error("request failed: %s", exc)
            return self._send(500, {"ok": False, "error": "internal"})


def make_server(port: int = PORT) -> ThreadingHTTPServer:
    return ThreadingHTTPServer(("127.0.0.1", port), Handler)


def main() -> None:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")
    if not TOKEN:
        raise SystemExit("ARCHIVE_TOKEN env is required (see archive.env)")
    stop = threading.Event()
    tail = threading.Thread(target=_tail_loop, args=(stop,), daemon=True)
    tail.start()
    server = make_server()
    logger.info("archive service on 127.0.0.1:%d db=%s logs=%s", PORT, DB_PATH, LOG_DIR)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        stop.set()


if __name__ == "__main__":
    main()
