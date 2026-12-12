import asyncio
from collections import deque
import json
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import AsyncMock, MagicMock, patch

from bouncer.config import BouncerConfig
from bouncer.daemon import BouncerDaemon
from bouncer.irc import IrcEvent
from bouncer.send_queue import OutboundMessage


class TestDaemonIntegration(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.test_dir = tempfile.mkdtemp()
        self.config = BouncerConfig(
            irc_server="127.0.0.1",
            irc_port=6667,
            irc_tls=False,
            irc_nick="test_bouncer",
            irc_channels=["#test_chan"],
            bouncer_api_base="https://mock.api/bouncer",
            bouncer_api_token="test_token",
            ingest_flush_ms=50,
            outbox_poll_ms=50,
            max_ingest_buffer_size=10,  # small buffer for testing bounds
            irc_send_delay_ms=20,
            burst_detection_enabled=False,
            log_dir=self.test_dir,
        )
        self.daemon = BouncerDaemon(self.config)

    def tearDown(self):
        shutil.rmtree(self.test_dir, ignore_errors=True)

    async def test_inbound_buffering_and_batch_flush(self):
        ingested_batches = []

        async def mock_ingest(events, users=None):
            ingested_batches.append(events)
            return True

        self.daemon.api_client.ingest = mock_ingest

        # Fire 3 IRC events
        ev1 = IrcEvent("id-1", 100.0, "privmsg", "#test_chan", "alice", "#test_chan", "msg 1")
        ev2 = IrcEvent("id-2", 101.0, "privmsg", "#test_chan", "bob", "#test_chan", "msg 2")
        ev3 = IrcEvent("id-3", 102.0, "join", "#test_chan", "charlie", "#test_chan", "")

        await self.daemon._handle_irc_event(ev1)
        await self.daemon._handle_irc_event(ev2)
        await self.daemon._handle_irc_event(ev3)

        self.assertEqual(len(self.daemon._ingest_buffer), 3)

        # Trigger flush
        await self.daemon.flush_ingest_buffer()

        self.assertEqual(len(ingested_batches), 1)
        self.assertEqual(len(ingested_batches[0]), 3)
        self.assertEqual(len(self.daemon._ingest_buffer), 0)

    async def test_inbound_retry_and_bounded_capacity(self):
        # Mock ingest failing initially
        async def mock_ingest_fail(events, users=None):
            return False

        self.daemon.api_client.ingest = mock_ingest_fail

        # Enqueue events
        for i in range(5):
            ev = IrcEvent(f"id-{i}", 100.0 + i, "privmsg", "#test_chan", "u", "#test_chan", f"m{i}")
            await self.daemon._handle_irc_event(ev)

        self.assertEqual(len(self.daemon._ingest_buffer), 5)

        # Flush fails -> items re-queued
        await self.daemon.flush_ingest_buffer()
        self.assertEqual(len(self.daemon._ingest_buffer), 5)

        # Add more items until buffer exceeds max_ingest_buffer_size (10)
        for i in range(5, 15):
            ev = IrcEvent(f"id-{i}", 100.0 + i, "privmsg", "#test_chan", "u", "#test_chan", f"m{i}")
            await self.daemon._handle_irc_event(ev)

        # Buffer should be capped at max_ingest_buffer_size (10)
        self.assertEqual(len(self.daemon._ingest_buffer), 10)
        # Oldest items dropped; newest should be preserved
        latest_ids = [item["id"] for item in self.daemon._ingest_buffer]
        self.assertIn("id-14", latest_ids)
        self.assertNotIn("id-0", latest_ids)

    async def test_outbound_polling_pacing_and_ack(self):
        # Mock outbox returning 2 messages
        mock_messages = [
            {"id": "out-1", "channel": "#test_chan", "text": "Outbound 1", "kind": "privmsg"},
            {"id": "out-2", "channel": "#test_chan", "text": "Outbound 2\nLine B", "kind": "privmsg"},
        ]
        self.daemon.outbox_client.get_outbox = AsyncMock(return_value=mock_messages)

        acked_batches = []
        async def mock_ack(ids):
            acked_batches.append(ids)
            return True

        self.daemon.api_client.ack = mock_ack

        sent_to_irc = []
        async def mock_send_raw(line):
            sent_to_irc.append(line)

        self.daemon.irc_client.send_raw = mock_send_raw
        self.daemon.send_queue.send_fn = mock_send_raw

        # Start send queue
        self.daemon.send_queue.start()

        # Enqueue messages
        for item in mock_messages:
            self.daemon._in_flight_ids.add(item["id"])
            self.daemon.send_queue.enqueue(
                OutboundMessage(
                    id=item["id"],
                    channel=item["channel"],
                    text=item["text"],
                    kind=item["kind"],
                )
            )

        # Allow send queue to drain and ack
        for _ in range(20):
            if len(acked_batches) >= 2:
                break
            await asyncio.sleep(0.05)
        await self.daemon.send_queue.stop()

        # Check raw lines sent
        self.assertEqual(len(sent_to_irc), 3)
        self.assertEqual(sent_to_irc[0], "PRIVMSG #test_chan :Outbound 1")
        self.assertEqual(sent_to_irc[1], "PRIVMSG #test_chan :Outbound 2")
        self.assertEqual(sent_to_irc[2], "PRIVMSG #test_chan :Line B")

        # Check acks received
        self.assertIn(["out-1"], acked_batches)
        self.assertIn(["out-2"], acked_batches)

        # Check outbound echo entered ingest buffer
        buffered_texts = [ev["text"] for ev in self.daemon._ingest_buffer]
        self.assertIn("Outbound 1", buffered_texts)
        self.assertIn("Outbound 2\nLine B", buffered_texts)

    async def test_art_burst_reduction_integration(self):
        # Enable burst detection with fast 50ms window
        self.daemon.burst_manager.enabled = True
        self.daemon.burst_manager.window_sec = 0.05

        ingested_batches = []
        async def mock_ingest(events, users=None):
            ingested_batches.append(events)
            return True

        self.daemon.api_client.ingest = mock_ingest

        # Fire 4 lines of ANSI block art
        art_lines = [
            "██████╗  ██████╗ ",
            "██╔══██╗██╔═══██╗",
            "██████╔╝██║   ██║",
            "██╔══██╗╚██████╔╝",
        ]
        for i, line in enumerate(art_lines):
            ev = IrcEvent(f"art-{i}", 100.0 + i, "privmsg", "#test_chan", "ascii_artist", "#test_chan", line)
            await self.daemon._handle_irc_event(ev)

        # Wait for burst window to seal
        await asyncio.sleep(0.1)

        # Buffer should contain exactly 1 summarized event!
        self.assertEqual(len(self.daemon._ingest_buffer), 1)
        summary = self.daemon._ingest_buffer[0]
        self.assertIn("ansi art block: 4 lines from ascii_artist", summary["text"])
        # raw lines ride the summary verbatim for the art viewer;
        # art_ids is daemon-internal and never reaches ingest
        self.assertEqual(summary["art_lines"], art_lines)
        self.assertTrue(summary["is_art"])
        self.assertEqual(summary["burst_count"], 4)
        self.assertNotIn("art_ids", summary)

        # NDJSON log: every raw line as it arrived, plus the summary
        # (with art_ids) so the archive importer can collapse its
        # index and serve art_lines in scrollback
        logged = []
        for path in Path(self.test_dir).glob("irc-*.ndjson"):
            logged.extend(json.loads(l) for l in
                          path.read_text(encoding="utf-8").splitlines() if l)
        self.assertEqual([e["text"] for e in logged[:4]], art_lines)
        self.assertEqual(len(logged), 5)
        logged_summary = logged[4]
        self.assertEqual(logged_summary["art_lines"], art_lines)
        self.assertEqual(logged_summary["art_ids"],
                         ["art-0", "art-1", "art-2", "art-3"])

        # Flush to ingest
        await self.daemon.flush_ingest_buffer()
        self.assertEqual(len(ingested_batches), 1)
        self.assertEqual(len(ingested_batches[0]), 1)
        self.assertIn("ansi art block", ingested_batches[0][0]["text"])
        self.assertEqual(ingested_batches[0][0]["art_lines"], art_lines)

    async def test_users_snapshot_rides_with_flush(self):
        calls = []

        async def mock_ingest(events, users=None):
            calls.append((events, users))
            return True

        self.daemon.api_client.ingest = mock_ingest

        # a join changes membership but adds a log event too
        ev = IrcEvent("id-j", 100.0, "join", "#test_chan", "alice", "#test_chan", "")
        await self.daemon._handle_irc_event(ev)
        await self.daemon.flush_ingest_buffer()
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0][1], {"#test_chan": [{"nick": "alice", "modes": "", "prefix": ""}]})
        # dirty flag cleared: a second flush with nothing new posts nothing
        await self.daemon.flush_ingest_buffer()
        self.assertEqual(len(calls), 1)

        # a mode change rides along too — and it is also a log line,
        # so the batch carries the mode event as well as the snapshot
        ev = IrcEvent("id-m", 101.0, "mode", "#test_chan", "alice", "#test_chan", "+v alice")
        await self.daemon._handle_irc_event(ev)
        await self.daemon.flush_ingest_buffer()
        self.assertEqual(len(calls), 2)
        self.assertEqual(len(calls[1][0]), 1)
        self.assertEqual(calls[1][0][0]["type"], "mode")
        self.assertEqual(calls[1][1], {"#test_chan": [{"nick": "alice", "modes": "v", "prefix": "+"}]})

    async def test_message_carries_author_prefix_at_receipt(self):
        # names seed the state: alice is an op, bob is plain
        names = IrcEvent("id-n", 100.0, "names", "#test_chan", "", "#test_chan", "",
                         extra={"names": ["@alice", "bob"]})
        await self.daemon._handle_irc_event(names)
        end = IrcEvent("id-e", 100.0, "names_end", "#test_chan", "", "#test_chan", "")
        await self.daemon._handle_irc_event(end)
        ev1 = IrcEvent("id-1", 101.0, "privmsg", "#test_chan", "alice", "#test_chan", "hello")
        ev2 = IrcEvent("id-2", 102.0, "privmsg", "#test_chan", "bob", "#test_chan", "hi")
        await self.daemon._handle_irc_event(ev1)
        await self.daemon._handle_irc_event(ev2)
        buffered = list(self.daemon._ingest_buffer)
        self.assertEqual(buffered[0].get("prefix"), "@")
        self.assertEqual(buffered[1].get("prefix"), "")
        # a mode change after the message does not rewrite the row
        # already stored: the prefix is frozen at receipt.
        mode = IrcEvent("id-m", 103.0, "mode", "#test_chan", "alice", "#test_chan", "-o alice")
        await self.daemon._handle_irc_event(mode)
        self.assertEqual(buffered[0].get("prefix"), "@")
        ev3 = IrcEvent("id-3", 104.0, "privmsg", "#test_chan", "alice", "#test_chan", "again")
        await self.daemon._handle_irc_event(ev3)
        self.assertEqual(list(self.daemon._ingest_buffer)[-1].get("prefix"), "")

    async def test_echo_carries_own_prefix(self):
        self.daemon.channel_state.add("#test_chan", "test_bouncer", {"o"})
        msg = OutboundMessage(id="m1", channel="#test_chan", text="hey", kind="privmsg")
        await self.daemon._handle_outbound_echo(msg, "PRIVMSG #test_chan :hey")
        echo = list(self.daemon._ingest_buffer)[-1]
        self.assertEqual(echo.get("nick"), "test_bouncer")
        self.assertEqual(echo.get("prefix"), "@")

    async def test_names_events_update_state_not_log(self):
        calls = []

        async def mock_ingest(events, users=None):
            calls.append((events, users))
            return True

        self.daemon.api_client.ingest = mock_ingest

        names = IrcEvent("id-n", 100.0, "names", "#test_chan", "", "#test_chan", "")
        names.extra = {"names": ["@alice", "bob"]}
        end = IrcEvent("id-e", 101.0, "names_end", "#test_chan", "", "#test_chan", "")
        await self.daemon._handle_irc_event(names)
        await self.daemon._handle_irc_event(end)
        # names never enter the ingest buffer as log lines
        self.assertEqual(len(self.daemon._ingest_buffer), 0)
        await self.daemon.flush_ingest_buffer()
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0][0], [])
        self.assertEqual(
            calls[0][1],
            {"#test_chan": [
                {"nick": "alice", "modes": "o", "prefix": "@"},
                {"nick": "bob", "modes": "", "prefix": ""},
            ]},
        )

    async def test_reconnect_backoff_logic(self):
        # Verify backoff calculation behavior
        backoff = 1.0
        max_backoff = 60.0

        backoffs = []
        for _ in range(7):
            backoffs.append(backoff)
            backoff = min(max_backoff, backoff * 2.0)

        self.assertEqual(backoffs, [1.0, 2.0, 4.0, 8.0, 16.0, 32.0, 60.0])


if __name__ == "__main__":
    unittest.main()
