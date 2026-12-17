"""
SQLite archive index over the daemon's NDJSON event logs.

The NDJSON files in logs/ are the source of truth (append-only, fsynced);
this module builds a queryable SQLite copy so hardchats can scroll back
past the KV hot window (500/channel) and search old conversation.

Design notes (dec 11, 2026):
- WAL mode; one short-lived connection per operation, so the query
  service, the importer tail thread, and one-off CLI imports can share
  the file safely.
- FTS5 is used when the local SQLite build has it (checked at runtime;
  the cloudzy box's python3 sqlite 3.45.1 does). Otherwise search falls
  back to LIKE. The choice is recorded in the meta table (fts5=1/0).
- Import is incremental: per-file byte offsets live in the meta table,
  only complete lines (terminated by \\n) are consumed, so a partial
  last line written mid-append is picked up on the next scan.
- Dedup is INSERT OR IGNORE on the event id. For KV backfill files
  (hub _lib.js normalizeEvent shape) ids usually survive from the
  daemon, but not always (echoes, synthesized rows), so the KV import
  path additionally checks a secondary key before inserting:
  (channel_lc, ts rounded to ms, nick, type) plus text equality for
  non-system types. KV ts is milliseconds (normalizeTs scales daemon
  seconds by 1000, preserving fractional ms), so ms rounding is the
  precision both sources share. System-event text is synthesized in
  KV ("joined", "left (...)") and differs from the NDJSON original,
  hence text is ignored for those types. This is an import-time check,
  not a unique index: a legit repeat (same nick, same text, same
  millisecond) in the NDJSON stream itself must never be dropped.
- Art summaries: a collapsed ansi-art burst carries is_art, burst_count
  and art_lines (raw lines, capped by bouncer.burst.cap_art_lines) in
  dedicated columns, surfaced by history/search so the ui can render
  the art from scrollback too. The daemon appends the summary to the
  NDJSON log with art_ids naming the collapsed raw events; importing
  such a summary deletes those individual rows from this index (the
  NDJSON log itself keeps them — it stays the raw source of truth),
  so archive history shows the same collapsed block as the KV window
  instead of the flood plus its summary. Art text is searchable: the
  summary text matches through FTS/LIKE as before, and search also
  matches terms inside art_lines, so collapsing a burst does not make
  words inside the art unfindable. Old summaries without art_lines
  (pre-viewer KV backfill) return art_lines=null.
"""

import hashlib
import json
import logging
import re
import sqlite3
from pathlib import Path
from typing import Any, Dict, Iterable, List, Optional, Tuple

from .burst import cap_art_lines
from .predicate import validate as validate_predicate

logger = logging.getLogger("bouncer.archive_index")

SYSTEM_TYPES = {"join", "part", "quit", "nick", "mode", "kick", "system"}

SCHEMA = """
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
"""

# External-content FTS5 kept in sync by triggers; INSERT OR IGNORE that
# dedups away a row fires no trigger, so the index never double-counts.
FTS_SCHEMA = """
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
"""


def connect(db_path: str | Path) -> sqlite3.Connection:
    """Open (creating if needed) the archive db with schema applied."""
    path = Path(db_path)
    path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(path), timeout=30)
    conn.row_factory = sqlite3.Row
    conn.create_function("word_match", 2, _word_match)
    conn.execute("PRAGMA journal_mode=WAL")
    conn.execute("PRAGMA synchronous=NORMAL")
    conn.executescript(SCHEMA)
    _migrate(conn)
    fts = _ensure_fts(conn)
    conn.execute(
        "INSERT INTO meta(key, value) VALUES('fts5', ?) "
        "ON CONFLICT(key) DO UPDATE SET value=excluded.value",
        ("1" if fts else "0",),
    )
    conn.commit()
    return conn


