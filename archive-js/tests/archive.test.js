// bun:test port of tests/test_archive.py + tests/test_predicate.py
// (archive index/service/predicate parts; archiver fsync stays python).
import { describe, test, expect, beforeEach, afterEach } from "bun:test";
import { mkdtempSync, rmSync, writeFileSync, appendFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { Database } from "bun:sqlite";
import * as archiveIndex from "../archive_index.js";
import { PredicateError, query, validate } from "../predicate.js";

function ev(i, ts, { channel = "#tcpdirect", nick = "sad", text = null,
                     type = "privmsg", ...kw } = {}) {
  return { id: `id-${i}`, ts, type, channel, nick, target: channel,
           text: text === null ? `message ${i}` : text, ...kw };
}

let dir, dbPath, db;
beforeEach(() => {
  dir = mkdtempSync(join(tmpdir(), "archive-js-"));
  dbPath = join(dir, "archive.db");
  db = archiveIndex.connect(dbPath);
});
afterEach(() => { db.close(); rmSync(dir, { recursive: true, force: true }); });

function writeNdjson(name, events, trailing = "") {
  const path = join(dir, name);
  writeFileSync(path, events.map((e) => JSON.stringify(e) + "\n").join("") + trailing);
  return path;
}

describe("importer", () => {
  test("names state events never archived or served", () => {
    const events = [ev(1, 1000),
      { ...ev(2, 1001), type: "names", nick: "", text: "" },
      { ...ev(3, 1002), type: "names_end", nick: "", text: "" },
      { ...ev(4, 1003), type: "join", nick: "tacitus", text: "" }];
    archiveIndex.importFile(db, writeNdjson("irc-2026-12-01.ndjson", events),
      { useOffset: false });
    const hist = archiveIndex.history(db, "#tcpdirect");
    expect(hist.messages.map((m) => m.type)).toEqual(["privmsg", "join"]);
  });

  test("import and dedup by id", () => {
    const path = writeNdjson("irc-2026-12-01.ndjson", [ev(1, 1000), ev(2, 1001)]);
    expect(archiveIndex.importFile(db, path, { useOffset: false }).inserted).toBe(2);
    const stats = archiveIndex.importFile(db, path, { useOffset: false });
    expect([stats.inserted, stats.deduped]).toEqual([0, 2]);
    expect(archiveIndex.health(db).count).toBe(2);
  });

  test("offset incremental and partial line", () => {
    const path = writeNdjson("irc-2026-12-02.ndjson", [ev(1, 1000)],
      JSON.stringify(ev(2, 1001)).slice(0, 20));
    expect(archiveIndex.importFile(db, path).inserted).toBe(1);
    expect(archiveIndex.importFile(db, path).inserted).toBe(0);
    appendFileSync(path, JSON.stringify(ev(2, 1001)).slice(20) + "\n" +
      JSON.stringify(ev(3, 1002)) + "\n");
    const stats = archiveIndex.importFile(db, path);
    expect([stats.inserted, stats.deduped]).toEqual([2, 0]);
    expect(archiveIndex.health(db).count).toBe(3);
  });

  test("invalid line skipped not wedged", () => {
    const path = join(dir, "irc-2026-12-03.ndjson");
    writeFileSync(path, JSON.stringify(ev(1, 1000)) + "\nnot json\n" +
      JSON.stringify(ev(2, 1001)) + "\n");
    const stats = archiveIndex.importFile(db, path);
    expect([stats.inserted, stats.errors]).toEqual([2, 1]);
    expect(archiveIndex.importFile(db, path).inserted).toBe(0);
  });

  test("kv ms ts and secondary dedup", () => {
    archiveIndex.insertEvents(db, [ev(1, 1797034584.018, { text: "hello world" })]);
    const kv = { id: "kv-different-id", ts: 1797034584018.0, type: "privmsg",
      channel: "#tcpdirect", nick: "sad", text: "hello world", direction: "in" };
    let stats = archiveIndex.importFile(db, writeNdjson("kv.jsonl", [kv]),
      { useOffset: false, secondaryDedup: true });
    expect([stats.inserted, stats.deduped]).toEqual([0, 1]);
    const kv2 = { ...kv, id: "kv-2", ts: 1797034600000.0,
      text: "my own words", nick: "oz", direction: "out" };
    stats = archiveIndex.importFile(db, writeNdjson("kv2.jsonl", [kv2]),
      { useOffset: false, secondaryDedup: true });
    expect(stats.inserted).toBe(1);
    const row = db.query("SELECT ts, echo FROM messages WHERE id='kv-2'").get();
    expect(row.ts).toBeCloseTo(1797034600.0);
    expect(row.echo).toBe(1);
  });

  test("kv system text synthesized still dedups", () => {
    archiveIndex.insertEvents(db, [ev(1, 1797034584.5, { type: "join", text: "" })]);
    const kv = { id: "kv-join", ts: 1797034584500.0, type: "join",
      channel: "#tcpdirect", nick: "sad", text: "joined" };
    const stats = archiveIndex.importFile(db, writeNdjson("kv.jsonl", [kv]),
      { useOffset: false, secondaryDedup: true });
    expect([stats.inserted, stats.deduped]).toEqual([0, 1]);
  });
});

describe("queries", () => {
  beforeEach(() => {
    const events = Array.from({ length: 10 }, (_, i) =>
      ev(i, 1000 + i, { text: `banana split ${i}` }));
    events.push(ev(99, 2000, { channel: "#Other", text: "banana elsewhere" }));
    events.push(ev(100, 2001, { channel: "someone", text: "dm banana", echo: true }));
    archiveIndex.insertEvents(db, events);
  });

  test("history latest ascending case-insensitive", () => {
    const out = archiveIndex.history(db, "#TCPDIRECT", null, 3);
    expect(out.messages.map((m) => m.text)).toEqual(
      ["banana split 7", "banana split 8", "banana split 9"]);
    expect(out.has_more).toBe(true);
  });

  test("history before_ts paging", () => {
    const page1 = archiveIndex.history(db, "#tcpdirect", null, 4);
    const page2 = archiveIndex.history(db, "#tcpdirect", page1.messages[0].ts, 4);
    expect(page2.messages.map((m) => m.ts)).toEqual([1002, 1003, 1004, 1005]);
    expect(page2.has_more).toBe(true);
    const page3 = archiveIndex.history(db, "#tcpdirect", page2.messages[0].ts, 4);
    expect(page3.messages.map((m) => m.ts)).toEqual([1000, 1001]);
    expect(page3.has_more).toBe(false);
  });

  test("history limit clamped", () => {
    expect(archiveIndex.history(db, "#tcpdirect", null, 9999).messages.length).toBe(10);
  });

  test("search newest first and channel scope", () => {
    let out = archiveIndex.search(db, "banana", null, null, 3);
    expect(out.results.map((m) => m.ts)).toEqual([2001, 2000, 1009]);
    expect(out.has_more).toBe(true);
    out = archiveIndex.search(db, "banana", "#other");
    expect(out.results.map((m) => m.text)).toEqual(["banana elsewhere"]);
    out = archiveIndex.search(db, "banana", null, 2000, 2);
    expect(out.results.map((m) => m.ts)).toEqual([1009, 1008]);
  });

  test("search escaping", () => {
    expect(Array.isArray(archiveIndex.search(db, '"banana" OR split').results)).toBe(true);
    expect(archiveIndex.search(db, "100%_sure").results).toEqual([]);
  });

  test("health", () => {
    const h = archiveIndex.health(db);
    expect(h.count).toBe(12);
    expect([h.oldest_ts, h.newest_ts]).toEqual([1000, 2001]);
    expect(h.fts5).toBe(true);
  });
});

const ART_LINES = ["\x0304,01  ██████╗  ", "\x02  ██╔══██╗ secretword\x0f",
  "", "   ╚██████╔╝   "];
function artSummary(kw = {}) {
  const d = ev("art", 3000, { nick: "art_bot",
    text: "[ansi art block: 4 lines from art_bot]", is_art: true,
    burst_count: 4, art_lines: [...ART_LINES],
    art_ids: ["id-raw-0", "id-raw-1", "id-raw-2", "id-raw-3"] });
  d.id = "art-id-raw-0-4";
  return { ...d, ...kw };
}

describe("art summaries", () => {
  test("ndjson import collapses and returns art_lines", () => {
    const raw = ART_LINES.map((line, i) =>
      ({ ...ev(`raw-${i}`, 3000 + i * 0.1, { nick: "art_bot", text: line }),
         id: `id-raw-${i}` }));
    const path = writeNdjson("irc-2026-12-04.ndjson",
      [ev(1, 2999, { text: "before" }), ...raw, artSummary(),
       ev(2, 3001, { text: "after" })]);
    expect(archiveIndex.importFile(db, path, { useOffset: false }).inserted).toBe(7);
    let out = archiveIndex.history(db, "#tcpdirect");
    expect(out.messages.map((m) => m.text)).toEqual(
      ["before", "[ansi art block: 4 lines from art_bot]", "after"]);
    expect(out.messages[1].is_art).toBe(true);
    expect(out.messages[1].burst_count).toBe(4);
    expect(out.messages[1].art_lines).toEqual(ART_LINES);
    expect(out.messages[0].art_lines).toBeNull();
    expect(out.messages[0].is_art).toBe(false);
    archiveIndex.importFile(db, path, { useOffset: false });
    expect(archiveIndex.history(db, "#tcpdirect").messages.length).toBe(3);
    expect(archiveIndex.search(db, "ansi art block").results.map((m) => m.id))
      .toEqual(["art-id-raw-0-4"]);
    expect(archiveIndex.search(db, "secretword").results.map((m) => m.id))
      .toEqual(["art-id-raw-0-4"]);
    expect(archiveIndex.search(db, "secretword", "#elsewhere").results).toEqual([]);
  });

  test("old summary without art_lines degrades to null", () => {
    const old = artSummary();
    delete old.art_lines; delete old.art_ids;
    archiveIndex.insertEvents(db, [old, ev(1, 3001)]);
    const out = archiveIndex.history(db, "#tcpdirect");
    expect(out.messages[0].is_art).toBe(true);
    expect(out.messages[0].burst_count).toBe(4);
    expect(out.messages[0].art_lines).toBeNull();
    expect(archiveIndex.search(db, "ansi art block").results[0].art_lines).toBeNull();
  });

  test("import caps oversized art_lines", () => {
    const big = artSummary({ art_lines: Array(150).fill("█".repeat(700)),
      burst_count: 150, text: "[ansi art block: 150 lines from art_bot]" });
    delete big.art_ids;
    archiveIndex.insertEvents(db, [big]);
    const lines = archiveIndex.history(db, "#tcpdirect").messages[0].art_lines;
    expect(lines.length).toBeLessThanOrEqual(100);
    expect(lines.every((l) => [...l].length <= 600)).toBe(true);
    expect(lines.reduce((n, l) => n + [...l].length, 0)).toBeLessThanOrEqual(32000);
  });

  test("migration from pre-art schema backfills from raw", () => {
    db.close();
    rmSync(dbPath);
    const old = new Database(dbPath);
    old.exec(`CREATE TABLE messages (
        id TEXT PRIMARY KEY, ts REAL NOT NULL,
        channel TEXT NOT NULL DEFAULT '', channel_lc TEXT NOT NULL DEFAULT '',
        nick TEXT NOT NULL DEFAULT '', type TEXT NOT NULL DEFAULT '',
        text TEXT NOT NULL DEFAULT '', prefix TEXT NOT NULL DEFAULT '',
        echo INTEGER NOT NULL DEFAULT 0, raw TEXT NOT NULL DEFAULT '{}');
      CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`);
    const oldSummary = artSummary();
    delete oldSummary.art_lines; delete oldSummary.art_ids;
    const kvSummary = artSummary({ id: "art-kv-2", ts: 3002 });
    delete kvSummary.art_ids;
    for (const e of [ev(1, 2999, { text: "plain" }), oldSummary, kvSummary])
      old.query("INSERT INTO messages(id, ts, channel, channel_lc, nick, type, text, raw) VALUES (?,?,?,?,?,?,?,?)")
        .run(e.id, e.ts, e.channel, e.channel.toLowerCase(), e.nick, e.type,
          e.text, JSON.stringify(e));
    old.close();
    db = archiveIndex.connect(dbPath);
    const cols = new Set(db.query("PRAGMA table_info(messages)").all().map((r) => r.name));
    expect(cols.has("is_art") && cols.has("burst_count") && cols.has("art_lines")).toBe(true);
    const byId = Object.fromEntries(
      archiveIndex.history(db, "#tcpdirect").messages.map((m) => [m.id, m]));
    expect(byId["art-id-raw-0-4"].is_art).toBe(true);
    expect(byId["art-id-raw-0-4"].burst_count).toBe(4);
    expect(byId["art-id-raw-0-4"].art_lines).toBeNull();
    expect(byId["art-kv-2"].art_lines).toEqual(ART_LINES);
    expect(byId["id-1"].art_lines).toBeNull();
    archiveIndex.insertEvents(db, [artSummary({ id: "art-new-4", ts: 3003 })]);
    expect(new Set(archiveIndex.search(db, "secretword").results.map((m) => m.id)))
      .toEqual(new Set(["art-kv-2", "art-new-4"]));
  });
});

describe("predicate builder + validation", () => {
  test("chain builds predicate", () => {
    const pred = query().typeIn("privmsg", "notice")
      .nickNotIn("oz", "tacitus").word("oz").since(100).until(200).build();
    expect(pred).toEqual({ types: ["privmsg", "notice"],
      nick_not_in: ["oz", "tacitus"], text_word: "oz",
      since_ts: 100, until_ts: 200 });
  });
  test("list accumulates scalar overwrites", () => {
    const pred = query().typeIn("privmsg").typeIn(["notice"])
      .contains("a").contains("b").build();
    expect(pred.types).toEqual(["privmsg", "notice"]);
    expect(pred.text_contains).toBe("b");
  });
  test("empty and unknown reject", () => {
    expect(() => query().build()).toThrow(PredicateError);
    expect(() => validate({ regex: ".*" })).toThrow(PredicateError);
    expect(() => validate({ types: "privmsg" })).toThrow(PredicateError);
    expect(() => validate({ nick_in: Array(33).fill("x") })).toThrow(PredicateError);
    expect(() => validate({ since_ts: 5, until_ts: 4 })).toThrow(PredicateError);
    expect(() => validate({ since_ts: true })).toThrow(PredicateError);
    expect(() => validate({ q: "x".repeat(513) })).toThrow(PredicateError);
    expect(() => validate("nope")).toThrow(PredicateError);
    expect(validate(null)).toEqual({});
    expect(validate({ types: [], q: "  " })).toEqual({});
  });
});

describe("predicate search", () => {
  const seed = (events) => archiveIndex.insertEvents(db, events);
  test("mention predicate", () => {
    seed([ev(1, 100, { nick: "alice", text: "hey oz hi" }),
      ev(2, 101, { nick: "oz", text: "oz talking" }),
      ev(3, 102, { nick: "bob", text: "ozmos is a word" }),
      ev(4, 103, { nick: "carol", channel: "#other", text: "OZ! ping" }),
      ev(5, 104, { nick: "dave", type: "join", text: "oz joined" })]);
    const pred = query().typeIn("privmsg", "notice")
      .nickNotIn("oz", "tacitus").word("oz").build();
    const rows = archiveIndex.searchPredicate(db, pred).results;
    expect(rows.map((r) => r.nick)).toEqual(["carol", "alice"]);
  });
  test("join flood does not eat page", () => {
    const events = [ev(0, 100, { nick: "alice", text: "oz mention" })];
    for (let i = 1; i < 200; i++)
      events.push(ev(i, 100 + i, { nick: "oz", type: "join", text: "oz joined" }));
    seed(events);
    const page = archiveIndex.searchPredicate(
      db, query().typeIn("privmsg").word("oz").build(), null, null, 10);
    expect(page.results.length).toBe(1);
    expect(page.has_more).toBe(false);
  });
  test("pagination with predicate", () => {
    seed(Array.from({ length: 5 }, (_, i) =>
      ev(i, 100 + i, { nick: "alice", text: `oz ${i}` })));
    const pred = query().word("oz").build();
    const p1 = archiveIndex.searchPredicate(db, pred, null, null, 2);
    expect(p1.has_more).toBe(true);
    const p2 = archiveIndex.searchPredicate(db, pred, null, p1.results.at(-1).ts, 2);
    expect(p2.results.map((r) => r.ts)).toEqual([102, 101]);
  });
  test("combos and scope", () => {
    seed([ev(1, 100, { nick: "Alice", text: "banana split" }),
      ev(2, 101, { nick: "bob", text: "banana bread" }),
      ev(3, 102, { nick: "alice", channel: "#other", text: "banana" })]);
    const pred = query().nickIn("alice").contains("BANANA")
      .channelIn("#tcpdirect").since(100).until(101).build();
    expect(archiveIndex.searchPredicate(db, pred).results.length).toBe(1);
    expect(archiveIndex.searchPredicate(db,
      { text_contains: "banana" }, "#other").results.length).toBe(1);
  });
  test("injection inert", () => {
    seed([ev(1, 100, { text: "hello" })]);
    for (const pred of [{ text_contains: "' OR 1=1 --" },
        { nick_in: ["x') OR ('1'='1"] },
        { types: ["privmsg') OR 1=1 --"] },
        { text_word: ".*" }])
      expect(archiveIndex.searchPredicate(db, pred).results).toEqual([]);
    expect(archiveIndex.health(db).count).toBe(1);
  });
  test("builder round trip + q in predicate", () => {
    seed([ev(1, 100, { nick: "alice", text: "hey oz banana" })]);
    expect(archiveIndex.searchPredicate(db,
      query().typeIn("privmsg").word("oz").build()).results.length).toBe(1);
    expect(archiveIndex.searchPredicate(db, { q: "banana" }).results.length).toBe(1);
    expect(archiveIndex.searchPredicate(db, { q: "alice" }).results.length).toBe(1);
  });
});
