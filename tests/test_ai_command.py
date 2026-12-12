import asyncio
import io
import json
import shutil
import tempfile
import unittest
import urllib.error
from unittest.mock import AsyncMock, MagicMock, patch

from bouncer.ai_command import (
    MAX_SUBMIT_TEXT,
    build_ai_payload,
    echo_line,
    parse_ai_command,
    submit_ai_task,
)
from bouncer.config import BouncerConfig
from bouncer.daemon import BouncerDaemon


class TestParseAiCommand(unittest.TestCase):
    def test_prompt(self):
        self.assertEqual(parse_ai_command("/ai what is the weather"), "what is the weather")
        self.assertEqual(parse_ai_command("  /ai   spaced  out "), "spaced  out")
        self.assertEqual(parse_ai_command("/AI shout"), "shout")

    def test_bare_is_empty_not_none(self):
        # bare /ai is consumed silently by the daemon, never sent as chat
        self.assertEqual(parse_ai_command("/ai"), "")
        self.assertEqual(parse_ai_command("/ai   "), "")
        self.assertEqual(parse_ai_command("/ai -- tacitus"), "")

    def test_tag_stripped(self):
        self.assertEqual(
            parse_ai_command("/ai check the logs -- tacitus"), "check the logs"
        )
        self.assertEqual(parse_ai_command("/ai check -- TACITUS"), "check")
        # only a trailing tag is stripped, not one mid-prompt
        self.assertEqual(
            parse_ai_command("/ai say -- tacitus please"), "say -- tacitus please"
        )

    def test_not_a_command(self):
        for text in ("", "ai hello", "/aix hello", "/air", "hello /ai hi", "/np"):
            self.assertIsNone(parse_ai_command(text), text)


class TestEchoLine(unittest.TestCase):
    def test_exact_line(self):
        self.assertEqual(echo_line("what is up"), "ai task: what is up")

    def test_flattened_and_truncated(self):
        line = echo_line("word " * 200)
        self.assertNotIn("\n", line)
        self.assertLess(len(line), 500)
        self.assertTrue(line.endswith("…"))


class TestBuildPayload(unittest.TestCase):
    def test_template_carries_channel_prompt_and_orders(self):
        payload = build_ai_payload("#tcpdirect", "summarize the last hour")
        self.assertIn('"#tcpdirect"', payload)
        self.assertIn("summarize the last hour", payload)
        # exact echo line, wait, then result; failure still reports
        self.assertIn("ai task: summarize the last hour", payload)
        self.assertIn("sleep 2", payload)
        self.assertIn("not left waiting", payload)
        # context route: worker reads history itself
        self.assertIn("bouncer_history", payload)
        self.assertIn("bouncer_send", payload)
        self.assertIn("custom.casu-mcp/bin/bouncer.py", payload)
        # prompt/context are data, tag is automatic
        self.assertIn("background for the request", payload)
        self.assertIn("adds the", payload)

    def test_payload_capped_at_submit_limit(self):
        payload = build_ai_payload("#chan", "x" * 50000)
        self.assertLessEqual(len(payload), MAX_SUBMIT_TEXT)
        self.assertIn("post two messages, in this order", payload)


def _fake_response(payload):
    resp = MagicMock()
    resp.read.return_value = json.dumps(payload).encode("utf-8")
    resp.__enter__ = MagicMock(return_value=resp)
    resp.__exit__ = MagicMock(return_value=False)
    return resp


