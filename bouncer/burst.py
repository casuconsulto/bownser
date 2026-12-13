"""
Burst detection and ANSI/ASCII art reducer.
Buffers rapid consecutive messages from a user within a time window (e.g. 1.5s),
detects whether the burst is ANSI/ASCII art, and reduces it to a single summary event
before ingestion.
"""

import asyncio
from dataclasses import dataclass, field
import logging
import time
from typing import Any, Callable, Coroutine, Dict, List, Optional, Tuple

from .ansi_filter import classify_burst, is_single_line_art
from .art_model import ShadowLogger, load_default_model, shadow_record

logger = logging.getLogger("bouncer.burst")

# Caps on the art_lines carried by a summary event, aligned with the
# hub's ingest caps: at most 100 lines, 600 chars per line, 32k chars
# total. burst_count always stays the true line count, even when
# art_lines had to be truncated to fit.
ART_LINES_MAX_LINES = 100
ART_LINES_MAX_LINE_CHARS = 600
ART_LINES_MAX_TOTAL_CHARS = 32_000


def cap_art_lines(lines: List[str]) -> List[str]:
    """
    Raw art lines, verbatim (irc codes, leading spaces, blank lines
    intact), truncated only to fit the caps above. A line that crosses
    the total budget is cut at the budget; later lines are dropped.
    """
    capped: List[str] = []
    total = 0
    for line in lines[:ART_LINES_MAX_LINES]:
        if not isinstance(line, str):
            line = "" if line is None else str(line)
        line = line[:ART_LINES_MAX_LINE_CHARS]
        remaining = ART_LINES_MAX_TOTAL_CHARS - total
        if remaining <= 0:
            break
        if len(line) > remaining:
            line = line[:remaining]
        capped.append(line)
        total += len(line)
    return capped


@dataclass
class BurstEntry:
    channel: str
    nick: str
    events: List[Dict[str, Any]] = field(default_factory=list)
    last_at: float = 0.0
    timer_task: Optional[asyncio.Task] = None