# Columns added after the first archive.db shipped. ALTER TABLE ADD
# COLUMN with a constant default is backward compatible: old code
# reading the migrated db ignores them, new code reading an old db
# migrates it in place on connect.
_ADDED_COLUMNS = {
    "is_art": "INTEGER NOT NULL DEFAULT 0",
    "burst_count": "INTEGER",
    "art_lines": "TEXT",
}


def _migrate(conn: sqlite3.Connection) -> None:
    existing = {r[1] for r in conn.execute("PRAGMA table_info(messages)")}
    added = False
    for name, decl in _ADDED_COLUMNS.items():
        if name in existing:
            continue
        try:
            conn.execute(f"ALTER TABLE messages ADD COLUMN {name} {decl}")
            added = True
        except sqlite3.OperationalError as exc:
            # a concurrent connect (tail thread + request) won the race
            if "duplicate column" not in str(exc):
                raise
    conn.execute(
        "CREATE INDEX IF NOT EXISTS idx_messages_art_lines "
        "ON messages (ts) WHERE art_lines IS NOT NULL"
    )
    if added:
        _backfill_art_columns(conn)


def _backfill_art_columns(conn: sqlite3.Connection) -> None:
    """
    One-time, at migration: rows imported before the art columns
    existed still carry is_art/burst_count/art_lines in their raw
    event JSON (KV-backfilled summaries). Lift them into the columns.
    Rows whose raw has none of those keys are left alone — old
    summaries keep art_lines=null, nothing is reconstructed.
    """
    rows = conn.execute(
        "SELECT id, raw FROM messages "
        "WHERE raw LIKE '%\"is_art\"%' OR raw LIKE '%\"art_lines\"%'"
    ).fetchall()
    for row in rows:
        try:
            ev = json.loads(row["raw"])
        except (ValueError, TypeError):
            continue
        if not isinstance(ev, dict):
            continue
        art = _art_fields(ev)
        conn.execute(
            "UPDATE messages SET is_art=?, burst_count=?, art_lines=? "
            "WHERE id=?",
            (art["is_art"], art["burst_count"], art["art_lines"], row["id"]),
        )


def _ensure_fts(conn: sqlite3.Connection) -> bool:
    """Create the FTS5 table if this sqlite build supports it."""
    row = conn.execute(
        "SELECT 1 FROM sqlite_master WHERE type='table' AND name='messages_fts'"
    ).fetchone()
    if row:
        return True
    try:
        conn.executescript(FTS_SCHEMA)
        # Backfill in case messages predates the FTS table.
        conn.execute("INSERT INTO messages_fts(messages_fts) VALUES('rebuild')")
        return True
    except sqlite3.Error as exc:
        logger.warning("FTS5 unavailable (%s); search falls back to LIKE", exc)
        conn.rollback()
        return False


def has_fts(conn: sqlite3.Connection) -> bool:
    row = conn.execute("SELECT value FROM meta WHERE key='fts5'").fetchone()
    return bool(row and row[0] == "1")


def normalize_ts(ts: Any) -> Optional[float]:
    """
    Seconds as float. Values above 1e11 can only be milliseconds
    (seconds today ~1.8e9; 1e11 s is year 5138, 1e11 ms is 1973) —
    same threshold as hub _lib.js normalizeTs, inverted.
    """
    try:
        n = float(ts)
    except (TypeError, ValueError):
        return None
    if n <= 0:
        return None
    if n > 1e11:
        n /= 1000.0
    return n


def _art_fields(ev: Dict[str, Any]) -> Dict[str, Any]:
    """
    is_art / burst_count / art_lines off an event, validated and
    capped (a KV backfill is not trusted to respect the caps).
    art_lines is stored as a JSON array string, or None when the
    event carries none — old summaries, single-line art, normal chat.
    """
    raw_lines = ev.get("art_lines")
    art_lines = None
    if isinstance(raw_lines, list) and raw_lines:
        art_lines = json.dumps(cap_art_lines(raw_lines), ensure_ascii=False)
    burst_count = ev.get("burst_count")
    if not isinstance(burst_count, int) or isinstance(burst_count, bool) \
            or burst_count < 0:
        burst_count = None
    return {
        "is_art": 1 if ev.get("is_art") else 0,
        "burst_count": burst_count,
        "art_lines": art_lines,
    }