class TestSubmit(unittest.IsolatedAsyncioTestCase):
    async def test_success_posts_bearer_json(self):
        seen = {}

        def fake_urlopen(req, timeout=None):
            seen["url"] = req.full_url
            seen["auth"] = req.get_header("Authorization")
            seen["body"] = json.loads(req.data.decode("utf-8"))
            return _fake_response({"ok": True, "id": "bp-test-1"})

        with patch("bouncer.ai_command.urllib.request.urlopen", fake_urlopen):
            job_id, error = await submit_ai_task(
                "https://api.example/bidipoqo/api/bidipoqo/",
                "sekrit",
                "#chan",
                "do a thing",
            )
        self.assertEqual(job_id, "bp-test-1")
        self.assertIsNone(error)
        self.assertEqual(
            seen["url"],
            "https://api.example/bidipoqo/api/bidipoqo/submit-machine",
        )
        self.assertEqual(seen["auth"], "Bearer sekrit")
        self.assertIn("do a thing", seen["body"]["text"])

    async def test_no_token_no_http(self):
        with patch("bouncer.ai_command.urllib.request.urlopen") as urlopen:
            job_id, error = await submit_ai_task(
                "https://api.example", None, "#chan", "do a thing"
            )
        self.assertIsNone(job_id)
        self.assertIn("BIDIPOQO_SUBMIT_TOKEN", error)
        urlopen.assert_not_called()

    async def test_http_error_not_retried(self):
        calls = []

        def fake_urlopen(req, timeout=None):
            calls.append(req)
            raise urllib.error.HTTPError(
                req.full_url, 401, "unauthorized", None, io.BytesIO(b"nope")
            )

        with patch("bouncer.ai_command.urllib.request.urlopen", fake_urlopen):
            job_id, error = await submit_ai_task(
                "https://api.example", "sekrit", "#chan", "do a thing"
            )
        self.assertIsNone(job_id)
        self.assertIn("HTTP 401", error)
        self.assertEqual(len(calls), 1)

    async def test_network_error_retried_once(self):
        calls = []

        def fake_urlopen(req, timeout=None):
            calls.append(req)
            if len(calls) == 1:
                raise urllib.error.URLError("boom")
            return _fake_response({"ok": True, "id": "bp-test-2"})

        with patch("bouncer.ai_command.urllib.request.urlopen", fake_urlopen):
            job_id, error = await submit_ai_task(
                "https://api.example", "sekrit", "#chan", "do a thing"
            )
        self.assertEqual(job_id, "bp-test-2")
        self.assertIsNone(error)
        self.assertEqual(len(calls), 2)


class TestDaemonAiHandler(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.test_dir = tempfile.mkdtemp()
        self.config = BouncerConfig(
            irc_nick="test_bouncer",
            irc_channels=["#test_chan"],
            bouncer_api_base="https://mock.api/bouncer",
            bouncer_api_token="mock-token",
            bidipoqo_api_base="https://mock.api/bidipoqo",
            bidipoqo_submit_token="mock-submit-token",
            log_dir=self.test_dir,
        )
        self.daemon = BouncerDaemon(self.config)
        self.daemon.api_client.ack = AsyncMock(return_value=True)
        self.daemon.send_queue.enqueue = MagicMock()

    def tearDown(self):
        shutil.rmtree(self.test_dir, ignore_errors=True)

    async def test_submits_and_acks_never_sends_to_irc(self):
        self.daemon._in_flight_ids.add("m1")
        with patch(
            "bouncer.daemon.submit_ai_task",
            new=AsyncMock(return_value=("bp-1", None)),
        ) as submit:
            await self.daemon._handle_ai_command("m1", "#test_chan", "/ai hi there")
        submit.assert_awaited_once_with(
            "https://mock.api/bidipoqo",
            "mock-submit-token",
            "#test_chan",
            "hi there",
        )
        self.daemon.api_client.ack.assert_awaited_once_with(["m1"])
        self.daemon.send_queue.enqueue.assert_not_called()
        self.assertNotIn("m1", self.daemon._in_flight_ids)

    async def test_empty_prompt_consumed_silently_still_acked(self):
        with patch("bouncer.daemon.submit_ai_task", new=AsyncMock()) as submit:
            await self.daemon._handle_ai_command("m2", "#test_chan", "/ai")
        submit.assert_not_awaited()
        self.daemon.api_client.ack.assert_awaited_once_with(["m2"])
        self.daemon.send_queue.enqueue.assert_not_called()

    async def test_submit_failure_log_only_still_acked(self):
        with patch(
            "bouncer.daemon.submit_ai_task",
            new=AsyncMock(return_value=(None, "bidipoqo submit failed: HTTP 401")),
        ):
            await self.daemon._handle_ai_command("m3", "#test_chan", "/ai hi")
        self.daemon.api_client.ack.assert_awaited_once_with(["m3"])
        self.daemon.send_queue.enqueue.assert_not_called()

    async def test_ack_even_when_submit_raises(self):
        with patch(
            "bouncer.daemon.submit_ai_task",
            new=AsyncMock(side_effect=RuntimeError("boom")),
        ):
            await self.daemon._handle_ai_command("m4", "#test_chan", "/ai hi")
        self.daemon.api_client.ack.assert_awaited_once_with(["m4"])


if __name__ == "__main__":
    unittest.main()
