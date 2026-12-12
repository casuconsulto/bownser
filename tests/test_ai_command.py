import asyncio
import io
import json
import shutil
import tempfile
import unittest
import urllib.error
from unittest.mock import AsyncMock, MagicMock, call, patch

from bouncer.ai_command import (
    MAX_ANSWER_LINE,
    POLL_INTERVAL_SEC,
    MAX_SUBMIT_TEXT,
    build_ai_payload,
    echo_line,
    extract_answer,
    parse_ai_command,
    poll_ai_answer,
    split_answer_lines,
    submit_ai_task,
    tagged_line,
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
    def test_plain_request_no_contract_no_send_instructions(self):
        payload = build_ai_payload("#tcpdirect", "summarize the last hour")
        # just the plain request. no return-contract templating
        # (details.answer / done / needs): chaining is native to
        # bidipoqo and that contract lives in the worker prompt.
        # templates mentioning the bouncer helper / posting to a channel
        # were refused by the worker payload safety check (dec 11).
        self.assertIn("summarize the last hour", payload)
        self.assertIn("please take care of it", payload)
        self.assertIn("short, plain text, no markdown", payload)
        self.assertNotIn("details.answer", payload)
        self.assertNotIn("also in summary", payload)
        self.assertNotIn("done", payload)
        self.assertNotIn("needs", payload)
        self.assertNotIn("bouncer_history", payload)
        self.assertNotIn("#tcpdirect", payload)
        self.assertNotIn("bouncer_send", payload)
        self.assertNotIn("ai task:", payload)
        self.assertNotIn("sleep 2", payload)
        self.assertNotIn("post two messages", payload)

    def test_payload_capped_at_submit_limit(self):
        payload = build_ai_payload("#chan", "x" * 50000)
        self.assertLessEqual(len(payload), MAX_SUBMIT_TEXT)
        self.assertIn("please take care of it", payload)
        self.assertNotIn("details.answer", payload)
        self.assertNotIn("bouncer_send", payload)


class TestExtractAnswer(unittest.TestCase):
    def test_status_top_level_answer_wins(self):
        # native chaining shape: done chain carries answer at top level
        payload = {
            "chain_state": "done",
            "answer": "final chained answer",
            "result": {"summary": "short", "details": {"answer": "older"}},
        }
        self.assertEqual(extract_answer(payload), "final chained answer")
        # empty top-level falls through to the legacy result shape
        payload["answer"] = "  "
        self.assertEqual(extract_answer(payload), "older")

    def test_details_answer_wins_over_summary(self):
        result = {"summary": "short", "details": {"answer": "the real answer"}}
        self.assertEqual(extract_answer(result), "the real answer")

    def test_summary_fallback(self):
        self.assertEqual(extract_answer({"summary": "just this"}), "just this")
        self.assertEqual(
            extract_answer({"summary": "just this", "details": {"answer": "  "}}),
            "just this",
        )
        self.assertEqual(
            extract_answer({"summary": "just this", "details": "not-a-dict"}),
            "just this",
        )

    def test_nothing_usable_is_none(self):
        for result in (None, "text", {}, {"summary": ""}, {"details": {"answer": 42}}):
            self.assertIsNone(extract_answer(result), repr(result))


class TestTaggedLineAndSplit(unittest.TestCase):
    def test_tag_appended_once(self):
        self.assertEqual(tagged_line("hello"), "hello -- tacitus")
        self.assertEqual(tagged_line("hello -- tacitus"), "hello -- tacitus")
        self.assertEqual(tagged_line("hello -- TACITUS  "), "hello -- tacitus")
        self.assertEqual(tagged_line("hello  --  tacitus"), "hello -- tacitus")

    def test_short_answer_one_tagged_line(self):
        self.assertEqual(split_answer_lines("all done"), ["all done -- tacitus"])
        self.assertEqual(
            split_answer_lines("all done -- tacitus"), ["all done -- tacitus"]
        )

    def test_newlines_are_paragraph_breaks(self):
        lines = split_answer_lines("first line\n\nsecond -- tacitus\nthird")
        self.assertEqual(
            lines,
            ["first line -- tacitus", "second -- tacitus", "third -- tacitus"],
        )

    def test_long_answer_wrapped_within_cap_tag_included(self):
        answer = "word " * 300  # ~1500 chars
        lines = split_answer_lines(answer.strip())
        self.assertGreater(len(lines), 2)
        for line in lines:
            self.assertLessEqual(len(line), MAX_ANSWER_LINE)
            self.assertTrue(line.endswith(" -- tacitus"))
            self.assertNotIn("-- tacitus -- tacitus", line)
        # no words lost in the wrap
        rejoined = " ".join(line[: -len(" -- tacitus")] for line in lines)
        self.assertEqual(rejoined.split(), answer.split())

    def test_single_long_word_hard_split(self):
        lines = split_answer_lines("x" * 1000)
        self.assertGreater(len(lines), 2)
        for line in lines:
            self.assertLessEqual(len(line), MAX_ANSWER_LINE)

    def test_empty_and_control_chars(self):
        self.assertEqual(split_answer_lines(""), [])
        self.assertEqual(split_answer_lines("  \n \n"), [])
        self.assertEqual(
            split_answer_lines("a\x00b\x07c"), ["abc -- tacitus"]
        )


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
        self.assertNotIn("bouncer_send", seen["body"]["text"])
        self.assertEqual(seen["body"]["origin"], "hardchats")
        self.assertEqual(seen["body"]["chain"], {"turn_cap": 3})
        self.assertNotIn("details.answer", seen["body"]["text"])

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


def _scripted_fetch(script):
    """async fetch returning scripted (payload, error) pairs in order."""
    items = list(script)
    calls = []

    async def fetch():
        calls.append(1)
        if len(items) > 1:
            return items.pop(0)
        return items[0]

    fetch.calls = calls
    return fetch


async def _no_sleep(_seconds):
    return None


class TestPollAiAnswer(unittest.IsolatedAsyncioTestCase):
    async def test_working_then_done_extracts_top_level_answer(self):
        fetch = _scripted_fetch(
            [
                ({"ok": True, "status": "pending", "chain_state": "working",
                  "answer": None, "result": None}, None),
                ({"ok": True, "status": "pending", "chain_state": "working",
                  "answer": None, "result": None}, None),
                (
                    {
                        "ok": True,
                        "status": "ok",
                        "chain_state": "done",
                        "answer": "answer text",
                        "result": {
                            "status": "ok",
                            "summary": "summary text",
                            "details": {"answer": "answer text", "done": True},
                        },
                    },
                    None,
                ),
            ]
        )
        sleeps = []

        async def fake_sleep(seconds):
            sleeps.append(seconds)

        answer = await poll_ai_answer(
            "https://api.example",
            "sekrit",
            "bp-1",
            poll_interval_sec=5.0,
            fetch=fetch,
            sleep=fake_sleep,
        )
        self.assertEqual(answer, "answer text")
        self.assertEqual(len(fetch.calls), 3)
        self.assertEqual(sleeps, [5.0, 5.0])

    async def test_done_legacy_fallback_and_no_answer(self):
        fetch = _scripted_fetch(
            [({"ok": True, "status": "ok", "chain_state": "done",
               "answer": None, "result": {"summary": "only summary"}}, None)]
        )
        answer = await poll_ai_answer(
            "https://api.example", "sekrit", "bp-1", fetch=fetch, sleep=_no_sleep
        )
        self.assertEqual(answer, "only summary")

        fetch = _scripted_fetch(
            [({"ok": True, "status": "ok", "chain_state": "done",
               "answer": None, "result": {"status": "ok"}}, None)]
        )
        answer = await poll_ai_answer(
            "https://api.example", "sekrit", "bp-1", fetch=fetch, sleep=_no_sleep
        )
        self.assertIn("no answer", answer)

    async def test_failed_chain_surfaces_error(self):
        fetch = _scripted_fetch(
            [
                (
                    {
                        "ok": True,
                        "status": "error",
                        "chain_state": "failed",
                        "answer": None,
                        "error": "chain stalled: turn cap 3 reached with needs outstanding",
                        "result": {"status": "ok", "summary": "needs delivery",
                                   "details": {"done": False}},
                    },
                    None,
                )
            ]
        )
        answer = await poll_ai_answer(
            "https://api.example", "sekrit", "bp-1", fetch=fetch, sleep=_no_sleep
        )
        self.assertIn("couldn't do that one", answer)
        self.assertIn("turn cap 3", answer)
        self.assertEqual(len(fetch.calls), 1)

    async def test_waiting_on_needs_keeps_polling_until_done(self):
        # the chained shape: working -> waiting-on-needs (legacy status
        # "needs") -> working (continuation) -> done. nothing settles
        # until done; the answer is the final turn's.
        fetch = _scripted_fetch(
            [
                ({"ok": True, "status": "pending", "chain_state": "working",
                  "answer": None, "result": None}, None),
                ({"ok": True, "status": "needs",
                  "chain_state": "waiting-on-needs", "answer": None,
                  "needs": {"deliver": {"chat": "bidipoqo", "message": "hi"}},
                  "proof": "message appears in chat",
                  "result": {"status": "ok", "summary": "needs delivery",
                             "details": {"done": False}}}, None),
                ({"ok": True, "status": "needs", "chain_state": "working",
                  "answer": None, "result": None}, None),
                ({"ok": True, "status": "ok", "chain_state": "done",
                  "answer": "sent and verified",
                  "result": {"status": "ok", "summary": "done",
                             "details": {"done": True,
                                         "answer": "sent and verified"}}}, None),
            ]
        )
        answer = await poll_ai_answer(
            "https://api.example", "sekrit", "bp-1", fetch=fetch, sleep=_no_sleep
        )
        self.assertEqual(answer, "sent and verified")
        self.assertEqual(len(fetch.calls), 4)

    async def test_legacy_status_without_chain_state(self):
        # pre-chaining payload shape: ok settles via result extraction,
        # needs is still never terminal.
        fetch = _scripted_fetch(
            [
                ({"ok": True, "status": "needs",
                  "result": {"details": {"done": False}}}, None),
                ({"ok": True, "status": "ok",
                  "result": {"details": {"answer": "legacy answer"}}}, None),
            ]
        )
        answer = await poll_ai_answer(
            "https://api.example", "sekrit", "bp-1", fetch=fetch, sleep=_no_sleep
        )
        self.assertEqual(answer, "legacy answer")
        self.assertEqual(len(fetch.calls), 2)

    async def test_http_failures_retried_then_failure_text(self):
        fetch = _scripted_fetch([(None, "HTTP 502 bad gateway")])
        answer = await poll_ai_answer(
            "https://api.example",
            "sekrit",
            "bp-1",
            max_consecutive_errors=3,
            fetch=fetch,
            sleep=_no_sleep,
        )
        self.assertIn("couldn't check on that task", answer)
        self.assertIn("HTTP 502", answer)
        self.assertEqual(len(fetch.calls), 3)

    async def test_active_poll_1s_and_error_backoff(self):
        # active chain polls every 1s; consecutive fetch errors back
        # off exponentially (2s, 4s) and a success resets to 1s.
        self.assertEqual(POLL_INTERVAL_SEC, 1.0)
        fetch = _scripted_fetch(
            [
                (None, "network error: boom"),
                (None, "network error: boom"),
                ({"ok": True, "status": "pending",
                  "chain_state": "working", "answer": None}, None),
                ({"ok": True, "status": "ok", "chain_state": "done",
                  "answer": "fast",
                  "result": {"details": {"answer": "fast"}}}, None),
            ]
        )
        sleeps = []

        async def fake_sleep(seconds):
            sleeps.append(seconds)

        answer = await poll_ai_answer(
            "https://api.example",
            "sekrit",
            "bp-1",
            max_consecutive_errors=5,
            fetch=fetch,
            sleep=fake_sleep,
        )
        self.assertEqual(answer, "fast")
        self.assertEqual(sleeps, [2.0, 4.0, 1.0])

    async def test_transient_failure_recovers(self):
        fetch = _scripted_fetch(
            [
                (None, "network error: boom"),
                (
                    {
                        "ok": True,
                        "status": "ok",
                        "chain_state": "done",
                        "answer": "recovered",
                        "result": {"details": {"answer": "recovered"}},
                    },
                    None,
                ),
            ]
        )
        answer = await poll_ai_answer(
            "https://api.example", "sekrit", "bp-1", fetch=fetch, sleep=_no_sleep
        )
        self.assertEqual(answer, "recovered")

    async def test_timeout_is_failure_text(self):
        clock = [1000.0]

        async def fake_sleep(seconds):
            clock[0] += seconds

        fetch = _scripted_fetch(
            [({"ok": True, "status": "pending", "chain_state": "working",
               "result": None}, None)]
        )
        answer = await poll_ai_answer(
            "https://api.example",
            "sekrit",
            "bp-1",
            poll_interval_sec=5.0,
            timeout_sec=12.0,
            fetch=fetch,
            sleep=fake_sleep,
            monotonic=lambda: clock[0],
        )
        self.assertIn("timed out", answer)

    async def test_status_fetch_uses_machine_bearer_and_id(self):
        seen = {}

        def fake_urlopen(req, timeout=None):
            seen["url"] = req.full_url
            seen["auth"] = req.get_header("Authorization")
            seen["method"] = req.get_method()
            return _fake_response(
                {
                    "ok": True,
                    "id": "bp-20261212-011511-dac5e4",
                    "status": "ok",
                    "chain_state": "done",
                    "answer": "via http",
                    "result": {"details": {"answer": "via http"}},
                }
            )

        with patch("bouncer.ai_command.urllib.request.urlopen", fake_urlopen):
            answer = await poll_ai_answer(
                "https://api.example/bidipoqo/api/bidipoqo/",
                "sekrit",
                "bp-20261212-011511-dac5e4",
                sleep=_no_sleep,
            )
        self.assertEqual(answer, "via http")
        self.assertEqual(
            seen["url"],
            "https://api.example/bidipoqo/api/bidipoqo/status?id=bp-20261212-011511-dac5e4",
        )
        self.assertEqual(seen["auth"], "Bearer sekrit")
        self.assertEqual(seen["method"], "GET")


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

    def enqueued_texts(self):
        return [c.args[0].text for c in self.daemon.send_queue.enqueue.call_args_list]

    async def drain_ai_tasks(self):
        if self.daemon._ai_tasks:
            await asyncio.gather(*list(self.daemon._ai_tasks))

    async def test_submit_acks_then_polls_and_posts_echo_gap_answer(self):
        self.daemon._in_flight_ids.add("m1")
        events = []

        def record_enqueue(msg):
            events.append(("enqueue", msg.channel, msg.text))

        self.daemon.send_queue.enqueue = MagicMock(side_effect=record_enqueue)

        async def fake_sleep(seconds):
            events.append(("sleep", seconds))

        with patch(
            "bouncer.daemon.submit_ai_task",
            new=AsyncMock(return_value=("bp-1", None)),
        ) as submit, patch(
            "bouncer.daemon.poll_ai_answer",
            new=AsyncMock(return_value="the answer -- tacitus"),
        ) as poll, patch(
            "bouncer.daemon.asyncio.sleep", new=fake_sleep
        ):
            await self.daemon._handle_ai_command("m1", "#test_chan", "/ai hi there")
            # acked + out of in-flight immediately after submit, before
            # the poll task has posted anything
            self.daemon.api_client.ack.assert_awaited_once_with(["m1"])
            self.assertNotIn("m1", self.daemon._in_flight_ids)
            await self.drain_ai_tasks()
        submit.assert_awaited_once_with(
            "https://mock.api/bidipoqo",
            "mock-submit-token",
            "#test_chan",
            "hi there",
        )
        poll.assert_awaited_once_with(
            "https://mock.api/bidipoqo", "mock-submit-token", "bp-1"
        )
        # order: echo line, 2s gap, answer; tag exactly once per line
        self.assertEqual(
            events,
            [
                ("enqueue", "#test_chan", "ai task: hi there"),
                ("sleep", 2.0),
                ("enqueue", "#test_chan", "the answer -- tacitus"),
            ],
        )

    async def test_empty_prompt_consumed_silently_still_acked(self):
        with patch("bouncer.daemon.submit_ai_task", new=AsyncMock()) as submit:
            await self.daemon._handle_ai_command("m2", "#test_chan", "/ai")
            await self.drain_ai_tasks()
        submit.assert_not_awaited()
        self.daemon.api_client.ack.assert_awaited_once_with(["m2"])
        self.daemon.send_queue.enqueue.assert_not_called()

    async def test_submit_failure_posts_echo_gap_failure_still_acked(self):
        with patch(
            "bouncer.daemon.submit_ai_task",
            new=AsyncMock(return_value=(None, "bidipoqo submit failed: HTTP 401")),
        ), patch("bouncer.daemon.asyncio.sleep", new=AsyncMock()) as sleep:
            await self.daemon._handle_ai_command("m3", "#test_chan", "/ai hi")
            await self.drain_ai_tasks()
        self.daemon.api_client.ack.assert_awaited_once_with(["m3"])
        sleep.assert_awaited_once_with(2.0)
        texts = self.enqueued_texts()
        self.assertEqual(texts[0], "ai task: hi")
        self.assertIn("couldn't submit that task", texts[1])
        self.assertIn("HTTP 401", texts[1])
        self.assertTrue(texts[1].endswith(" -- tacitus"))

    async def test_ack_and_failure_post_even_when_submit_raises(self):
        with patch(
            "bouncer.daemon.submit_ai_task",
            new=AsyncMock(side_effect=RuntimeError("boom")),
        ), patch("bouncer.daemon.asyncio.sleep", new=AsyncMock()):
            await self.daemon._handle_ai_command("m4", "#test_chan", "/ai hi")
            await self.drain_ai_tasks()
        self.daemon.api_client.ack.assert_awaited_once_with(["m4"])
        texts = self.enqueued_texts()
        self.assertEqual(texts[0], "ai task: hi")
        self.assertIn("couldn't submit that task", texts[1])
        self.assertIn("boom", texts[1])

    async def test_long_answer_posted_as_capped_tagged_lines(self):
        answer = "word " * 200
        with patch(
            "bouncer.daemon.submit_ai_task",
            new=AsyncMock(return_value=("bp-2", None)),
        ), patch(
            "bouncer.daemon.poll_ai_answer",
            new=AsyncMock(return_value=answer.strip()),
        ), patch("bouncer.daemon.asyncio.sleep", new=AsyncMock()):
            await self.daemon._handle_ai_command("m5", "#test_chan", "/ai long one")
            await self.drain_ai_tasks()
        texts = self.enqueued_texts()
        self.assertEqual(texts[0], "ai task: long one")
        self.assertFalse(texts[0].endswith(" -- tacitus"))
        self.assertGreater(len(texts), 3)
        for line in texts[1:]:
            self.assertLessEqual(len(line), MAX_ANSWER_LINE)
            self.assertTrue(line.endswith(" -- tacitus"))
            self.assertNotIn("-- tacitus -- tacitus", line)


if __name__ == "__main__":
    unittest.main()