def normalize_event(ev: Dict[str, Any]) -> Optional[Dict[str, Any]]:
    """Map an NDJSON or KV-shaped event onto the messages row shape."""
    if not isinstance(ev, dict):
        return None
    ts = normalize_ts(ev.get("ts"))
    if ts is None:
        return None
    channel = ev.get("channel") if isinstance(ev.get("channel"), str) else ""
    nick = ev.get("nick") if isinstance(ev.get("nick"), str) else ""
    etype = ev.get("type") if isinstance(ev.get("type"), str) else ""
    if etype in ("names", "names_end"):
        return None  # state only; empty nick+text rendered "unknown"
    text = ev.get("text") if isinstance(ev.get("text"), str) else ""
    prefix = ev.get("prefix") if isinstance(ev.get("prefix"), str) else ""
    echo = 1 if (ev.get("echo") or ev.get("direction") == "out") else 0
    ev_id = ev.get("id")
    if not isinstance(ev_id, str) or not ev_id:
        # Deterministic synthetic id: re-importing the same row dedups.
        seed = f"{channel.lower()}|{ts:.3f}|{nick}|{etype}|{text}"
        ev_id = "synth-" + hashlib.sha256(seed.encode("utf-8")).hexdigest()[:32]
    art_ids = ev.get("art_ids")
    return {
        "id": ev_id,
        "ts": ts,
        "channel": channel,
        "channel_lc": channel.lower(),
        "nick": nick,
        "type": etype,
        "text": text,
        "prefix": prefix,
        "echo": echo,
        **_art_fields(ev),
        # not a column: ids of the raw events this summary collapsed,
        # consumed by insert_events to collapse the index too
        "art_ids": [i for i in art_ids if isinstance(i, str) and i]
        if isinstance(art_ids, list) else [],
        "raw": json.dumps(ev, ensure_ascii=False),
    }


def _secondary_exists(conn: sqlite3.Connection, row: Dict[str, Any]) -> bool:
    """KV-backfill dedup: same conversation slot already archived?"""
    sql = (
        "SELECT 1 FROM messages WHERE channel_lc=? AND nick=? AND type=? "
        "AND ABS(ts - ?) < 0.0005"
    )
    params: List[Any] = [row["channel_lc"], row["nick"], row["type"], row["ts"]]
    if row["type"] not in SYSTEM_TYPES:
        sql += " AND text=?"
        params.append(row["text"])
    return conn.execute(sql + " LIMIT 1", params).fetchone() is not None


def insert_events(
    conn: sqlite3.Connection,
    events: Iterable[Dict[str, Any]],
    secondary_dedup: bool = False,
) -> Tuple[int, int, int]:
    """Insert events; returns (inserted, deduped, skipped_invalid)."""
    inserted = deduped = skipped = 0
    for ev in events:
        row = normalize_event(ev)
        if row is None:
            skipped += 1
            continue
        # Collapse the index to match: the raw lines this summary
        # replaced leave the index (never the NDJSON log). Done even
        # when the summary itself dedups below, so re-importing a log
        # from offset 0 re-collapses instead of resurrecting the flood.
        collapsed = [i for i in row["art_ids"] if i != row["id"]]
        if collapsed:
            conn.executemany(
                "DELETE FROM messages WHERE id=?",
                [(i,) for i in collapsed],
            )
        if secondary_dedup and _secondary_exists(conn, row):
            deduped += 1
            continue
        cur = conn.execute(
            "INSERT OR IGNORE INTO messages"
            "(id, ts, channel, channel_lc, nick, type, text, prefix, echo,"
            " is_art, burst_count, art_lines, raw) "
            "VALUES (:id, :ts, :channel, :channel_lc, :nick, :type, :text,"
            " :prefix, :echo, :is_art, :burst_count, :art_lines, :raw)",
            row,
        )
        if cur.rowcount:
            inserted += 1
        else:
            deduped += 1
    return inserted, deduped, skipped


