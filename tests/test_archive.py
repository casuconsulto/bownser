"""Archive index + service tests: importer dedup/offset/partial-line,
history/search queries, KV secondary dedup, auth rejection."""

import json
import os
import shutil
import sqlite3
import tempfile
import threading
import unittest
import urllib.error
import urllib.request
from pathlib import Path
from unittest import mock

from bouncer import archive_index


def ev(i, ts, channel="#tcpdirect", nick="sad", text=None, etype="privmsg", **kw):
    d = {
        "id": f"id-{i}",
        "ts": ts,
        "type": etype,
        "channel": channel,
        "nick": nick,
        "target": channel,
        "text": f"message {i}" if text is None else text,
    }
    d.update(kw)
    return d


class ArchiveTestCase(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.db = str(Path(self.dir) / "archive.db")
        self.conn = archive_index.connect(self.db)

    def tearDown(self):
        self.conn.close()
        shutil.rmtree(self.dir, ignore_errors=True)

    def write_ndjson(self, name, events, trailing=""):
        path = Path(self.dir) / name
        with open(path, "w", encoding="utf-8") as f:
            for e in events:
                f.write(json.dumps(e) + "\n")
            f.write(trailing)
        return path


class TestImporter(ArchiveTestCase):
    def test_names_state_events_never_archived_or_served(self):
        # dec 16 2026 screenshot: names/names_end (empty nick+text)
        # rendered as "unknown" rows via archive history.
        events = [
            ev(1, 1000.0),
            {**ev(2, 1001.0), "type": "names", "nick": "", "text": ""},
            {**ev(3, 1002.0), "type": "names_end", "nick": "", "text": ""},
            {**ev(4, 1003.0), "type": "join", "nick": "tacitus", "text": ""},
        ]
        path = self.write_ndjson("irc-2026-12-01.ndjson", events)
        archive_index.import_file(self.conn, path, use_offset=False)
        hist = archive_index.history(self.conn, "#tcpdirect")
        self.assertEqual([m["type"] for m in hist["messages"]],
                         ["privmsg", "join"])

    def test_import_and_dedup_by_id(self):
        path = self.write_ndjson("irc-2026-12-01.ndjson", [ev(1, 1000.0), ev(2, 1001.0)])
        stats = archive_index.import_file(self.conn, path, use_offset=False)
        self.assertEqual(stats["inserted"], 2)
        stats = archive_index.import_file(self.conn, path, use_offset=False)
        self.assertEqual((stats["inserted"], stats["deduped"]), (0, 2))
        self.assertEqual(archive_index.health(self.conn)["count"], 2)

    def test_offset_incremental_and_partial_line(self):
        path = self.write_ndjson(
            "irc-2026-12-02.ndjson", [ev(1, 1000.0)],
            trailing=json.dumps(ev(2, 1001.0))[:20],  # partial, no newline
        )
        stats = archive_index.import_file(self.conn, path)
        self.assertEqual(stats["inserted"], 1)
        # nothing new complete yet
        self.assertEqual(archive_index.import_file(self.conn, path)["inserted"], 0)
        # complete the partial line + one more
        rest = json.dumps(ev(2, 1001.0))[20:] + "\n" + json.dumps(ev(3, 1002.0)) + "\n"
        with open(path, "a", encoding="utf-8") as f:
            f.write(rest)
        stats = archive_index.import_file(self.conn, path)
        self.assertEqual((stats["inserted"], stats["deduped"]), (2, 0))
        self.assertEqual(archive_index.health(self.conn)["count"], 3)

    def test_invalid_line_skipped_not_wedged(self):
        path = Path(self.dir) / "irc-2026-12-03.ndjson"
        path.write_text(
            json.dumps(ev(1, 1000.0)) + "\nnot json\n" + json.dumps(ev(2, 1001.0)) + "\n"
        )
        stats = archive_index.import_file(self.conn, path)
        self.assertEqual((stats["inserted"], stats["errors"]), (2, 1))
        self.assertEqual(archive_index.import_file(self.conn, path)["inserted"], 0)

    def test_kv_ms_ts_and_secondary_dedup(self):
        # ndjson original: seconds float, daemon id
        archive_index.insert_events(self.conn, [ev(1, 1797034584.018, text="hello world")])
        self.conn.commit()
        # kv copy: ms ts, different id, trimmed/synthesized shape, direction
        kv = {
            "id": "kv-different-id", "ts": 1797034584018.0, "type": "privmsg",
            "channel": "#tcpdirect", "nick": "sad", "text": "hello world",
            "direction": "in",
        }
        path = self.write_ndjson("kv.jsonl", [kv])
        stats = archive_index.import_file(
            self.conn, path, use_offset=False, secondary_dedup=True
        )
        self.assertEqual((stats["inserted"], stats["deduped"]), (0, 1))
        # a genuinely new kv row (own echo, ms ts) does land, echo mapped
        kv2 = dict(kv, id="kv-2", ts=1797034600000.0, text="my own words",
                   nick="oz", direction="out")
        path2 = self.write_ndjson("kv2.jsonl", [kv2])
        stats = archive_index.import_file(
            self.conn, path2, use_offset=False, secondary_dedup=True
        )
        self.assertEqual(stats["inserted"], 1)
        row = self.conn.execute("SELECT ts, echo FROM messages WHERE id='kv-2'").fetchone()
        self.assertAlmostEqual(row["ts"], 1797034600.0)
        self.assertEqual(row["echo"], 1)

    def test_kv_system_text_synthesized_still_dedups(self):
        archive_index.insert_events(
            self.conn, [ev(1, 1797034584.5, etype="join", text="")]
        )
        self.conn.commit()
        kv = {"id": "kv-join", "ts": 1797034584500.0, "type": "join",
              "channel": "#tcpdirect", "nick": "sad", "text": "joined"}
        path = self.write_ndjson("kv.jsonl", [kv])
        stats = archive_index.import_file(
            self.conn, path, use_offset=False, secondary_dedup=True
        )
        self.assertEqual((stats["inserted"], stats["deduped"]), (0, 1))


class TestQueries(ArchiveTestCase):
    def setUp(self):
        super().setUp()
        events = [ev(i, 1000.0 + i, text=f"banana split {i}") for i in range(10)]
        events.append(ev(99, 2000.0, channel="#Other", text="banana elsewhere"))
        events.append(ev(100, 2001.0, channel="someone", text="dm banana", echo=True))
        archive_index.insert_events(self.conn, events)
        self.conn.commit()

    def test_history_latest_ascending_case_insensitive(self):
        out = archive_index.history(self.conn, "#TCPDIRECT", limit=3)
        self.assertEqual([m["text"] for m in out["messages"]],
                         ["banana split 7", "banana split 8", "banana split 9"])
        self.assertTrue(out["has_more"])

    def test_history_before_ts_paging(self):
        page1 = archive_index.history(self.conn, "#tcpdirect", limit=4)
        oldest = page1["messages"][0]["ts"]
        page2 = archive_index.history(self.conn, "#tcpdirect", before_ts=oldest, limit=4)
        self.assertEqual([m["ts"] for m in page2["messages"]],
                         [1002.0, 1003.0, 1004.0, 1005.0])
        self.assertTrue(page2["has_more"])
        page3 = archive_index.history(
            self.conn, "#tcpdirect", before_ts=page2["messages"][0]["ts"], limit=4
        )
        self.assertEqual([m["ts"] for m in page3["messages"]], [1000.0, 1001.0])
        self.assertFalse(page3["has_more"])

    def test_history_limit_clamped(self):
        out = archive_index.history(self.conn, "#tcpdirect", limit=9999)
        self.assertEqual(len(out["messages"]), 10)

    def test_search_newest_first_and_channel_scope(self):
        out = archive_index.search(self.conn, "banana", limit=3)
        self.assertEqual([m["ts"] for m in out["results"]], [2001.0, 2000.0, 1009.0])
        self.assertTrue(out["has_more"])
        scoped = archive_index.search(self.conn, "banana", channel="#other")
        self.assertEqual([m["text"] for m in scoped["results"]], ["banana elsewhere"])
        paged = archive_index.search(self.conn, "banana", before_ts=2000.0, limit=2)
        self.assertEqual([m["ts"] for m in paged["results"]], [1009.0, 1008.0])

    def test_search_escaping(self):
        # fts operators / quotes in q must not error or widen the match
        out = archive_index.search(self.conn, '"banana" OR split')
        self.assertIsInstance(out["results"], list)
        out = archive_index.search(self.conn, "100%_sure")
        self.assertEqual(out["results"], [])

    def test_health(self):
        h = archive_index.health(self.conn)
        self.assertEqual(h["count"], 12)
        self.assertEqual((h["oldest_ts"], h["newest_ts"]), (1000.0, 2001.0))


ART_LINES = [
    "\x0304,01  ██████╗  ",
    "\x02  ██╔══██╗ secretword\x0f",
    "",
    "   ╚██████╔╝   ",
]


def art_summary(**kw):
    d = ev(
        "art", 3000.0, nick="art_bot",
        text="[ansi art block: 4 lines from art_bot]",
        is_art=True, burst_count=4, art_lines=list(ART_LINES),
        art_ids=["id-raw-0", "id-raw-1", "id-raw-2", "id-raw-3"],
    )
    d["id"] = "art-id-raw-0-4"
    d.update(kw)
    return d


class TestArtSummaries(ArchiveTestCase):
    def test_ndjson_import_collapses_and_returns_art_lines(self):
        raw = [
            dict(ev(f"raw-{i}", 3000.0 + i * 0.1, nick="art_bot", text=line),
                 id=f"id-raw-{i}")
            for i, line in enumerate(ART_LINES)
        ]
        path = self.write_ndjson(
            "irc-2026-12-04.ndjson",
            [ev(1, 2999.0, text="before")] + raw + [art_summary(),
                                                    ev(2, 3001.0, text="after")],
        )
        stats = archive_index.import_file(self.conn, path, use_offset=False)
        self.assertEqual(stats["inserted"], 7)
        # history: raw flood collapsed to the summary, verbatim lines
        out = archive_index.history(self.conn, "#tcpdirect")
        self.assertEqual([m["text"] for m in out["messages"]],
                         ["before", "[ansi art block: 4 lines from art_bot]",
                          "after"])
        summary = out["messages"][1]
        self.assertTrue(summary["is_art"])
        self.assertEqual(summary["burst_count"], 4)
        self.assertEqual(summary["art_lines"], ART_LINES)
        self.assertIsNone(out["messages"][0]["art_lines"])
        self.assertFalse(out["messages"][0]["is_art"])
        # re-import from offset 0 re-collapses, flood does not return
        archive_index.import_file(self.conn, path, use_offset=False)
        out = archive_index.history(self.conn, "#tcpdirect")
        self.assertEqual(len(out["messages"]), 3)
        # search: summary text as before, and words inside the art
        by_summary = archive_index.search(self.conn, "ansi art block")
        self.assertEqual([m["id"] for m in by_summary["results"]],
                         ["art-id-raw-0-4"])
        self.assertEqual(by_summary["results"][0]["art_lines"], ART_LINES)
        by_art = archive_index.search(self.conn, "secretword")
        self.assertEqual([m["id"] for m in by_art["results"]],
                         ["art-id-raw-0-4"])
        self.assertEqual(
            archive_index.search(self.conn, "secretword",
                                 channel="#elsewhere")["results"], [])

    def test_old_summary_without_art_lines_degrades_to_null(self):
        old = art_summary()
        del old["art_lines"], old["art_ids"]
        archive_index.insert_events(self.conn, [old, ev(1, 3001.0)])
        self.conn.commit()
        out = archive_index.history(self.conn, "#tcpdirect")
        self.assertTrue(out["messages"][0]["is_art"])
        self.assertEqual(out["messages"][0]["burst_count"], 4)
        self.assertIsNone(out["messages"][0]["art_lines"])
        found = archive_index.search(self.conn, "ansi art block")
        self.assertIsNone(found["results"][0]["art_lines"])

    def test_import_caps_oversized_art_lines(self):
        big = art_summary(art_lines=["█" * 700] * 150, burst_count=150,
                          text="[ansi art block: 150 lines from art_bot]")
        del big["art_ids"]
        archive_index.insert_events(self.conn, [big])
        self.conn.commit()
        lines = archive_index.history(
            self.conn, "#tcpdirect")["messages"][0]["art_lines"]
        self.assertLessEqual(len(lines), 100)
        self.assertTrue(all(len(l) <= 600 for l in lines))
        self.assertLessEqual(sum(len(l) for l in lines), 32_000)

    def test_migration_from_pre_art_schema_backfills_from_raw(self):
        # an archive.db as shipped before the art columns existed
        self.conn.close()
        os.remove(self.db)
        old_conn = sqlite3.connect(self.db)
        old_conn.executescript("""
            CREATE TABLE messages (
                id TEXT PRIMARY KEY, ts REAL NOT NULL,
                channel TEXT NOT NULL DEFAULT '',
                channel_lc TEXT NOT NULL DEFAULT '',
                nick TEXT NOT NULL DEFAULT '', type TEXT NOT NULL DEFAULT '',
                text TEXT NOT NULL DEFAULT '', prefix TEXT NOT NULL DEFAULT '',
                echo INTEGER NOT NULL DEFAULT 0,
                raw TEXT NOT NULL DEFAULT '{}');
            CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
        """)
        old_summary = art_summary()
        del old_summary["art_lines"], old_summary["art_ids"]
        kv_summary = art_summary(id="art-kv-2", ts=3002.0)
        del kv_summary["art_ids"]
        for e in (ev(1, 2999.0, text="plain"), old_summary, kv_summary):
            old_conn.execute(
                "INSERT INTO messages(id, ts, channel, channel_lc, nick,"
                " type, text, raw) VALUES (?,?,?,?,?,?,?,?)",
                (e["id"], e["ts"], e["channel"], e["channel"].lower(),
                 e["nick"], e["type"], e["text"], json.dumps(e)),
            )
        old_conn.commit()
        old_conn.close()

        self.conn = archive_index.connect(self.db)
        cols = {r[1] for r in self.conn.execute("PRAGMA table_info(messages)")}
        self.assertTrue({"is_art", "burst_count", "art_lines"} <= cols)
        out = archive_index.history(self.conn, "#tcpdirect")
        by_id = {m["id"]: m for m in out["messages"]}
        # old summary: flags backfilled from raw, art_lines stays null
        self.assertTrue(by_id["art-id-raw-0-4"]["is_art"])
        self.assertEqual(by_id["art-id-raw-0-4"]["burst_count"], 4)
        self.assertIsNone(by_id["art-id-raw-0-4"]["art_lines"])
        # summary whose raw already carried art_lines gets them back
        self.assertEqual(by_id["art-kv-2"]["art_lines"], ART_LINES)
        self.assertIsNone(by_id["id-1"]["art_lines"])
        # and new summaries store normally on the migrated db
        archive_index.insert_events(self.conn, [art_summary(
            id="art-new-4", ts=3003.0)])
        self.conn.commit()
        found = archive_index.search(self.conn, "secretword")
        self.assertEqual({m["id"] for m in found["results"]},
                         {"art-kv-2", "art-new-4"})


class TestServiceAuth(ArchiveTestCase):
    def test_auth_rejection_and_ok(self):
        summary = art_summary(ts=1001.0)
        del summary["art_ids"]
        archive_index.insert_events(
            self.conn, [ev(1, 1000.0, text="secret banana"), summary])
        self.conn.commit()
        self.conn.close()
        with mock.patch.dict(os.environ, {"ARCHIVE_TOKEN": "test-token-123",
                                          "ARCHIVE_DB": self.db}):
            import importlib
            import archive_service
            importlib.reload(archive_service)
            server = archive_service.make_server(port=0)
            port = server.server_address[1]
            t = threading.Thread(target=server.serve_forever, daemon=True)
            t.start()
            try:
                def get(path, token=None):
                    req = urllib.request.Request(f"http://127.0.0.1:{port}{path}")
                    if token:
                        req.add_header("Authorization", f"Bearer {token}")
                    try:
                        with urllib.request.urlopen(req, timeout=5) as r:
                            return r.status, json.loads(r.read())
                    except urllib.error.HTTPError as e:
                        return e.code, json.loads(e.read())

                self.assertEqual(get("/archive/health")[0], 401)
                self.assertEqual(get("/archive/health", token="wrong")[0], 401)
                code, body = get("/archive/health", token="test-token-123")
                self.assertEqual(code, 200)
                self.assertEqual(body["count"], 2)
                code, body = get("/archive/search?q=banana", token="test-token-123")
                self.assertEqual(body["results"][0]["text"], "secret banana")
                code, body = get("/archive/history?channel=%23tcpdirect",
                                 token="test-token-123")
                self.assertEqual(len(body["messages"]), 2)
                # art summary rides history with its raw lines intact
                self.assertEqual(body["messages"][1]["art_lines"], ART_LINES)
                self.assertTrue(body["messages"][1]["is_art"])
                code, body = get("/archive/search?q=secretword",
                                 token="test-token-123")
                self.assertEqual(body["results"][0]["art_lines"], ART_LINES)
                self.assertEqual(get("/archive/nope", token="test-token-123")[0], 404)
                self.assertEqual(
                    get("/archive/history", token="test-token-123")[0], 400)
            finally:
                server.shutdown()
        # reopen for tearDown
        self.conn = archive_index.connect(self.db)


if __name__ == "__main__":
    unittest.main()


class TestNdjsonFsync(unittest.IsolatedAsyncioTestCase):
    async def test_append_flushes_and_fsyncs(self):
        from bouncer.archiver import NdjsonLogger
        d = tempfile.mkdtemp()
        try:
            logger = NdjsonLogger(log_dir=d)
            with mock.patch("bouncer.archiver.os.fsync") as fsync:
                await logger.log_event({"id": "1", "ts": 1.0, "text": "hi"})
            self.assertEqual(fsync.call_count, 1)
            lines = list(Path(d).glob("irc-*.ndjson"))[0].read_text().strip().splitlines()
            self.assertEqual(json.loads(lines[0])["id"], "1")
        finally:
            shutil.rmtree(d, ignore_errors=True)
