#!/usr/bin/env python3
"""
One-off archive importer CLI.

  # import all logs/irc-*.ndjson (incremental, offset-tracked)
  python3 tools/import_archive.py

  # import specific ndjson files (incremental)
  python3 tools/import_archive.py logs/irc-2026-12-10.ndjson

  # KV backfill: a jsonl export of hub KV-shaped events
  # (ts may be ms; secondary dedup on; full scan, no offset tracking,
  #  so a regenerated export at the same path is safe to re-feed)
  python3 tools/import_archive.py --kv kv-export.jsonl

Prints one JSON stats line per file plus a totals line.
"""

import argparse
import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from bouncer import archive_index  # noqa: E402

BASE = Path(__file__).resolve().parent.parent


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("files", nargs="*", help="ndjson/jsonl files (default: scan log dir)")
    ap.add_argument("--db", default=str(BASE / "archive" / "archive.db"))
    ap.add_argument("--log-dir", default=str(BASE / "logs"))
    ap.add_argument("--kv", action="store_true",
                    help="files are KV-shaped exports: ms ts ok, secondary dedup, no offsets")
    args = ap.parse_args()

    conn = archive_index.connect(args.db)
    try:
        if not args.files:
            if args.kv:
                ap.error("--kv needs at least one file")
            stats = archive_index.import_log_dir(conn, args.log_dir)
            print(json.dumps({"log_dir": args.log_dir, **stats}))
        else:
            for name in args.files:
                stats = archive_index.import_file(
                    conn,
                    name,
                    use_offset=not args.kv,
                    secondary_dedup=args.kv,
                )
                print(json.dumps({"file": name, **stats}))
        print(json.dumps({"health": archive_index.health(conn)}))
    finally:
        conn.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
