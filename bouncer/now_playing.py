"""
/np now-playing command for the bouncer daemon.

oz types /np in hardchats; the daemon intercepts it in the outbox poll
loop (it never reaches IRC as chat), fetches what he is now playing in
la.playa from GET /api/player/now, and sends the formatted line to the
channel as his own message:

    /np         -> ♪ NP: <title> - <artist>
    /np true    -> ♪ NP: <title> - <artist> | <listen link>

A truthy argument (true / 1 / yes / y / on / link) appends the listen
link; anything else (including no argument) sends the bare line. If
nothing is playing — or the endpoint can't be reached — the command
sends nothing at all: no message, no error. Failures are logged only.
"""

import asyncio
import json
import logging
import re
import urllib.error
import urllib.request
from typing import Any, Dict, Optional

logger = logging.getLogger("bouncer.now_playing")

NOW_PLAYING_URL = "https://tunes.casuconsulto.click/api/player/now"

TRUTHY_ARGS = {"true", "1", "yes", "y", "on", "link"}

_NP_RE = re.compile(r"^/np(?:\s+(.+))?$", re.IGNORECASE)


def parse_np_command(text: str) -> Optional[bool]:
    """Parse an /np command.

    Returns True when the listen link should be appended, False when the
    bare line should be sent, or None when the text is not an /np command.
    """
    if not text:
        return None
    match = _NP_RE.match(text.strip())
    if not match:
        return None
    arg = (match.group(1) or "").strip().lower()
    if not arg:
        return False
    return arg in TRUTHY_ARGS


TUNES_BASE = "https://tunes.casuconsulto.click"


def format_np(data: Any, with_link: bool) -> Optional[str]:
    """Format parsed /api/player/now json into the reply line.

    Real shape (verified live dec 9): the track nests under "track",
    is_playing/stale live at the top level, and listen_url is a relative
    path ("/listen/<id>/"). Returns None when nothing should be sent
    (not playing, stale, or no track) — the caller stays silent.
    """
    if not isinstance(data, dict):
        return None
    if not data.get("is_playing") or data.get("stale"):
        return None
    track = data.get("track")
    if not isinstance(track, dict):
        return None
    title = str(track.get("title") or "").strip()
    artist = str(track.get("artist") or "").strip()
    if not title:
        return None
    line = f"♪ NP: {title}"
    if artist:
        line += f" - {artist}"
    if with_link:
        # short_url ("/listen/<uuid>/") wins when present; listen_url is
        # the fallback — old or null-cover states can come back without
        # a short url. both are relative paths.
        link = str(track.get("short_url") or track.get("listen_url") or "").strip()
        if link:
            if link.startswith("/"):
                link = TUNES_BASE + link
            line += f" | {link}"
    return line


def _sync_fetch(url: str, timeout_sec: float) -> Optional[Dict[str, Any]]:
    """Blocking fetch of the now-playing endpoint; runs in a worker thread."""
    req = urllib.request.Request(
        url,
        headers={
            "User-Agent": "irc-bouncer-daemon/1.0",
            "Accept": "application/json",
        },
        method="GET",
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout_sec) as resp:
            if resp.status != 200:
                return None
            body = resp.read().decode("utf-8")
    except urllib.error.HTTPError as exc:
        # 404 while the endpoint isn't live yet, 410/5xx, etc. — all mean
        # "nothing to report", not an error worth surfacing in-channel.
        logger.debug("now-playing fetch HTTP %s", exc.code)
        return None
    except Exception as exc:
        logger.debug("now-playing fetch failed: %s", exc)
        return None
    try:
        data = json.loads(body)
    except json.JSONDecodeError:
        return None
    return data if isinstance(data, dict) else None


async def fetch_now_playing(
    url: str = NOW_PLAYING_URL, timeout_sec: float = 8.0
) -> Optional[Dict[str, Any]]:
    """Fetch GET /api/player/now without blocking the event loop."""
    return await asyncio.to_thread(_sync_fetch, url, timeout_sec)