class BurstManager:
    """
    Manages active message bursts per (channel, nick).
    When a burst window expires without new messages, evaluates the burst:
    - If art: collapses into a single summary event.
    - If normal text: flushes all messages individually.
    """

    def __init__(
        self,
        emit_fn: Callable[[List[Dict[str, Any]]], Coroutine[Any, Any, None]],
        window_sec: float = 1.5,
        enabled: bool = True,
        max_burst_size: int = 100,
        shadow_enabled: bool = False,
        shadow_log_path: str = "logs/art-model-shadow.ndjson",
        shadow_max_bytes: int = 10 * 1024 * 1024,
        shadow_scorer: Optional[Callable[[List[str]], float]] = None,
        shadow_threshold: Optional[float] = None,
    ):
        self.emit_fn = emit_fn
        self.window_sec = max(0.01, window_sec)
        self.enabled = enabled
        self.max_burst_size = max_burst_size
        self._buffers: Dict[Tuple[str, str], BurstEntry] = {}
        self._lock = asyncio.Lock()
        self._running = True
        # Shadow model: scores and logs beside the rules, decides
        # nothing. Any failure here disables scoring for the life of
        # the process (logged once) and classification proceeds
        # rules-only, byte-identical to shadow-off.
        self.shadow_enabled = shadow_enabled
        self._shadow_logger = (
            ShadowLogger(shadow_log_path, max_bytes=shadow_max_bytes)
            if shadow_enabled
            else None
        )
        self._shadow_scorer = shadow_scorer
        self._shadow_threshold = shadow_threshold
        self._shadow_model = None
        self._shadow_failed = False

    async def ingest_event(self, event_dict: Dict[str, Any]):
        """
        Process an incoming IRC event.
        Chat events (privmsg, notice, action) are routed to burst evaluation.
        Other events (join, part, quit, etc.) are emitted immediately.
        """
        if not self.enabled:
            await self.emit_fn([event_dict])
            return

        ev_type = event_dict.get("type", "").lower()
        channel = event_dict.get("channel", "")
        nick = event_dict.get("nick", "")

        # Only buffer chat messages in channels from known users
        if ev_type not in ("privmsg", "notice", "action") or not channel or not nick:
            await self.emit_fn([event_dict])
            return

        key = (channel, nick)
        now = time.monotonic()

        async with self._lock:
            if not self._running:
                await self.emit_fn([event_dict])
                return

            entry = self._buffers.get(key)
            if entry is None:
                entry = BurstEntry(channel=channel, nick=nick, last_at=now)
                self._buffers[key] = entry

            entry.events.append(event_dict)
            entry.last_at = now

            # If burst is getting excessively long, flush immediately
            if len(entry.events) >= self.max_burst_size:
                if entry.timer_task and not entry.timer_task.done():
                    entry.timer_task.cancel()
                self._buffers.pop(key, None)
                asyncio.create_task(self._evaluate_and_emit(entry))
                return

            # Cancel previous timer and start a fresh timer
            if entry.timer_task and not entry.timer_task.done():
                entry.timer_task.cancel()

            entry.timer_task = asyncio.create_task(self._wait_and_flush(key))

    async def _wait_and_flush(self, key: Tuple[str, str]):
        try:
            await asyncio.sleep(self.window_sec)
            async with self._lock:
                entry = self._buffers.pop(key, None)
            if entry:
                await self._evaluate_and_emit(entry)
        except asyncio.CancelledError:
            pass
        except Exception as exc:
            logger.error("Error in burst watcher for %s: %s", key, exc)

    def _record_shadow(
        self,
        entry: BurstEntry,
        lines: List[str],
        is_art: bool,
        reason: str,
        conf: float,
    ) -> None:
        """Score + log beside the rules; never raises, never decides."""
        if not self.shadow_enabled or self._shadow_failed:
            return
        try:
            if self._shadow_scorer is not None:
                score = float(self._shadow_scorer(lines))
                threshold = (
                    0.5 if self._shadow_threshold is None
                    else float(self._shadow_threshold)
                )
            else:
                if self._shadow_model is None:
                    self._shadow_model = load_default_model()
                score = self._shadow_model.score(lines)
                threshold = self._shadow_model.threshold
            if self._shadow_logger is not None:
                self._shadow_logger.write(shadow_record(
                    channel=entry.channel,
                    nick=entry.nick,
                    lines=cap_art_lines(lines),
                    rule_is_art=is_art,
                    rule_reason=reason,
                    rule_confidence=conf,
                    model_score=score,
                    model_threshold=threshold,
                ))
        except Exception as exc:
            self._shadow_failed = True
            logger.warning(
                "art model shadow scoring disabled after failure: %s", exc
            )

    async def _evaluate_and_emit(self, entry: BurstEntry):
        events = entry.events
        if not events:
            return

        lines = [ev.get("text", "") for ev in events]
        is_art, reason, conf = classify_burst(lines)
        self._record_shadow(entry, lines, is_art, reason, conf)

        if is_art and len(events) >= 2:
            first = events[0]
            summary_text = f"[ansi art block: {len(events)} lines from {entry.nick}]"
            logger.info(
                "Detected %s (%d lines, conf=%.2f) from %s in %s; collapsed into summary",
                reason,
                len(events),
                conf,
                entry.nick,
                entry.channel,
            )

            summary_event = {
                "id": f"art-{first.get('id', '')}-{len(events)}",
                "ts": first.get("ts", time.time()),
                "type": "privmsg",
                "channel": entry.channel,
                "nick": entry.nick,
                "target": entry.channel,
                "text": summary_text,
                "is_art": True,
                "burst_count": len(events),
                # the collapsed lines themselves, raw as received, so
                # the ui can render the art instead of just counting
                # it. capped; burst_count above is the true count.
                "art_lines": cap_art_lines(lines),
                # ids of the collapsed events: daemon-internal, used
                # to keep the archive index collapsed too (the ndjson
                # log keeps the raw lines). stripped before ingest.
                "art_ids": [ev.get("id", "") for ev in events],
                "art_reason": reason,
                # the collapsed block keeps its author's role, like
                # any other message row does.
                "prefix": first.get("prefix", ""),
            }
            await self.emit_fn([summary_event])
        elif is_art and len(events) == 1 and is_single_line_art(lines[0]):
            first = events[0]
            first["is_art"] = True
            first["art_reason"] = reason
            await self.emit_fn([first])
        else:
            # Emit all original events
            await self.emit_fn(events)

    async def flush_all(self):
        """Immediately flush and evaluate all pending bursts (used on shutdown)."""
        async with self._lock:
            self._running = False
            entries = list(self._buffers.values())
            self._buffers.clear()
            for entry in entries:
                if entry.timer_task and not entry.timer_task.done():
                    entry.timer_task.cancel()

        for entry in entries:
            try:
                await self._evaluate_and_emit(entry)
            except Exception as exc:
                logger.error("Error flushing burst for %s: %s", entry.nick, exc)