def _offset_key(path: Path) -> str:
    return f"offset:{path.resolve()}"


def import_file(
    conn: sqlite3.Connection,
    path: str | Path,
    use_offset: bool = True,
    secondary_dedup: bool = False,
) -> Dict[str, int]:
    """
    Incrementally import one NDJSON/JSONL file.

    With use_offset, resumes from the byte offset stored in meta and
    only consumes complete lines; a partial trailing line is left for
    the next scan. A file that shrank or changed inode restarts at 0
    (id dedup makes the re-scan harmless). Invalid JSON lines are
    counted and skipped past, never wedging the offset.
    """
    path = Path(path)
    stats = {"inserted": 0, "deduped": 0, "skipped": 0, "errors": 0}
    if not path.exists():
        return stats
    stat = path.stat()
    offset = 0
    if use_offset:
        row = conn.execute(
            "SELECT value FROM meta WHERE key=?", (_offset_key(path),)
        ).fetchone()
        if row:
            try:
                saved = json.loads(row[0])
                if saved.get("inode") == stat.st_ino and saved.get("offset", 0) <= stat.st_size:
                    offset = int(saved["offset"])
            except (ValueError, TypeError):
                offset = 0
    if offset >= stat.st_size:
        return stats
    with open(path, "rb") as f:
        f.seek(offset)
        chunk = f.read()
    last_nl = chunk.rfind(b"\n")
    if last_nl < 0:
        return stats  # nothing but a partial line so far
    complete = chunk[: last_nl + 1]
    events = []
    for line in complete.split(b"\n"):
        line = line.strip()
        if not line:
            continue
        try:
            events.append(json.loads(line.decode("utf-8")))
        except (ValueError, UnicodeDecodeError):
            stats["errors"] += 1
    ins, ded, skip = insert_events(conn, events, secondary_dedup=secondary_dedup)
    stats["inserted"] += ins
    stats["deduped"] += ded
    stats["skipped"] += skip
    if use_offset:
        conn.execute(
            "INSERT INTO meta(key, value) VALUES(?, ?) "
            "ON CONFLICT(key) DO UPDATE SET value=excluded.value",
            (
                _offset_key(path),
                json.dumps({"offset": offset + len(complete), "inode": stat.st_ino}),
            ),
        )
    conn.commit()
    return stats


def import_log_dir(conn: sqlite3.Connection, log_dir: str | Path) -> Dict[str, int]:
    """Import every logs/irc-*.ndjson (offset-tracked, so cheap to repeat)."""
    total = {"inserted": 0, "deduped": 0, "skipped": 0, "errors": 0, "files": 0}
    for path in sorted(Path(log_dir).glob("irc-*.ndjson")):
        stats = import_file(conn, path)
        total["files"] += 1
        for k in ("inserted", "deduped", "skipped", "errors"):
            total[k] += stats[k]
    return total


def _row_shape(row: sqlite3.Row) -> Dict[str, Any]:
    keys = row.keys()
    art_lines = None
    if "art_lines" in keys and row["art_lines"]:
        try:
            parsed = json.loads(row["art_lines"])
        except (ValueError, TypeError):
            parsed = None
        if isinstance(parsed, list) and all(
            isinstance(l, str) for l in parsed
        ):
            art_lines = parsed
    return {
        "id": row["id"],
        "ts": row["ts"],
        "channel": row["channel"],
        "nick": row["nick"],
        "text": row["text"],
        "type": row["type"],
        "prefix": row["prefix"],
        "echo": bool(row["echo"]),
        "is_art": bool(row["is_art"]) if "is_art" in keys else False,
        "burst_count": row["burst_count"] if "burst_count" in keys else None,
        # null for normal chat, single-line art, and old summaries
        # imported before art_lines existed
        "art_lines": art_lines,
    }


