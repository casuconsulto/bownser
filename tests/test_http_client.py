import http.client
import json
import unittest
from unittest.mock import MagicMock, patch

from bouncer.http_client import BouncerApiClient


def mock_connection(status=200, body=b'{"ok":true}'):
    """A fake persistent connection: request() records, getresponse() replies."""
    conn = MagicMock()
    resp = MagicMock()
    resp.status = status
    resp.read.return_value = body
    conn.getresponse.return_value = resp
    return conn


class TestHttpClient(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.client = BouncerApiClient(
            api_base="https://test.api.click/api/bouncer",
            api_token="test-secret-token",
        )
        self.conn = mock_connection()
        patcher = patch.object(
            http.client, "HTTPSConnection", return_value=self.conn
        )
        self.mock_ctor = patcher.start()
        self.addCleanup(patcher.stop)

    def last_request(self):
        args, kwargs = self.conn.request.call_args
        return args, kwargs

    async def test_ingest_success(self):
        self.conn.getresponse.return_value.read.return_value = (
            b'{"success":true,"count":2}'
        )
        events = [
            {"id": "ev1", "type": "privmsg", "channel": "#chan", "text": "hi"},
            {"id": "ev2", "type": "join", "channel": "#chan", "text": ""},
        ]
        result = await self.client.ingest(events)
        self.assertTrue(result)

        (method, path), kwargs = self.last_request()
        self.assertEqual(method, "POST")
        self.assertEqual(path, "/api/bouncer/ingest")
        self.assertEqual(
            kwargs["headers"]["Authorization"], "Bearer test-secret-token"
        )
        self.assertEqual(json.loads(kwargs["body"].decode("utf-8")),
                         {"events": events})

    async def test_ingest_failure(self):
        self.conn.request.side_effect = ConnectionRefusedError("refused")
        events = [{"id": "ev1", "type": "privmsg", "channel": "#chan", "text": "hi"}]
        result = await self.client.ingest(events)
        self.assertFalse(result)
        # POSTs never auto-retry: the server may already have them.
        self.assertEqual(self.conn.request.call_count, 1)

    async def test_ingest_with_status(self):
        events = [{"id": "ev1", "type": "privmsg", "channel": "#chan", "text": "hi"}]
        result = await self.client.ingest(
            events, status={"nick": "oz", "server": "ircd.chat"})
        self.assertTrue(result)
        _, kwargs = self.last_request()
        self.assertEqual(json.loads(kwargs["body"].decode("utf-8")), {
            "events": events,
            "status": {"nick": "oz", "server": "ircd.chat"},
        })

    async def test_ingest_status_only_still_posts(self):
        # the heartbeat: no events, no users, just status. it must be a
        # real post, not swallowed by the empty-payload early return —
        # otherwise a quiet channel never refreshes the ui pill.
        result = await self.client.ingest(
            [], status={"nick": "oz", "server": "ircd.chat"})
        self.assertTrue(result)
        self.assertTrue(self.conn.request.called)
        _, kwargs = self.last_request()
        self.assertEqual(json.loads(kwargs["body"].decode("utf-8")), {
            "events": [],
            "status": {"nick": "oz", "server": "ircd.chat"},
        })

    async def test_ingest_empty_no_status_is_noop(self):
        result = await self.client.ingest([])
        self.assertTrue(result)
        self.assertFalse(self.conn.request.called)

    async def test_get_outbox_array_and_envelope(self):
        self.conn.getresponse.return_value.read.return_value = (
            b'[{"id":"m1","channel":"#c","text":"hello","kind":"privmsg"}]'
        )
        items = await self.client.get_outbox()
        self.assertEqual(len(items), 1)
        self.assertEqual(items[0]["id"], "m1")

        self.conn.getresponse.return_value.read.return_value = (
            b'{"messages":[{"id":"m2","channel":"#c","text":"yo"}]}'
        )
        items = await self.client.get_outbox()
        self.assertEqual(len(items), 1)
        self.assertEqual(items[0]["id"], "m2")

    async def test_ack_success(self):
        self.conn.getresponse.return_value.read.return_value = (
            b'{"success":true,"acked":2}'
        )
        result = await self.client.ack(["m1", "m2"])
        self.assertTrue(result)
        (method, path), kwargs = self.last_request()
        self.assertEqual(method, "POST")
        self.assertEqual(path, "/api/bouncer/ack")
        self.assertEqual(json.loads(kwargs["body"].decode("utf-8")),
                         {"ids": ["m1", "m2"]})

    async def test_connection_reused_across_requests(self):
        # keep-alive is the point: three calls, one connection built.
        await self.client.get_outbox()
        await self.client.get_outbox()
        await self.client.ack(["m1"])
        self.assertEqual(self.mock_ctor.call_count, 1)
        self.assertEqual(self.conn.request.call_count, 3)

    async def test_get_retries_once_on_stale_connection(self):
        # server idle-closed the keep-alive socket: first GET dies,
        # client drops the connection and retries on a fresh one.
        self.conn.request.side_effect = [
            http.client.RemoteDisconnected("closed"), None,
        ]
        self.conn.getresponse.return_value.read.return_value = b'{"items":[]}'
        items = await self.client.get_outbox()
        self.assertEqual(items, [])
        self.assertEqual(self.mock_ctor.call_count, 2)

    async def test_http_error_status_raises_and_keeps_connection(self):
        self.conn.getresponse.return_value.status = 401
        self.conn.getresponse.return_value.read.return_value = b'{"error":"no"}'
        items = await self.client.get_outbox()  # get_outbox swallows -> []
        self.assertEqual(items, [])
        # error status is not a dead socket: no reconnect churn.
        self.assertEqual(self.mock_ctor.call_count, 1)


if __name__ == "__main__":
    unittest.main()
