import shutil
import tempfile
import unittest

from bouncer.config import BouncerConfig
from bouncer.daemon import BouncerDaemon
from bouncer.irc import IrcEvent
from bouncer.send_queue import OutboundMessage


class TestDmConversation(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.test_dir = tempfile.mkdtemp()
        self.config = BouncerConfig(
            irc_server="127.0.0.1",
            irc_port=6667,
            irc_tls=False,
            irc_nick="test_bouncer",
            irc_channels=["#test_chan"],
            bouncer_api_base="https://mock.api/bouncer",
            bouncer_api_token="test-token",
            ingest_flush_ms=50,
            outbox_poll_ms=50,
            max_ingest_buffer_size=10,
            irc_send_delay_ms=20,
            burst_detection_enabled=False,
            log_dir=self.test_dir,
        )
        self.daemon = BouncerDaemon(self.config)

    def tearDown(self):
        shutil.rmtree(self.test_dir, ignore_errors=True)

    async def test_inbound_dm_privmsg_tagged_with_sender(self):
        # a direct privmsg arrives with no channel; the daemon tags the
        # conversation with the sender's nick so ingest stores it under
        # that conversation instead of the api dropping it for having
        # no channel.
        ev = IrcEvent("id-dm", 100.0, "privmsg", "", "alice", "test_bouncer", "hello")
        await self.daemon._handle_irc_event(ev)
        self.assertEqual(len(self.daemon._ingest_buffer), 1)
        stored = self.daemon._ingest_buffer[0]
        self.assertEqual(stored["channel"], "alice")
        self.assertEqual(stored["nick"], "alice")
        self.assertEqual(stored["text"], "hello")

    async def test_inbound_dm_action_tagged_with_sender(self):
        ev = IrcEvent("id-dm-act", 100.0, "action", "", "bob", "test_bouncer", "waves")
        await self.daemon._handle_irc_event(ev)
        stored = self.daemon._ingest_buffer[0]
        self.assertEqual(stored["channel"], "bob")
        self.assertEqual(stored["type"], "action")

    async def test_channel_privmsg_untouched(self):
        ev = IrcEvent("id-chan", 100.0, "privmsg", "#test_chan", "alice", "#test_chan", "hi all")
        await self.daemon._handle_irc_event(ev)
        stored = self.daemon._ingest_buffer[0]
        self.assertEqual(stored["channel"], "#test_chan")

    async def test_notice_dm_not_tagged(self):
        # a notice dm (nickserv and friends) stays channel-less and is
        # dropped downstream, as before — otherwise every service
        # notice would open a conversation.
        ev = IrcEvent("id-notice", 100.0, "notice", "", "NickServ", "test_bouncer", "you are identified")
        await self.daemon._handle_irc_event(ev)
        stored = self.daemon._ingest_buffer[0]
        self.assertEqual(stored["channel"], "")

    async def test_outbound_dm_echo_keeps_nick_channel(self):
        # your own dm already carries the nick as its channel through
        # the echo path — no daemon change needed there, lock it in.
        msg = OutboundMessage(id="m1", channel="alice", text="hi back", kind="privmsg")
        await self.daemon._handle_outbound_echo(msg, "PRIVMSG alice :hi back")
        self.assertEqual(len(self.daemon._ingest_buffer), 1)
        stored = self.daemon._ingest_buffer[0]
        self.assertEqual(stored["channel"], "alice")
        self.assertEqual(stored["type"], "privmsg")


if __name__ == "__main__":
    unittest.main()