def history(
    conn: sqlite3.Connection,
    channel: str,
    before_ts: Optional[float] = None,
    limit: int = 100,
) -> Dict[str, Any]:
    """Latest `limit` messages in channel strictly before before_ts, ascending."""
    limit = max(1, min(int(limit), 200))
    sql = "SELECT * FROM messages WHERE channel_lc=? AND type NOT IN ('names','names_end')"
    params: List[Any] = [channel.lower()]
    if before_ts is not None:
        sql += " AND ts < ?"
        params.append(float(before_ts))
    sql += " ORDER BY ts DESC, id DESC LIMIT ?"
    params.append(limit + 1)
    rows = conn.execute(sql, params).fetchall()
    has_more = len(rows) > limit
    rows = rows[:limit]
    rows.reverse()
    return {"messages": [_row_shape(r) for r in rows], "has_more": has_more}


def _fts_query(q: str) -> str:
    """Each whitespace term as a quoted prefix term, ANDed. Quotes doubled."""
    terms = q.split()
    return " AND ".join('"' + t.replace('"', '""') + '"*' for t in terms)


def _like_escape(q: str) -> str:
    return q.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_")


def search(
    conn: sqlite3.Connection,
    q: str,
    channel: Optional[str] = None,
    before_ts: Optional[float] = None,
    limit: int = 50,
) -> Dict[str, Any]:
    """
    Newest-first text search, optionally scoped to one channel.

    Summary text matches exactly as before (FTS5, or LIKE fallback).
    Terms inside a summary's art_lines also match, so collapsing a
    burst does not make words inside the art unfindable; that branch
    is a LIKE over the stored JSON, ANDed per term like the FTS path.
    """
    limit = max(1, min(int(limit), 100))
    params: List[Any] = []
    if has_fts(conn) and q.split():
        art_match = " AND ".join(
            "art_lines LIKE ? ESCAPE '\\'" for _ in q.split()
        )
        sql = (
            "SELECT * FROM messages WHERE ("
            "rowid IN (SELECT rowid FROM messages_fts "
            "WHERE messages_fts MATCH ?) "
            f"OR (art_lines IS NOT NULL AND {art_match}))"
        )
        params.append(_fts_query(q))
        params.extend("%" + _like_escape(t) + "%" for t in q.split())
    else:
        sql = (
            "SELECT * FROM messages WHERE (text LIKE ? ESCAPE '\\' "
            "OR (art_lines IS NOT NULL AND art_lines LIKE ? ESCAPE '\\'))"
        )
        params.append("%" + _like_escape(q) + "%")
        params.append("%" + _like_escape(q) + "%")
    sql += " AND type NOT IN ('names','names_end')"
    if channel:
        sql += " AND channel_lc=?"
        params.append(channel.lower())
    if before_ts is not None:
        sql += " AND ts < ?"
        params.append(float(before_ts))
    sql += " ORDER BY ts DESC, id DESC LIMIT ?"
    params.append(limit + 1)
    rows = conn.execute(sql, params).fetchall()
    has_more = len(rows) > limit
    rows = rows[:limit]
    return {"results": [_row_shape(r) for r in rows], "has_more": has_more}


def _word_match(text: Optional[str], term: Optional[str]) -> int:
    """sqlite word_match(text, term): literal word-boundary match.

    Term is data, regex-escaped here; word chars are [A-Za-z0-9_]
    plus irc nick punctuation is treated as boundary. Bounded:
    archive text rows are line-sized.
    """
    if not text or not term:
        return 0
    pattern = r"(?<![A-Za-z0-9_])" + re.escape(term) + r"(?![A-Za-z0-9_])"
    return 1 if re.search(pattern, text, re.IGNORECASE) else 0


def _placeholders(n: int) -> str:
    return ",".join("?" * n)


