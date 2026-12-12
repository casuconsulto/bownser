"""
HTTP API client for Vercel KV-backed sync routes:
- POST /ingest : Flush inbound event batch
- GET /outbox  : Poll outbound messages
- POST /ack    : Acknowledge processed message IDs
"""

import asyncio
import http.client
import json
import logging
import threading
from typing import Any, Dict, List, Optional
import urllib.parse

logger = logging.getLogger("bouncer.http")


class BouncerApiClient:
    """
    Non-blocking async HTTP client (stdlib http.client, worker threads).
    Zero external dependencies required.

    One persistent keep-alive connection per client instance, guarded by
    a lock: the old urllib path paid a fresh TCP+TLS handshake on every
    call (~0.3s of the ~0.7s outbox poll measured dec 11 2026), which
    put a hard floor under outbox latency no poll cadence could beat.
    Callers that must not queue behind each other (outbox polling vs
    ingest/ack) use separate client instances, hence separate
    connections. A dead connection (server idle-close, network blip)
    is dropped and rebuilt; GETs retry once on a fresh connection,
    POSTs never auto-retry (the server may already have them).
    """

    def __init__(self, api_base: str, api_token: str, timeout_sec: float = 8.0):
        self.api_base = api_base.rstrip("/")
        self.api_token = api_token
        self.timeout_sec = timeout_sec
        parsed = urllib.parse.urlsplit(self.api_base)
        self._scheme = parsed.scheme or "https"
        self._host = parsed.hostname or ""
        self._port = parsed.port
        self._base_path = parsed.path.rstrip("/")
        self._conn: Optional[http.client.HTTPConnection] = None
        self._lock = threading.Lock()

    def _connection(self) -> http.client.HTTPConnection:
        if self._conn is None:
            cls = (
                http.client.HTTPSConnection
                if self._scheme == "https"
                else http.client.HTTPConnection
            )
            self._conn = cls(self._host, self._port, timeout=self.timeout_sec)
        return self._conn

    def _drop_connection(self):
        if self._conn is not None:
            try:
                self._conn.close()
            except Exception:
                pass
            self._conn = None

    def _sync_request_once(
        self, endpoint: str, method: str, payload: Optional[Any]
    ) -> Any:
        path = f"{self._base_path}/{endpoint.lstrip('/')}"
        data = None
        headers = {
            "User-Agent": "irc-bouncer-daemon/1.0",
            "Accept": "application/json",
            "Connection": "keep-alive",
        }
        if self.api_token:
            headers["Authorization"] = f"Bearer {self.api_token}"
        if payload is not None:
            data = json.dumps(payload).encode("utf-8")
            headers["Content-Type"] = "application/json"
        conn = self._connection()
        conn.request(method, path, body=data, headers=headers)
        resp = conn.getresponse()
        body = resp.read().decode("utf-8", errors="replace")
        if resp.status >= 400:
            logger.warning(
                "HTTP %d on %s %s: %s", resp.status, method, endpoint, body[:200]
            )
            raise RuntimeError(f"HTTP {resp.status} on {method} {endpoint}")
        if not body:
            return None
        try:
            return json.loads(body)
        except json.JSONDecodeError:
            return {"raw": body, "status": resp.status}

    def _sync_request(
        self, endpoint: str, method: str = "GET", payload: Optional[Any] = None
    ) -> Any:
        with self._lock:
            try:
                return self._sync_request_once(endpoint, method, payload)
            except RuntimeError:
                raise  # HTTP error status: connection is fine, keep it
            except Exception as exc:
                # Stale keep-alive (server closed an idle socket) is the
                # common case and says nothing about the request itself.
                self._drop_connection()
                if method != "GET":
                    logger.warning(
                        "Network error on %s %s: %s", method, endpoint, exc
                    )
                    raise
                logger.debug(
                    "Retrying %s %s on a fresh connection after: %s",
                    method, endpoint, exc,
                )
                return self._sync_request_once(endpoint, method, payload)

    async def ingest(self, events: List[Dict[str, Any]], users: Optional[Dict[str, Any]] = None, status: Optional[Dict[str, Any]] = None) -> bool:
        """
        Post a batch of IRC events to /ingest, optionally with a
        channel-membership snapshot ({channel: [{nick, modes, prefix}]})
        and/or a status object ({nick, server}).
        A users-only call (no events) is a real post, not a no-op:
        that is how a membership change in a quiet channel reaches
        the api. Same for a status-only call: that is the heartbeat —
        the daemon's proof of life in a quiet channel, where no chat
        traffic would otherwise trigger an ingest and the ui pill
        would go stale and then offline while the daemon is fine.
        Returns True on success, False otherwise.
        """
        if not events and users is None and status is None:
            return True

        # Wrap in payload envelope
        payload: Dict[str, Any] = {"events": events}
        if users is not None:
            payload["users"] = users
        if status is not None:
            payload["status"] = status
        try:
            await asyncio.to_thread(self._sync_request, "ingest", "POST", payload)
            logger.debug(
                "Successfully ingested %d events%s",
                len(events),
                f" + users for {len(users)} channels" if users is not None else "",
            )
            return True
        except Exception as exc:
            logger.error("Failed to post /ingest (%d events): %s", len(events), exc)
            return False

    async def get_outbox(self) -> List[Dict[str, Any]]:
        """
        Poll /outbox for outbound messages queued by web clients.
        Returns a list of message dicts: [{ id, channel, text, kind, ... }]
        """
        try:
            res = await asyncio.to_thread(self._sync_request, "outbox", "GET")
            if res is None:
                return []
            if isinstance(res, list):
                return res
            if isinstance(res, dict):
                # Check known envelope keys
                for key in ("messages", "outbox", "items", "data"):
                    if key in res and isinstance(res[key], list):
                        return res[key]
            logger.warning("Unexpected response format from /outbox: %s", res)
            return []
        except Exception as exc:
            logger.error("Failed to poll /outbox: %s", exc)
            return []

    async def ack(self, ids: List[str]) -> bool:
        """
        Acknowledge processed message IDs via POST /ack.
        Returns True on success, False otherwise.
        """
        if not ids:
            return True

        payload = {"ids": ids}
        try:
            await asyncio.to_thread(self._sync_request, "ack", "POST", payload)
            logger.debug("Successfully acked %d message IDs", len(ids))
            return True
        except Exception as exc:
            logger.error("Failed to post /ack for ids %s: %s", ids, exc)
            return False
