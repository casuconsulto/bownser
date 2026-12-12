#!/usr/bin/env python3
"""Weekly kv stale-key prune caller (dec 11, 2026).

POSTs {dry_run, max_age_days} to the hub's /api/bouncer/prune with the
daemon bearer token from the daemon .env. The hub decides candidates
(not in bouncer:ui-channels, newest message older than max_age_days);
the box archive is the safety net for old convo, kv is only the hot
500-message window.

DRY-RUN BY DEFAULT, and the systemd unit runs it that way: flipping
to live is oz's call after reading candidate logs
(`journalctl -u bouncer-prune`). To flip, add --live to the unit's
ExecStart (deploy/bouncer-prune.service in this repo is the source;
the installed copy is /etc/systemd/system/bouncer-prune.service),
daemon-reload, done. The token is read from the env file and never
printed or logged.
"""

import argparse
import json
import sys
import urllib.error
import urllib.request
from pathlib import Path

DEFAULT_API_BASE = "https://casuconsulto.click/api/bouncer"
DEFAULT_MAX_AGE_DAYS = 30


def read_env(path):
    """Parse KEY=VALUE lines (quotes stripped); missing file -> {}."""
    env = {}
    try:
        lines = Path(path).read_text().splitlines()
    except OSError:
        return env
    for line in lines:
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, _, value = line.partition("=")
        env[key.strip()] = value.strip().strip('"').strip("'")
    return env


def build_request(api_base, token, dry_run, max_age_days):
    body = json.dumps({"dry_run": dry_run, "max_age_days": max_age_days}).encode()
    return urllib.request.Request(
        api_base.rstrip("/") + "/prune",
        data=body,
        method="POST",
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
    )


def summarize(result):
    candidates = result.get("candidates") or []
    deleted = result.get("deleted") or []
    names = ", ".join(
        f"{c.get('channel')}({c.get('count')})" for c in candidates
    ) or "none"
    return (
        f"prune dry_run={result.get('dry_run')} "
        f"max_age_days={result.get('max_age_days')} "
        f"scanned={result.get('scanned')} "
        f"candidates={len(candidates)} [{names}] "
        f"deleted={len(deleted)} capped={result.get('capped')}"
    )


def main(argv=None, opener=urllib.request.urlopen):
    repo = Path(__file__).resolve().parent.parent
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--env", default=str(repo / ".env"),
                        help="daemon env file (BOUNCER_API_BASE/TOKEN)")
    parser.add_argument("--max-age-days", type=int, default=DEFAULT_MAX_AGE_DAYS)
    parser.add_argument("--live", action="store_true",
                        help="actually delete (default: dry run, report only)")
    args = parser.parse_args(argv)

    env = read_env(args.env)
    api_base = env.get("BOUNCER_API_BASE") or DEFAULT_API_BASE
    token = env.get("BOUNCER_API_TOKEN") or ""
    if not token:
        print(f"prune: BOUNCER_API_TOKEN missing in {args.env}", file=sys.stderr)
        return 2

    req = build_request(api_base, token, dry_run=not args.live,
                        max_age_days=args.max_age_days)
    try:
        with opener(req, timeout=30) as resp:
            result = json.loads(resp.read().decode())
    except urllib.error.HTTPError as e:
        print(f"prune: hub answered http {e.code}", file=sys.stderr)
        return 1
    except (urllib.error.URLError, TimeoutError, ValueError) as e:
        print(f"prune: request failed: {type(e).__name__}", file=sys.stderr)
        return 1
    if not result.get("ok"):
        print(f"prune: hub said not ok: {result.get('error', 'unknown')}",
              file=sys.stderr)
        return 1
    print(summarize(result))
    print(json.dumps(result, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