def search_predicate(
    conn: sqlite3.Connection,
    predicate: Dict[str, Any],
    channel: Optional[str] = None,
    before_ts: Optional[float] = None,
    limit: int = 50,
) -> Dict[str, Any]:
    """Structured predicate search (oz dec 16 2026).

    Fields as data (bouncer.predicate schema), compiled to a
    parameterized query applied before ORDER BY/LIMIT, so noise
    rows never eat a page. `channel` is the caller's authorized
    scope and ANDs with predicate channels. Legacy `q` inside
    the predicate keeps fts/like text+nick+art semantics.
    """
    pred = validate_predicate(predicate)
    limit = max(1, min(int(limit), 100))
    clauses = ["type NOT IN ('names','names_end')"]
    params: List[Any] = []
    q = pred.get("q", "")
    if q:
        if has_fts(conn) and q.split():
            art_match = " AND ".join(
                "art_lines LIKE ? ESCAPE '\\'" for _ in q.split())
            clauses.append(
                "(rowid IN (SELECT rowid FROM messages_fts "
                "WHERE messages_fts MATCH ?) "
                f"OR (art_lines IS NOT NULL AND {art_match}))")
            params.append(_fts_query(q))
            params.extend("%" + _like_escape(t) + "%" for t in q.split())
        else:
            clauses.append(
                "(text LIKE ? ESCAPE '\\' OR nick LIKE ? ESCAPE '\\' "
                "OR (art_lines IS NOT NULL AND art_lines LIKE ? ESCAPE '\\'))")
            params.extend(["%" + _like_escape(q) + "%"] * 3)
    if pred.get("types"):
        clauses.append(f"type IN ({_placeholders(len(pred['types']))})")
        params.extend(pred["types"])
    if pred.get("types_exclude"):
        clauses.append(
            f"type NOT IN ({_placeholders(len(pred['types_exclude']))})")
        params.extend(pred["types_exclude"])
    if pred.get("nick_in"):
        clauses.append(
            f"lower(nick) IN ({_placeholders(len(pred['nick_in']))})")
        params.extend(n.lower() for n in pred["nick_in"])
    if pred.get("nick_not_in"):
        clauses.append(
            f"lower(nick) NOT IN ({_placeholders(len(pred['nick_not_in']))})")
        params.extend(n.lower() for n in pred["nick_not_in"])
    if pred.get("channels"):
        clauses.append(
            f"channel_lc IN ({_placeholders(len(pred['channels']))})")
        params.extend(c.lower() for c in pred["channels"])
    if pred.get("text_contains"):
        clauses.append("text LIKE ? ESCAPE '\\'")
        params.append("%" + _like_escape(pred["text_contains"]) + "%")
    if pred.get("text_word"):
        clauses.append("word_match(text, ?) = 1")
        params.append(pred["text_word"])
    if pred.get("since_ts") is not None:
        clauses.append("ts >= ?")
        params.append(pred["since_ts"])
    if pred.get("until_ts") is not None:
        clauses.append("ts <= ?")
        params.append(pred["until_ts"])
    if channel:
        clauses.append("channel_lc=?")
        params.append(channel.lower())
    if before_ts is not None:
        clauses.append("ts < ?")
        params.append(float(before_ts))
    sql = ("SELECT * FROM messages WHERE " + " AND ".join(clauses)
           + " ORDER BY ts DESC, id DESC LIMIT ?")
    params.append(limit + 1)
    rows = conn.execute(sql, params).fetchall()
    has_more = len(rows) > limit
    rows = rows[:limit]
    return {"results": [_row_shape(r) for r in rows], "has_more": has_more}


def health(conn: sqlite3.Connection) -> Dict[str, Any]:
    row = conn.execute(
        "SELECT COUNT(*) AS n, MIN(ts) AS oldest, MAX(ts) AS newest FROM messages"
    ).fetchone()
    return {
        "count": row["n"],
        "oldest_ts": row["oldest"],
        "newest_ts": row["newest"],
        "fts5": has_fts(conn),
    }
