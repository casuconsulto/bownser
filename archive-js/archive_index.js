// SQLite archive index over the daemon's NDJSON event logs.
// javascript/bun port of bouncer/archive_index.py (2026-12-31
// python->js); schema/triggers/meta offsets byte-compatible with the
// python implementation, so either runtime reads the other's db and
// the python unit stays a working rollback. Design notes live in the
// python module docstring; the invariants that matter here:
// - WAL, one short-lived connection per operation.
// - FTS5 external-content + triggers when the sqlite build has it
//   (bun:sqlite does), LIKE fallback otherwise; meta fts5=1/0.
// - Incremental import: per-file byte offsets in meta, only complete
//   lines consumed; dedup INSERT OR IGNORE on event id; KV backfill
//   secondary dedup on (channel_lc, ts~ms, nick, type[, text]).
// - Art summaries carry is_art/burst_count/art_lines columns;
//   importing a summary deletes its art_ids raw rows from the index
//   (never the NDJSON log); art_lines terms are searchable.

import { Database } from "bun:sqlite";
import { createHash } from "node:crypto";
import { closeSync, existsSync, mkdirSync, openSync, readSync, readdirSync, realpathSync, statSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { validate as validatePredicate } from "./predicate.js";

export const SYSTEM_TYPES = new Set(
  ["join", "part", "quit", "nick", "mode", "kick", "system"]);

const SCHEMA = `
CREATE TABLE IF NOT EXISTS messages (
    id         TEXT PRIMARY KEY,
    ts         REAL NOT NULL,
    channel    TEXT NOT NULL DEFAULT '',
    channel_lc TEXT NOT NULL DEFAULT '',
    nick       TEXT NOT NULL DEFAULT '',
    type       TEXT NOT NULL DEFAULT '',
    text       TEXT NOT NULL DEFAULT '',
    prefix     TEXT NOT NULL DEFAULT '',
    echo       INTEGER NOT NULL DEFAULT 0,
    is_art     INTEGER NOT NULL DEFAULT 0,
    burst_count INTEGER,
    art_lines  TEXT,
    raw        TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_messages_channel_ts
    ON messages (channel_lc, ts);
CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages (ts);
CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
`;

const FTS_SCHEMA = `
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
    text, nick, content='messages', content_rowid='rowid'
);
CREATE TRIGGER IF NOT EXISTS messages_fts_ai
AFTER INSERT ON messages BEGIN
    INSERT INTO messages_fts(rowid, text, nick)
    VALUES (new.rowid, new.text, new.nick);
END;
CREATE TRIGGER IF NOT EXISTS messages_fts_ad
AFTER DELETE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, text, nick)
    VALUES ('delete', old.rowid, old.text, old.nick);
END;
CREATE TRIGGER IF NOT EXISTS messages_fts_au
AFTER UPDATE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, text, nick)
    VALUES ('delete', old.rowid, old.text, old.nick);
    INSERT INTO messages_fts(rowid, text, nick)
    VALUES (new.rowid, new.text, new.nick);
END;
`;

// python json.dumps(..., ensure_ascii=False) shape: ", " / ": "
// separators, raw unicode. int/float distinction is lost in js
// (1000.0 -> "1000"); parsed values are identical either way.
export function pyJsonDumps(value) {
  if (value === null || value === undefined) return "null";
  if (typeof value === "number")
    return Number.isFinite(value) ? String(value) : "null";
  if (typeof value === "boolean") return value ? "true" : "false";
  if (typeof value === "string") return JSON.stringify(value);
  if (Array.isArray(value))
    return "[" + value.map(pyJsonDumps).join(", ") + "]";
  if (typeof value === "object")
    return "{" + Object.entries(value)
      .map(([k, v]) => JSON.stringify(k) + ": " + pyJsonDumps(v)).join(", ") + "}";
  return JSON.stringify(String(value));
}

// python truthiness: empty list/dict/string are falsy.
function pyTruthy(v) {
  if (v === null || v === undefined || v === false || v === 0 || v === "")
    return false;
  if (Array.isArray(v)) return v.length > 0;
  if (typeof v === "object") return Object.keys(v).length > 0;
  return true;
}

export function connect(dbPath) {
  mkdirSync(dirname(resolve(dbPath)), { recursive: true });
  const db = new Database(dbPath);
  db.exec("PRAGMA busy_timeout=30000");
  db.function("word_match", wordMatch);
  db.exec("PRAGMA journal_mode=WAL");
  db.exec("PRAGMA synchronous=NORMAL");
  db.exec(SCHEMA);
  migrate(db);
  const fts = ensureFts(db);
  db.query(
    "INSERT INTO meta(key, value) VALUES('fts5', ?) " +
    "ON CONFLICT(key) DO UPDATE SET value=excluded.value",
  ).run(fts ? "1" : "0");
  return db;
}

const ADDED_COLUMNS = {
  is_art: "INTEGER NOT NULL DEFAULT 0",
  burst_count: "INTEGER",
  art_lines: "TEXT",
};

function migrate(db) {
  const existing = new Set(
    db.query("PRAGMA table_info(messages)").all().map((r) => r.name));
  let added = false;
  for (const [name, decl] of Object.entries(ADDED_COLUMNS)) {
    if (existing.has(name)) continue;
    try {
      db.exec(`ALTER TABLE messages ADD COLUMN ${name} ${decl}`);
      added = true;
    } catch (exc) {
      if (!String(exc.message).includes("duplicate column")) throw exc;
    }
  }
  db.exec(
    "CREATE INDEX IF NOT EXISTS idx_messages_art_lines " +
    "ON messages (ts) WHERE art_lines IS NOT NULL");
  if (added) backfillArtColumns(db);
}

function backfillArtColumns(db) {
  const rows = db.query(
    "SELECT id, raw FROM messages " +
    "WHERE raw LIKE '%\"is_art\"%' OR raw LIKE '%\"art_lines\"%'").all();
  for (const row of rows) {
    let ev;
    try { ev = JSON.parse(row.raw); } catch { continue; }
    if (!ev || typeof ev !== "object" || Array.isArray(ev)) continue;
    const art = artFields(ev);
    db.query(
      "UPDATE messages SET is_art=?, burst_count=?, art_lines=? WHERE id=?",
    ).run(art.is_art, art.burst_count, art.art_lines, row.id);
  }
}

function ensureFts(db) {
  const row = db.query(
    "SELECT 1 AS one FROM sqlite_master WHERE type='table' AND name='messages_fts'",
  ).get();
  if (row) return true;
  try {
    db.exec(FTS_SCHEMA);
    db.exec("INSERT INTO messages_fts(messages_fts) VALUES('rebuild')");
    return true;
  } catch (exc) {
    console.error(`FTS5 unavailable (${exc.message}); search falls back to LIKE`);
    return false;
  }
}

export function hasFts(db) {
  const row = db.query("SELECT value FROM meta WHERE key='fts5'").get();
  return Boolean(row && row.value === "1");
}

export function normalizeTs(ts) {
  let n;
  if (typeof ts === "number") n = ts;
  else if (typeof ts === "boolean") n = ts ? 1 : 0;
  else if (typeof ts === "string" && ts.trim() !== "") n = Number(ts);
  else return null;
  if (Number.isNaN(n) || n <= 0) return null;
  if (n > 1e11) n /= 1000.0;
  return n;
}

// cap_art_lines from bouncer/burst.py: 100 lines / 600 chars per
// line / 32k total, verbatim otherwise. Lengths in code points.
export function capArtLines(lines) {
  const capped = [];
  let total = 0;
  for (const raw of lines.slice(0, 100)) {
    let line;
    if (typeof raw === "string") line = raw;
    else if (raw === null || raw === undefined) line = "";
    else if (typeof raw === "boolean") line = raw ? "True" : "False";
    else line = String(raw);
    line = [...line].slice(0, 600).join("");
    const remaining = 32_000 - total;
    if (remaining <= 0) break;
    if ([...line].length > remaining)
      line = [...line].slice(0, remaining).join("");
    capped.push(line);
    total += [...line].length;
  }
  return capped;
}

function artFields(ev) {
  const rawLines = ev.art_lines;
  let artLines = null;
  if (Array.isArray(rawLines) && rawLines.length)
    artLines = pyJsonDumps(capArtLines(rawLines));
  let burstCount = ev.burst_count;
  if (!Number.isInteger(burstCount) || burstCount < 0) burstCount = null;
  return {
    is_art: pyTruthy(ev.is_art) ? 1 : 0,
    burst_count: burstCount,
    art_lines: artLines,
  };
}

export function normalizeEvent(ev) {
  if (!ev || typeof ev !== "object" || Array.isArray(ev)) return null;
  const ts = normalizeTs(ev.ts);
  if (ts === null) return null;
  const str = (v) => (typeof v === "string" ? v : "");
  const channel = str(ev.channel);
  const nick = str(ev.nick);
  const etype = str(ev.type);
  if (etype === "names" || etype === "names_end") return null;
  const text = str(ev.text);
  const prefix = str(ev.prefix);
  const echo = (pyTruthy(ev.echo) || ev.direction === "out") ? 1 : 0;
  let evId = ev.id;
  if (typeof evId !== "string" || !evId) {
    const seed = `${channel.toLowerCase()}|${ts.toFixed(3)}|${nick}|${etype}|${text}`;
    evId = "synth-" + createHash("sha256").update(seed, "utf-8").digest("hex").slice(0, 32);
  }
  const artIds = Array.isArray(ev.art_ids)
    ? ev.art_ids.filter((i) => typeof i === "string" && i)
    : [];
  return {
    id: evId, ts, channel, channel_lc: channel.toLowerCase(), nick,
    type: etype, text, prefix, echo, ...artFields(ev),
    art_ids: artIds, raw: pyJsonDumps(ev),
  };
}

function secondaryExists(db, row) {
  let sql =
    "SELECT 1 AS one FROM messages WHERE channel_lc=? AND nick=? AND type=? " +
    "AND ABS(ts - ?) < 0.0005";
  const params = [row.channel_lc, row.nick, row.type, row.ts];
  if (!SYSTEM_TYPES.has(row.type)) {
    sql += " AND text=?";
    params.push(row.text);
  }
  return db.query(sql + " LIMIT 1").get(...params) !== null;
}

export function insertEvents(db, events, secondaryDedup = false) {
  let inserted = 0, deduped = 0, skipped = 0;
  const del = db.query("DELETE FROM messages WHERE id=?");
  const ins = db.query(
    "INSERT OR IGNORE INTO messages" +
    "(id, ts, channel, channel_lc, nick, type, text, prefix, echo," +
    " is_art, burst_count, art_lines, raw) " +
    "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)");
  for (const ev of events) {
    const row = normalizeEvent(ev);
    if (row === null) { skipped += 1; continue; }
    const collapsed = row.art_ids.filter((i) => i !== row.id);
    for (const id of collapsed) del.run(id);
    if (secondaryDedup && secondaryExists(db, row)) {
      deduped += 1;
      continue;
    }
    const cur = ins.run(row.id, row.ts, row.channel, row.channel_lc,
      row.nick, row.type, row.text, row.prefix, row.echo, row.is_art,
      row.burst_count, row.art_lines, row.raw);
    if (cur.changes) inserted += 1;
    else deduped += 1;
  }
  return [inserted, deduped, skipped];
}

function offsetKey(path) {
  let resolved;
  try { resolved = realpathSync(path); }
  catch { resolved = resolve(path); }
  return `offset:${resolved}`;
}

export function importFile(db, path, { useOffset = true, secondaryDedup = false } = {}) {
  const stats = { inserted: 0, deduped: 0, skipped: 0, errors: 0 };
  if (!existsSync(path)) return stats;
  const stat = statSync(path);
  let offset = 0;
  if (useOffset) {
    const row = db.query("SELECT value FROM meta WHERE key=?")
      .get(offsetKey(path));
    if (row) {
      try {
        const saved = JSON.parse(row.value);
        if (saved.inode === stat.ino && (saved.offset ?? 0) <= stat.size)
          offset = Math.trunc(saved.offset);
      } catch { offset = 0; }
    }
  }
  if (offset >= stat.size) return stats;
  const fd = openSync(path, "r");
  let chunk;
  try {
    chunk = Buffer.alloc(stat.size - offset);
    readSync(fd, chunk, 0, chunk.length, offset);
  } finally { closeSync(fd); }
  const lastNl = chunk.lastIndexOf(0x0a);
  if (lastNl < 0) return stats; // partial line only
  const complete = chunk.subarray(0, lastNl + 1);
  const events = [];
  const decoder = new TextDecoder("utf-8", { fatal: true });
  let start = 0;
  for (let i = 0; i <= complete.length; i++) {
    if (i < complete.length && complete[i] !== 0x0a) continue;
    const lineBuf = complete.subarray(start, i);
    start = i + 1;
    let line;
    try { line = decoder.decode(lineBuf).trim(); }
    catch { stats.errors += 1; continue; }
    if (!line) continue;
    try { events.push(JSON.parse(line)); }
    catch { stats.errors += 1; }
  }
  db.exec("BEGIN");
  try {
    const [ins, ded, skip] = insertEvents(db, events, secondaryDedup);
    stats.inserted += ins;
    stats.deduped += ded;
    stats.skipped += skip;
    if (useOffset) {
      db.query(
        "INSERT INTO meta(key, value) VALUES(?, ?) " +
        "ON CONFLICT(key) DO UPDATE SET value=excluded.value",
      ).run(offsetKey(path),
        pyJsonDumps({ offset: offset + complete.length, inode: stat.ino }));
    }
    db.exec("COMMIT");
  } catch (exc) {
    db.exec("ROLLBACK");
    throw exc;
  }
  return stats;
}

export function importLogDir(db, logDir) {
  const total = { inserted: 0, deduped: 0, skipped: 0, errors: 0, files: 0 };
  let names = [];
  try { names = readdirSync(logDir); } catch { names = []; }
  for (const name of names.filter((n) => /^irc-.*\.ndjson$/.test(n)).sort()) {
    const stats = importFile(db, join(logDir, name));
    total.files += 1;
    for (const k of ["inserted", "deduped", "skipped", "errors"])
      total[k] += stats[k];
  }
  return total;
}

function rowShape(row) {
  let artLines = null;
  if (row.art_lines) {
    try {
      const parsed = JSON.parse(row.art_lines);
      if (Array.isArray(parsed) && parsed.every((l) => typeof l === "string"))
        artLines = parsed;
    } catch { artLines = null; }
  }
  return {
    id: row.id, ts: row.ts, channel: row.channel, nick: row.nick,
    text: row.text, type: row.type, prefix: row.prefix,
    echo: Boolean(row.echo),
    is_art: "is_art" in row ? Boolean(row.is_art) : false,
    burst_count: "burst_count" in row ? row.burst_count : null,
    art_lines: artLines,
  };
}

const clampLimit = (limit, cap) =>
  Math.max(1, Math.min(Math.trunc(limit), cap));
// sqlite cannot bind Infinity; clamp preserves comparison semantics
const bindTs = (ts) =>
  ts === Infinity ? 1e308 : ts === -Infinity ? -1e308 : ts;

export function history(db, channel, beforeTs = null, limit = 100) {
  limit = clampLimit(limit, 200);
  let sql = "SELECT * FROM messages WHERE channel_lc=? AND type NOT IN ('names','names_end')";
  const params = [channel.toLowerCase()];
  if (beforeTs !== null && beforeTs !== undefined) {
    sql += " AND ts < ?";
    params.push(bindTs(beforeTs));
  }
  sql += " ORDER BY ts DESC, id DESC LIMIT ?";
  params.push(limit + 1);
  const rows = db.query(sql).all(...params);
  const hasMore = rows.length > limit;
  const page = rows.slice(0, limit).reverse();
  return { messages: page.map(rowShape), has_more: hasMore };
}

const splitTerms = (q) => q.split(/\s+/).filter(Boolean);
const ftsQuery = (q) =>
  splitTerms(q).map((t) => '"' + t.replaceAll('"', '""') + '"*').join(" AND ");
const likeEscape = (q) =>
  q.replaceAll("\\", "\\\\").replaceAll("%", "\\%").replaceAll("_", "\\_");

export function search(db, q, channel = null, beforeTs = null, limit = 50) {
  limit = clampLimit(limit, 100);
  const params = [];
  let sql;
  if (hasFts(db) && splitTerms(q).length) {
    const artMatch = splitTerms(q)
      .map(() => "art_lines LIKE ? ESCAPE '\\'").join(" AND ");
    sql =
      "SELECT * FROM messages WHERE (" +
      "rowid IN (SELECT rowid FROM messages_fts " +
      "WHERE messages_fts MATCH ?) " +
      `OR (art_lines IS NOT NULL AND ${artMatch}))`;
    params.push(ftsQuery(q));
    for (const t of splitTerms(q)) params.push("%" + likeEscape(t) + "%");
  } else {
    sql =
      "SELECT * FROM messages WHERE (text LIKE ? ESCAPE '\\' " +
      "OR (art_lines IS NOT NULL AND art_lines LIKE ? ESCAPE '\\'))";
    params.push("%" + likeEscape(q) + "%", "%" + likeEscape(q) + "%");
  }
  sql += " AND type NOT IN ('names','names_end')";
  if (channel) {
    sql += " AND channel_lc=?";
    params.push(channel.toLowerCase());
  }
  if (beforeTs !== null && beforeTs !== undefined) {
    sql += " AND ts < ?";
    params.push(bindTs(beforeTs));
  }
  sql += " ORDER BY ts DESC, id DESC LIMIT ?";
  params.push(limit + 1);
  const rows = db.query(sql).all(...params);
  return {
    results: rows.slice(0, limit).map(rowShape),
    has_more: rows.length > limit,
  };
}

export function wordMatch(text, term) {
  if (!text || !term) return 0;
  const escaped = term.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const pattern = new RegExp(
    `(?<![A-Za-z0-9_])${escaped}(?![A-Za-z0-9_])`, "i");
  return pattern.test(text) ? 1 : 0;
}

const placeholders = (n) => Array(n).fill("?").join(",");

export function searchPredicate(db, predicate, channel = null, beforeTs = null, limit = 50) {
  const pred = validatePredicate(predicate);
  limit = clampLimit(limit, 100);
  const clauses = ["type NOT IN ('names','names_end')"];
  const params = [];
  const q = pred.q ?? "";
  if (q) {
    if (hasFts(db) && splitTerms(q).length) {
      const artMatch = splitTerms(q)
        .map(() => "art_lines LIKE ? ESCAPE '\\'").join(" AND ");
      clauses.push(
        "(rowid IN (SELECT rowid FROM messages_fts " +
        "WHERE messages_fts MATCH ?) " +
        `OR (art_lines IS NOT NULL AND ${artMatch}))`);
      params.push(ftsQuery(q));
      for (const t of splitTerms(q)) params.push("%" + likeEscape(t) + "%");
    } else {
      clauses.push(
        "(text LIKE ? ESCAPE '\\' OR nick LIKE ? ESCAPE '\\' " +
        "OR (art_lines IS NOT NULL AND art_lines LIKE ? ESCAPE '\\'))");
      params.push(...Array(3).fill("%" + likeEscape(q) + "%"));
    }
  }
  if (pred.types) {
    clauses.push(`type IN (${placeholders(pred.types.length)})`);
    params.push(...pred.types);
  }
  if (pred.types_exclude) {
    clauses.push(`type NOT IN (${placeholders(pred.types_exclude.length)})`);
    params.push(...pred.types_exclude);
  }
  if (pred.nick_in) {
    clauses.push(`lower(nick) IN (${placeholders(pred.nick_in.length)})`);
    params.push(...pred.nick_in.map((n) => n.toLowerCase()));
  }
  if (pred.nick_not_in) {
    clauses.push(`lower(nick) NOT IN (${placeholders(pred.nick_not_in.length)})`);
    params.push(...pred.nick_not_in.map((n) => n.toLowerCase()));
  }
  if (pred.channels) {
    clauses.push(`channel_lc IN (${placeholders(pred.channels.length)})`);
    params.push(...pred.channels.map((c) => c.toLowerCase()));
  }
  if (pred.text_contains) {
    clauses.push("text LIKE ? ESCAPE '\\'");
    params.push("%" + likeEscape(pred.text_contains) + "%");
  }
  if (pred.text_word) {
    clauses.push("word_match(text, ?) = 1");
    params.push(pred.text_word);
  }
  if (pred.since_ts !== undefined) {
    clauses.push("ts >= ?");
    params.push(bindTs(pred.since_ts));
  }
  if (pred.until_ts !== undefined) {
    clauses.push("ts <= ?");
    params.push(bindTs(pred.until_ts));
  }
  if (channel) {
    // python: channel.lower() AttributeError on non-string -> 500
    if (typeof channel !== "string")
      throw new Error("channel must be a string");
    clauses.push("channel_lc=?");
    params.push(channel.toLowerCase());
  }
  if (beforeTs !== null && beforeTs !== undefined) {
    clauses.push("ts < ?");
    params.push(bindTs(beforeTs));
  }
  const sql = "SELECT * FROM messages WHERE " + clauses.join(" AND ") +
    " ORDER BY ts DESC, id DESC LIMIT ?";
  params.push(limit + 1);
  const rows = db.query(sql).all(...params);
  return {
    results: rows.slice(0, limit).map(rowShape),
    has_more: rows.length > limit,
  };
}

export function health(db) {
  const row = db.query(
    "SELECT COUNT(*) AS n, MIN(ts) AS oldest, MAX(ts) AS newest FROM messages",
  ).get();
  return {
    count: row.n, oldest_ts: row.oldest, newest_ts: row.newest,
    fts5: hasFts(db),
  };
}
