"""Structured predicate search + query builder tests (dec 16 2026)."""

import shutil
import tempfile
import unittest
from pathlib import Path

from bouncer import archive_index
from bouncer.predicate import PredicateError, query, validate


def ev(i, ts, channel="#tcpdirect", nick="sad", text=None, etype="privmsg"):
    return {
        "id": f"id-{i}", "ts": ts, "type": etype, "channel": channel,
        "nick": nick, "target": channel,
        "text": f"message {i}" if text is None else text,
    }


class TestBuilder(unittest.TestCase):
    def test_chain_builds_predicate(self):
        pred = (query().type_in("privmsg", "notice")
                .nick_not_in("oz", "tacitus").word("oz")
                .since(100).until(200).build())
        self.assertEqual(pred, {
            "types": ["privmsg", "notice"],
            "nick_not_in": ["oz", "tacitus"],
            "text_word": "oz", "since_ts": 100.0, "until_ts": 200.0})

    def test_list_accumulates_scalar_overwrites(self):
        pred = (query().type_in("privmsg").type_in(["notice"])
                .contains("a").contains("b").build())
        self.assertEqual(pred["types"], ["privmsg", "notice"])
        self.assertEqual(pred["text_contains"], "b")

    def test_empty_and_unknown_reject(self):
        with self.assertRaises(PredicateError):
            query().build()
        with self.assertRaises(PredicateError):
            validate({"regex": ".*"})
        with self.assertRaises(PredicateError):
            validate({"types": "privmsg"})
        with self.assertRaises(PredicateError):
            validate({"nick_in": ["x"] * 33})
        with self.assertRaises(PredicateError):
            validate({"since_ts": 5, "until_ts": 4})


class TestPredicateSearch(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.conn = archive_index.connect(str(Path(self.dir) / "a.db"))

    def tearDown(self):
        self.conn.close()
        shutil.rmtree(self.dir, ignore_errors=True)

    def seed(self, events):
        archive_index.insert_events(self.conn, events)

    def test_mention_predicate(self):
        self.seed([
            ev(1, 100, nick="alice", text="hey oz hi"),
            ev(2, 101, nick="oz", text="oz talking"),
            ev(3, 102, nick="bob", text="ozmos is a word"),
            ev(4, 103, nick="carol", channel="#other", text="OZ! ping"),
            ev(5, 104, nick="dave", etype="join", text="oz joined"),
        ])
        pred = (query().type_in("privmsg", "notice")
                .nick_not_in("oz", "tacitus").word("oz").build())
        rows = archive_index.search_predicate(self.conn, pred)["results"]
        self.assertEqual([r["nick"] for r in rows], ["carol", "alice"])

    def test_join_flood_does_not_eat_page(self):
        events = [ev(0, 100, nick="alice", text="oz mention")]
        events += [ev(i, 100 + i, nick="oz", etype="join",
                      text="oz joined") for i in range(1, 200)]
        self.seed(events)
        pred = query().type_in("privmsg").word("oz").build()
        page = archive_index.search_predicate(self.conn, pred, limit=10)
        self.assertEqual(len(page["results"]), 1)
        self.assertFalse(page["has_more"])

    def test_pagination_with_predicate(self):
        self.seed([ev(i, 100 + i, nick="alice", text=f"oz {i}")
                   for i in range(5)])
        pred = query().word("oz").build()
        p1 = archive_index.search_predicate(self.conn, pred, limit=2)
        self.assertTrue(p1["has_more"])
        cursor = p1["results"][-1]["ts"]
        p2 = archive_index.search_predicate(
            self.conn, pred, before_ts=cursor, limit=2)
        self.assertEqual([r["ts"] for r in p2["results"]], [102, 101])

    def test_combos_and_scope(self):
        self.seed([
            ev(1, 100, nick="Alice", text="banana split"),
            ev(2, 101, nick="bob", text="banana bread"),
            ev(3, 102, nick="alice", channel="#other", text="banana"),
        ])
        pred = (query().nick_in("alice").contains("BANANA")
                .channel_in("#tcpdirect").since(100).until(101).build())
        rows = archive_index.search_predicate(self.conn, pred)["results"]
        self.assertEqual(len(rows), 1)
        # caller scope ANDs with predicate channels
        rows = archive_index.search_predicate(
            self.conn, {"text_contains": "banana"},
            channel="#other")["results"]
        self.assertEqual(len(rows), 1)

    def test_injection_inert(self):
        self.seed([ev(1, 100, text="hello")])
        for pred in ({"text_contains": "' OR 1=1 --"},
                     {"nick_in": ["x') OR ('1'='1"]},
                     {"types": ["privmsg') OR 1=1 --"]},
                     {"text_word": ".*"}):
            rows = archive_index.search_predicate(
                self.conn, pred)["results"]
            self.assertEqual(rows, [], pred)
        self.assertEqual(archive_index.health(self.conn)["count"], 1)

    def test_builder_round_trip(self):
        self.seed([ev(1, 100, nick="alice", text="hey oz")])
        pred = query().type_in("privmsg").word("oz").build()
        rows = archive_index.search_predicate(self.conn, pred)["results"]
        self.assertEqual(len(rows), 1)


if __name__ == "__main__":
    unittest.main()
