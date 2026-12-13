import asyncio
import copy
import json
import tempfile
import time
from pathlib import Path
import unittest

from bouncer.burst import (
    ART_LINES_MAX_LINES,
    ART_LINES_MAX_LINE_CHARS,
    ART_LINES_MAX_TOTAL_CHARS,
    BurstManager,
    cap_art_lines,
)


class TestBurstManager(unittest.IsolatedAsyncioTestCase):
    async def test_normal_chat_burst(self):
        emitted = []

        async def mock_emit(events):
            emitted.extend(events)

        # 50ms burst window for fast test execution
        manager = BurstManager(emit_fn=mock_emit, window_sec=0.05, enabled=True)

        ev1 = {"id": "1", "type": "privmsg", "channel": "#chan", "nick": "alice", "text": "hello"}
        ev2 = {"id": "2", "type": "privmsg", "channel": "#chan", "nick": "alice", "text": "how are you?"}

        await manager.ingest_event(ev1)
        await manager.ingest_event(ev2)

        # Not yet emitted before window expires
        self.assertEqual(len(emitted), 0)

        # Wait for burst window to seal
        await asyncio.sleep(0.1)

        # Both normal messages emitted
        self.assertEqual(len(emitted), 2)
        self.assertEqual(emitted[0]["id"], "1")
        self.assertEqual(emitted[1]["id"], "2")

    async def test_art_burst_collapses_to_summary(self):
        emitted = []

        async def mock_emit(events):
            emitted.extend(events)

        manager = BurstManager(emit_fn=mock_emit, window_sec=0.05, enabled=True)

        art_lines = [
            "  /\\_/\\  ",
            " ( o.o ) ",
            "  > ^ <  ",
        ]
        for i, line in enumerate(art_lines):
            ev = {
                "id": f"art-{i}",
                "type": "privmsg",
                "channel": "#chan",
                "nick": "art_bot",
                "text": line,
                "ts": 1000.0 + i,
            }
            await manager.ingest_event(ev)

        # Wait for burst window to seal
        await asyncio.sleep(0.1)

        # Should be reduced to exactly 1 summary event!
        self.assertEqual(len(emitted), 1)
        summary = emitted[0]
        self.assertTrue(summary.get("is_art"))
        self.assertEqual(summary.get("burst_count"), 3)
        self.assertEqual(summary.get("nick"), "art_bot")
        self.assertEqual(summary.get("channel"), "#chan")
        self.assertIn("ansi art block: 3 lines from art_bot", summary.get("text", ""))

    async def test_art_summary_carries_raw_lines_verbatim(self):
        emitted = []

        async def mock_emit(events):
            emitted.extend(events)

        manager = BurstManager(emit_fn=mock_emit, window_sec=0.05, enabled=True)

        # mirc color/bold codes, leading spaces, a blank line, and
        # trailing spaces must all survive exactly as received
        art_lines = [
            "\x0304,01  ██████╗  ",
            "\x02  ██╔══██╗\x0f",
            "",
            "   ╚██████╔╝   ",
        ]
        for i, line in enumerate(art_lines):
            await manager.ingest_event({
                "id": f"raw-{i}", "type": "privmsg", "channel": "#chan",
                "nick": "art_bot", "text": line, "ts": 1000.0 + i,
            })
        await asyncio.sleep(0.1)

        self.assertEqual(len(emitted), 1)
        summary = emitted[0]
        self.assertTrue(summary.get("is_art"))
        self.assertEqual(summary.get("burst_count"), 4)
        self.assertEqual(summary.get("art_lines"), art_lines)
        self.assertEqual(summary.get("art_ids"),
                         ["raw-0", "raw-1", "raw-2", "raw-3"])
        self.assertIn("ansi art block: 4 lines from art_bot",
                      summary.get("text", ""))

    async def test_single_line_art_has_no_art_lines(self):
        emitted = []

        async def mock_emit(events):
            emitted.extend(events)

        manager = BurstManager(emit_fn=mock_emit, window_sec=0.05, enabled=True)
        await manager.ingest_event({
            "id": "one", "type": "privmsg", "channel": "#chan",
            "nick": "art_bot", "text": "██████╗", "ts": 1000.0,
        })
        await asyncio.sleep(0.1)

        self.assertEqual(len(emitted), 1)
        self.assertTrue(emitted[0].get("is_art"))
        self.assertNotIn("art_lines", emitted[0])
        self.assertEqual(emitted[0]["text"], "██████╗")

    async def test_huge_art_burst_caps_lines_but_not_count(self):
        emitted = []

        async def mock_emit(events):
            emitted.extend(events)

        # max_burst_size above the art_lines line cap, so one summary
        # has to absorb more lines than art_lines may carry
        manager = BurstManager(emit_fn=mock_emit, window_sec=0.05,
                               enabled=True, max_burst_size=500)
        n = ART_LINES_MAX_LINES + 50
        for i in range(n):
            await manager.ingest_event({
                "id": f"big-{i}", "type": "privmsg", "channel": "#chan",
                "nick": "art_bot", "text": "█" * 700, "ts": 1000.0 + i,
            })
        await asyncio.sleep(0.1)

        self.assertEqual(len(emitted), 1)
        summary = emitted[0]
        self.assertEqual(summary.get("burst_count"), n)
        lines = summary.get("art_lines")
        self.assertLessEqual(len(lines), ART_LINES_MAX_LINES)
        self.assertTrue(all(len(l) <= ART_LINES_MAX_LINE_CHARS for l in lines))
        self.assertLessEqual(sum(len(l) for l in lines),
                             ART_LINES_MAX_TOTAL_CHARS)

    def test_cap_art_lines_truncates_at_total_budget(self):
        lines = ["x" * 600] * 100
        capped = cap_art_lines(lines)
        self.assertEqual(sum(len(l) for l in capped),
                         ART_LINES_MAX_TOTAL_CHARS)
        # verbatim under the caps, blank lines included
        self.assertEqual(cap_art_lines(["  a", "", "\x0304b  "]),
                         ["  a", "", "\x0304b  "])

    async def test_non_chat_events_pass_through_immediately(self):
        emitted = []

        async def mock_emit(events):
            emitted.extend(events)

        manager = BurstManager(emit_fn=mock_emit, window_sec=0.5, enabled=True)

        join_ev = {"id": "j1", "type": "join", "channel": "#chan", "nick": "bob", "text": ""}
        await manager.ingest_event(join_ev)

        # Emitted immediately without waiting for any burst window
        self.assertEqual(len(emitted), 1)
        self.assertEqual(emitted[0]["id"], "j1")

    async def test_flush_all_on_shutdown(self):
        emitted = []

        async def mock_emit(events):
            emitted.extend(events)

        manager = BurstManager(emit_fn=mock_emit, window_sec=5.0, enabled=True)

        ev = {"id": "1", "type": "privmsg", "channel": "#chan", "nick": "charlie", "text": "hey"}
        await manager.ingest_event(ev)

        self.assertEqual(len(emitted), 0)

        # Force immediate flush (e.g. during daemon shutdown)
        await manager.flush_all()

        self.assertEqual(len(emitted), 1)
        self.assertEqual(emitted[0]["id"], "1")


