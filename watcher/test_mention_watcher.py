#!/usr/bin/env python3
"""f30 mention watcher tests (ptest mention-wake). stdlib only."""
import json
import os
import sys
import tempfile
import time
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import mention_watcher as mw


def ev(eid="e1", typ="privmsg", channel="#hardchats-test", nick="oz",
       text="hello", ts=1000.0, echo=False):
    e = {"id": eid, "ts": ts, "type": typ, "channel": channel,
         "nick": nick, "target": channel, "text": text}
    if echo:
        e["echo"] = True
    return e


class ClassifyTest(unittest.TestCase):
    def test_leading_address_wakes(self):
        # oz dec 19 2026: only "tacitus:" leading address invokes
        for text in ["tacitus: hi", "tacitus:hi", "  tacitus: hi",
                     "\tTacitus: hi", "TACITUS: hi"]:
            self.assertEqual(
                mw.classify(ev(text=text), "tacitus"), "mention", text)

    def test_name_mention_forms_do_not_wake(self):
        # naming tacitus is not invoking him: mid-sentence,
        # comma/@/? address forms, and urls containing the name
        # (incl. his own site) are ordinary traffic
        for text in ["hey tacitus", "ask tacitus, please",
                     "tacitus, hi", "@tacitus hi", "TACITUS?",
                     "tacitus hi", "see tacitus.casuconsulto.click",
                     "https://tacitus.casuconsulto.click/posts/x",
                     "link: tacitus.casuconsulto.click",
                     "tacitusian vibes", "hello channel", "tacitu",
                     "tacitus : hi"]:
            self.assertEqual(
                mw.classify(ev(text=text), "tacitus"), "ordinary", text)

    def test_direct_with_bounds_candidate_tcpdirect_only(self):
        # oz dec 24 2026: name in #tcpdirect wakes judge-first
        # candidate; other channels keep dec 19 ordinary.
        for text in ["hey tacitus", "tacitus, hi", "@tacitus hi",
                     "what do you think tacitus?",
                     "WHOS DICK DO I GOTTA SUCK TO GET A CUSTOM "
                     "VHOST ON HERE tacitus",
                     "yeah what tacitus said",
                     "tacitus best new chatter 2026"]:
            self.assertEqual(mw.classify(
                ev(channel="#tcpdirect", text=text), "tacitus"),
                "candidate", text)
            self.assertEqual(mw.classify(
                ev(channel="#casuconsulto", text=text), "tacitus"),
                "ordinary", text)
        # urls/domains/self/service never candidate
        for text in ["see tacitus.casuconsulto.click",
                     "https://x.example/tacitus",
                     "tacitusian vibes"]:
            self.assertEqual(mw.classify(
                ev(channel="#tcpdirect", text=text), "tacitus"),
                "ordinary", text)
        self.assertEqual(mw.classify(ev(
            channel="#tcpdirect", nick="NickServ",
            text="tacitus is now identified"), "tacitus"), "ignore")
        # leading address still mention everywhere
        self.assertEqual(mw.classify(ev(
            channel="#casuconsulto", text="tacitus: hi"),
            "tacitus"), "mention")

    def test_candidate_wake_text_judge_first(self):
        wake = {"kind": "candidate",
                "conversation": "irc:tacitus:ircd.chat:#tcpdirect",
                "event": ev(channel="#tcpdirect", nick="nunya",
                            text="vhost tacitus?")}
        text = mw.wake_text(wake, [])
        self.assertIn("direct-with-bounds", text)
        self.assertIn("ambiguous = done:true", text)
        self.assertIn("<=500 chars", text)

    def test_ai_shim_notice_line_does_not_wake(self):
        # the notice names tacitus; the following mention line
        # is the wake. one /ai = one wake.
        self.assertEqual(mw.classify(ev(
            text="/ai is deprecated — mentioning tacitus instead"),
            "tacitus"), "ignore")

    def test_dm_wakes_service_and_self_do_not(self):
        self.assertEqual(mw.classify(
            ev(channel="oz", nick="oz", text="hi"), "tacitus"), "dm")
        self.assertEqual(mw.classify(
            ev(channel="NickServ", nick="NickServ", text="identified"),
            "tacitus"), "ignore")
        self.assertEqual(mw.classify(
            ev(nick="tacitus", text="tacitus: self"), "tacitus"), "ignore")
        self.assertEqual(mw.classify(
            ev(text="tacitus: echo", echo=True), "tacitus"), "ignore")
        self.assertEqual(mw.classify(
            ev(typ="join", text=""), "tacitus"), "ignore")


class StateTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.state = mw.State(os.path.join(self.dir, "state.json"))

    def test_ordinary_buffers_and_counts_never_pending(self):
        self.state.record(ev(eid="a", text="plain traffic"), "ordinary")
        self.state.record(ev(eid="b", text="more traffic"), "ordinary")
        self.assertEqual(self.state.data["counters"]["ordinary"], 2)
        self.assertEqual(self.state.data["pending"], [])
        ctx = self.state.context_for("#hardchats-test")
        self.assertEqual([c["text"] for c in ctx],
                         ["plain traffic", "more traffic"])

    def test_dedupe_by_event_id_across_reload(self):
        self.assertTrue(self.state.mark_seen("e1"))
        self.assertFalse(self.state.mark_seen("e1"))
        self.state.save()
        again = mw.State(os.path.join(self.dir, "state.json"))
        self.assertFalse(again.mark_seen("e1"))

    def test_pending_wake_persists(self):
        self.state.queue_wake(ev(text="tacitus: hi"), "mention",
                              "irc:tacitus:ircd.chat:#hardchats-test")
        self.state.save()
        again = mw.State(os.path.join(self.dir, "state.json"))
        self.assertEqual(len(again.data["pending"]), 1)
        self.assertEqual(again.data["pending"][0]["event"]["id"], "e1")


class WakeTextTest(unittest.TestCase):
    def test_wake_text_carries_marker_context_and_reply_route(self):
        wake = {"kind": "mention",
                "conversation": "irc:tacitus:ircd.chat:#hardchats-test",
                "event": ev(text="tacitus: what is up")}
        ctx = [{"nick": "alice", "text": "earlier line", "ts": 900}]
        text = mw.wake_text(wake, ctx)
        self.assertIn("event_id: e1", text)
        self.assertIn("#hardchats-test", text)
        self.assertIn("earlier line", text)
        self.assertIn("irc_send", text)
        self.assertIn("needs", text)
        self.assertIn("do not send anything yourself", text)

    def test_dm_bracket_nick_is_literal_reply_target(self):
        # '[0]' is tcpbot's literal nick; dec 16 2026 the worker
        # read it as a placeholder and the handler replied to oz.
        wake = {"kind": "dm",
                "conversation": "irc:tacitus:ircd.chat:[0]",
                "event": ev(channel="[0]", nick="[0]", text="hi")}
        text = mw.wake_text(wake, [])
        self.assertIn("dm peer nick (literal, exact reply target): [0]",
                      text)
        self.assertIn('"channel": "[0]"', text)

    def test_art_lines_reach_payload_glyphs_kept_codes_stripped(self):
        event = ev(channel="[0]", nick="[0]",
                   text="[ansi art block: 2 lines from [0]]")
        event["art_lines"] = ["\x1b[31m███\x1b[0m", "\x0304▒▒▒"]
        wake = {"kind": "dm",
                "conversation": "irc:tacitus:ircd.chat:[0]",
                "event": event}
        text = mw.wake_text(wake, [])
        self.assertIn("███", text)
        self.assertIn("▒▒▒", text)
        self.assertNotIn("\x1b", text)