SHADOW_G_ROWS = ["g" * 27, "g" * 27, "g", "g", "g" * 27, "g" * 27,
                 " g", " g", " g", " g", "g" * 27, "g" * 27]
SHADOW_CHAT = [
    "that deploy finally went through",
    "nice, did the token verify live?",
    "yep, and the badge shows on canonical",
    "cool, i will poke at it after lunch",
]


class TestBurstShadowIntegration(unittest.IsolatedAsyncioTestCase):
    async def _run_burst(self, manager, lines):
        emitted = []

        async def emit(events):
            emitted.extend(copy.deepcopy(events))

        manager.emit_fn = emit
        for i, line in enumerate(lines):
            await manager.ingest_event({
                "id": str(i),
                "type": "privmsg",
                "channel": "#chan",
                "nick": "alice",
                "text": line,
                "ts": 1000.0 + i,
            })
        await asyncio.sleep(0.3)
        return emitted

    async def test_shadow_does_not_change_emitted_events(self):
        with tempfile.TemporaryDirectory() as td:
            plain = BurstManager(
                emit_fn=lambda events: asyncio.sleep(0),
                window_sec=0.02,
                shadow_enabled=False,
            )
            shadow = BurstManager(
                emit_fn=lambda events: asyncio.sleep(0),
                window_sec=0.02,
                shadow_enabled=True,
                shadow_log_path=str(Path(td) / "shadow.ndjson"),
                shadow_scorer=lambda lines: 0.99,
            )
            self.assertEqual(
                await self._run_burst(plain, SHADOW_CHAT),
                await self._run_burst(shadow, SHADOW_CHAT),
            )
            record = json.loads(
                (Path(td) / "shadow.ndjson").read_text(encoding="utf-8")
            )
            self.assertFalse(record["rule_is_art"])
            self.assertTrue(record["model_is_art"])
            self.assertFalse(record["agree"])
            self.assertEqual(record["lines"], SHADOW_CHAT)

    async def test_shadow_failure_fails_open_to_rules(self):
        def explode(lines):
            raise RuntimeError("model broke")

        manager = BurstManager(
            emit_fn=lambda events: asyncio.sleep(0),
            window_sec=0.02,
            shadow_enabled=True,
            shadow_scorer=explode,
        )
        emitted = await self._run_burst(manager, SHADOW_G_ROWS)
        self.assertEqual(len(emitted), 1)
        self.assertTrue(emitted[0]["is_art"])
        self.assertEqual(emitted[0]["art_reason"], "repeated_char_art")



if __name__ == "__main__":
    unittest.main()