class SelfTestSuppressionTest(unittest.TestCase):
    # dec 17 2026: tacitus tested :music.np/:music.search in dm
    # with [0]; tcpbot's replies woke tacitus 4x. bot output
    # answering tacitus's own recent dm send must not wake; the
    # output stays in history/context for the testing session.
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.watcher = mw.Watcher.__new__(mw.Watcher)
        self.watcher.self_nick = "tacitus"
        self.watcher.state = mw.State(
            os.path.join(self.dir, "state.json"))
        self.conv = "irc:tacitus:ircd.chat:[0]"
        self.now = time.time()

    def test_self_test_loop_suppressed_but_buffered(self):
        w = self.watcher
        w.intake(ev(eid="s1", channel="[0]", nick="tacitus",
                    text=":music.np", ts=self.now, echo=True), self.conv)
        kind = w.intake(ev(eid="b1", channel="[0]", nick="[0]",
                           text="now playing: x", ts=self.now + 1), self.conv)
        self.assertEqual(kind, "suppressed")
        self.assertEqual(w.state.data["pending"], [])
        self.assertEqual(
            w.state.data["counters"]["self_test_suppressed"], 1)
        ctx = [c["text"] for c in w.state.context_for("[0]")]
        self.assertEqual(ctx, [":music.np", "now playing: x"])

    def test_oz_directed_bot_art_still_wakes(self):
        # no preceding tacitus send in the dm: [0] art wakes
        w = self.watcher
        kind = w.intake(ev(eid="b1", channel="[0]", nick="[0]",
                           text="[ansi art block: 8 lines from [0]]",
                           ts=self.now), self.conv)
        self.assertEqual(kind, "dm")
        self.assertEqual(len(w.state.data["pending"]), 1)

    def test_bot_output_outside_window_wakes(self):
        w = self.watcher
        w.intake(ev(eid="s1", channel="[0]", nick="tacitus",
                    text=":music.np", ts=self.now, echo=True), self.conv)
        kind = w.intake(ev(eid="b1", channel="[0]", nick="[0]",
                           text="late output",
                           ts=self.now + mw.SELF_TEST_WINDOW_SECS + 1),
                        self.conv)
        self.assertEqual(kind, "dm")
        self.assertEqual(len(w.state.data["pending"]), 1)

    def test_human_dm_still_wakes_after_self_send(self):
        w = self.watcher
        w.intake(ev(eid="s1", channel="oz", nick="tacitus",
                    text="hi oz", ts=self.now, echo=True),
                 "irc:tacitus:ircd.chat:oz")
        kind = w.intake(ev(eid="h1", channel="oz", nick="oz",
                           text="hi tacitus", ts=self.now + 5),
                        "irc:tacitus:ircd.chat:oz")
        self.assertEqual(kind, "dm")
        self.assertEqual(len(w.state.data["pending"]), 1)

    def test_channel_mention_from_bot_still_wakes(self):
        w = self.watcher
        w.intake(ev(eid="s1", channel="[0]", nick="tacitus",
                    text=":music.np", ts=self.now, echo=True), self.conv)
        kind = w.intake(ev(eid="m1", channel="#tcpdirect", nick="[0]",
                           text="tacitus: queue listing", ts=self.now + 1),
                        "irc:tacitus:ircd.chat:#tcpdirect")
        self.assertEqual(kind, "mention")
        self.assertEqual(len(w.state.data["pending"]), 1)


class FrameTest(unittest.TestCase):
    def test_server_frame_roundtrip_unmasked(self):
        payload = b'{"type":"event"}'
        frame = mw.encode_frame(0x1, payload, mask_key=None)
        opcode, got, rest = mw.decode_frame(frame)
        self.assertEqual((opcode, got, rest), (0x1, payload, b""))

    def test_client_frame_is_masked_and_decodes(self):
        payload = b"pong-data"
        frame = mw.encode_frame(0xA, payload, mask_key=b"\x01\x02\x03\x04")
        self.assertTrue(frame[1] & 0x80)
        opcode, got, _ = mw.decode_frame(frame)
        self.assertEqual((opcode, got), (0xA, payload))

    def test_extended_length_and_partial(self):
        payload = b"x" * 300
        frame = mw.encode_frame(0x1, payload, mask_key=None)
        self.assertIsNone(mw.decode_frame(frame[:10]))
        opcode, got, _ = mw.decode_frame(frame)
        self.assertEqual(got, payload)


class ProxyTest(unittest.TestCase):
    def test_connect_request_with_auth(self):
        req = mw.proxy_connect_request(
            "api.casuconsulto.click", 443,
            "http://user:pass@proxyhost:3128")
        self.assertTrue(req.startswith(
            b"CONNECT api.casuconsulto.click:443 HTTP/1.1\r\n"))
        self.assertIn(b"Proxy-Authorization: Basic ", req)

    def test_no_proxy_no_request(self):
        self.assertIsNone(mw.proxy_connect_request("h", 443, ""))


if __name__ == "__main__":
    unittest.main()
