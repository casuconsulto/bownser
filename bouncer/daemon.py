"""
Main Bouncer Daemon Orchestrator.
Coordinates IRC client, inbound ingest buffer with retry & capping,
outbound queue polling with idle backoff, send rate pacing, and cold archival.
"""

import asyncio
from collections import deque
import logging
import random
import time
from typing import Any, Dict, List, Optional, Set

from .ai_command import (
    echo_line,
    parse_ai_command,
    poll_ai_answer,
    split_answer_lines,
    submit_ai_task,
    tagged_line,
)
from .archiver import DriveArchiver, NdjsonLogger
from .burst import BurstManager
from .channel_state import ChannelState
from .config import BouncerConfig
from .http_client import BouncerApiClient
from .irc import IrcClient, IrcEvent
from .now_playing import fetch_now_playing, format_np, parse_np_command
from .send_queue import OutboundMessage, SendQueue

logger = logging.getLogger("bouncer.daemon")

# heartbeat cadence: the api calls the daemon online while its status
# timestamp is fresher than 60s, stale to 5 minutes, offline after that.
# 30s leaves margin on a slow post without spamming the api.
HEARTBEAT_INTERVAL_SEC = 30

# pause between the "ai task: ..." echo line and the answer lines, so
# the echo lands (and reads) before the result follows it.
AI_POST_GAP_SEC = 2.0

# outbox poll cadence (dec 11 2026 latency fix; oz: "FIX IT" x6).
# measured before: send -> daemon machine-submit ~4.5s, of which the
# poll sleep alone averaged ~2.25s (1500ms base ramping +300ms/poll to
# a 3000ms idle ceiling, sleep-then-poll serial) plus ~0.7s request
# time with a fresh TLS handshake per poll. each poll is one hub
# serverless invocation + one KV LRANGE, so constant 300ms polling
# would cost ~290k function+KV calls/day for a queue that is empty
# almost always; long-polling would fix latency AND load but needs a
# hub api change + deploy (deploy budget). chosen: poll at the fast
# interval (OUTBOX_POLL_MS, default 300ms, period-based so request
# time overlaps the interval instead of adding to it) for
# OUTBOX_ACTIVITY_WINDOW_SEC after any chat activity -- /ai and plain
# sends are typed while chatting, so the window catches them -- then
# ramp to the idle ceiling. named cost: a cold send after >180s of
# total silence still waits up to ~2.5s + request time.
OUTBOX_ACTIVITY_WINDOW_SEC = 180.0
OUTBOX_IDLE_MAX_SEC = 2.5
OUTBOX_IDLE_RAMP_SEC = 0.4


def next_outbox_interval(
    now: float,
    last_activity: float,
    idle_interval: float,
    fast_interval: float,
) -> float:
    """Poll interval for the next outbox cycle.

    Inside the activity window: the fast interval, and the idle ramp
    resets (caller stores the returned value as the new idle_interval
    only when outside the window -- see _outbox_poll_loop). Outside:
    ramp up by OUTBOX_IDLE_RAMP_SEC per poll to the idle ceiling.
    Pure function so the cadence is unit-testable without the loop.
    """
    if now - last_activity <= OUTBOX_ACTIVITY_WINDOW_SEC:
        return fast_interval
    return min(
        max(fast_interval, OUTBOX_IDLE_MAX_SEC),
        max(fast_interval, idle_interval) + OUTBOX_IDLE_RAMP_SEC,
    )


class BouncerDaemon:
    def __init__(self, config: BouncerConfig):
        self.config = config
        self._running = False
        self._shutdown_event = asyncio.Event()

        # HTTP API clients: ingest/ack on one keep-alive connection,
        # outbox polling on its own, so a slow ingest post can never
        # queue ahead of a poll and re-add the latency the fast
        # cadence exists to remove.
        self.api_client = BouncerApiClient(
            api_base=self.config.bouncer_api_base,
            api_token=self.config.bouncer_api_token,
        )
        self.outbox_client = BouncerApiClient(
            api_base=self.config.bouncer_api_base,
            api_token=self.config.bouncer_api_token,
        )
        # last chat activity (monotonic): drives the fast outbox
        # cadence. starts at "now" so a fresh daemon polls fast while
        # channels join and first traffic lands.
        self._last_activity = time.monotonic()

        # Local NDJSON logger
        self.ndjson_logger = NdjsonLogger(log_dir=self.config.log_dir)

        # Drive Archiver (optional)
        self.drive_archiver: Optional[DriveArchiver] = None
        if self.config.archive_to_drive:
            self.drive_archiver = DriveArchiver(
                log_dir=self.config.log_dir,
                flush_interval_sec=self.config.archive_flush_interval_sec,
                drive_folder_id=self.config.drive_folder_id,
                service_account_key=self.config.google_service_account_key,
            )

        # Inbound buffering (bounded deque drops oldest when full)
        self._ingest_buffer: deque[Dict[str, Any]] = deque(
            maxlen=self.config.max_ingest_buffer_size
        )
        self._ingest_lock = asyncio.Lock()

        # Outbound tracking to prevent duplicates while in flight
        self._in_flight_ids: Set[str] = set()

        # IRC Client
        self.irc_client = IrcClient(
            server=self.config.irc_server,
            port=self.config.irc_port,
            tls=self.config.irc_tls,
            nick=self.config.irc_nick,
            user=self.config.irc_user,
            realname=self.config.irc_realname,
            channels=self.config.irc_channels,
            sasl_user=self.config.irc_sasl_user,
            sasl_pass=self.config.irc_sasl_pass,
            on_event=self._handle_irc_event,
        )

        # Rate-limited send queue
        self.send_queue = SendQueue(
            send_fn=self.irc_client.send_raw,
            delay_ms=self.config.irc_send_delay_ms,
            on_ack=self._handle_ack,
            on_echo=self._handle_outbound_echo,
        )

        # Channel membership state (the user list): the single source
        # of truth for who is in each channel and with what modes.
        # Fed every membership event; a snapshot goes up with ingest
        # whenever it changes, so the ui always shows current state.
        self.channel_state = ChannelState(self_nick=self.config.irc_nick)
        self._users_dirty = False

        # Burst detection & ANSI art reducer
        self.burst_manager = BurstManager(
            emit_fn=self._append_to_ingest_buffer,
            window_sec=self.config.burst_window_sec,
            enabled=self.config.burst_detection_enabled,
            max_burst_size=self.config.burst_max_size,
            shadow_enabled=self.config.art_model_shadow_enabled,
            shadow_log_path=self.config.art_model_shadow_log_path,
            shadow_max_bytes=self.config.art_model_shadow_max_bytes,
        )

        # Background tasks
        self._tasks: List[asyncio.Task] = []

        # /ai poll-and-post tasks (one per submitted job, up to the
        # ~10min poll timeout). Tracked so shutdown cancels them and
        # tests can await them; each removes itself when done.
        self._ai_tasks: Set[asyncio.Task] = set()

    async def _append_to_ingest_buffer(self, events: List[Dict[str, Any]]):
        """Append evaluated events to inbound buffer under lock."""
        if not events:
            return
        # Art summaries also go to the NDJSON log. The raw lines were
        # already logged individually as they arrived (step 4 in
        # _handle_irc_event), but the summary itself only existed on
        # the ingest path, so the archive could never serve art_lines
        # for scrollback. Appending it here — with art_ids naming the
        # collapsed raw events — lets the archive importer collapse
        # its index to the summary while the log keeps every raw line.
        # art_ids is daemon-internal: stripped from the ingest copy.
        ingest_events = []
        for ev in events:
            if ev.get("art_lines"):
                await self.ndjson_logger.log_event(ev)
            if "art_ids" in ev:
                ev = {k: v for k, v in ev.items() if k != "art_ids"}
            ingest_events.append(ev)
        events = ingest_events
        async with self._ingest_lock:
            for ev in events:
                if len(self._ingest_buffer) == self._ingest_buffer.maxlen:
                    logger.warning(
                        "Ingest buffer reached max capacity (%d); oldest event dropped",
                        self.config.max_ingest_buffer_size,
                    )
                self._ingest_buffer.append(ev)

    async def _handle_irc_event(self, event: IrcEvent):
        """Called whenever the IRC client parses an event."""
        event_dict = event.to_dict()
        # chat lines count as activity for the outbox cadence;
        # membership/ping noise does not, or the fast window would
        # never close in a channel with joins and parts.
        if event_dict.get("type") in ("privmsg", "action", "notice"):
            self._last_activity = time.monotonic()

        # 1. Membership state first: every join/part/quit/nick/kick/
        # mode/names event updates the user list, whether or not it
        # also becomes a log line. The nick can change on collision
        # (433), so keep the state's idea of "self" in sync.
        self.channel_state.self_nick = self.irc_client.nick
        if self.channel_state.apply_event(event_dict):
            self._users_dirty = True
            # one line per membership change, so a mode that doesn't
            # reach the ui is answerable from the journal alone —
            # dec 9, 2026: chanserv +o oz went through every layer
            # and still showed no @, and nothing in the log said why.
            logger.info(
                "users %s changed: %s %s %s",
                event_dict.get("channel") or "-",
                event_dict.get("type"),
                event_dict.get("nick") or "",
                (event_dict.get("text") or "").strip(),
            )

        # 2. Direct messages have no channel: the conversation IS the
        # sender. Without this the api drops the event (normalizeEvent
        # needs a channel), so an inbound dm never reached the ui at
        # all. Only privmsg/action are tagged — a notice dm (nickserv
        # and friends) stays channel-less and dropped, as before, or
        # every service notice would open a conversation.
        if event_dict.get("type") in ("privmsg", "action") and not event_dict.get("channel"):
            sender = event_dict.get("nick") or ""
            if sender:
                event_dict["channel"] = sender

        # 3. Role prefix, frozen at receipt: a message from an op
        # shows @nick the way a normal irc client shows it, even if
        # the nick is deopped later — the stored row keeps the role
        # its author had when it arrived. Only chat lines carry one;
        # system lines (join/part/mode) describe the change itself.
        if event_dict.get("type") in ("privmsg", "action", "notice"):
            event_dict["prefix"] = self.channel_state.prefix_for(
                event_dict.get("channel") or "", event_dict.get("nick") or ""
            )

        # 4. Non-blocking disk NDJSON append (the enriched event,
        # prefix included, so the cold log matches what the ui shows).
        await self.ndjson_logger.log_event(event_dict)

        # 5. NAMES replies are state only, never log lines: a 353
        # carries the whole user list, not a message anyone wrote.
        if event_dict.get("type") in ("names", "names_end"):
            return

        # 6. Route through burst detector & ANSI art reducer before API ingestion
        await self.burst_manager.ingest_event(event_dict)

    async def _handle_outbound_echo(self, msg: OutboundMessage, line: str):
        """Echo sent outbound lines into local logger and ingest stream."""
        self._last_activity = time.monotonic()
        # Synthesize echo event
        now = time.time()
        echo_type = "action" if msg.kind == "action" else "privmsg"
        echo_event = {
            "id": f"echo-{msg.id}-{int(now * 1000)}",
            "ts": now,
            "type": echo_type,
            "channel": msg.channel,
            "nick": self.config.irc_nick,
            "target": msg.channel,
            "text": msg.text,
            "echo": True,
            # your own sends carry your current role too, so the echo
            # renders @oz the same as anyone else's op message does.
            "prefix": self.channel_state.prefix_for(
                msg.channel, self.irc_client.nick
            ),
        }
        await self.ndjson_logger.log_event(echo_event)
        async with self._ingest_lock:
            self._ingest_buffer.append(echo_event)

    async def _handle_ack(self, ids: List[str]):
        """Acknowledge sent messages to Vercel API and clear in-flight tracking."""
        if not ids:
            return
        logger.debug("Acknowledging message IDs: %s", ids)
        success = await self.api_client.ack(ids)
        for mid in ids:
            self._in_flight_ids.discard(mid)
        if not success:
            logger.warning("Ack failed for ids %s; will not block client", ids)

    async def _ingest_flush_loop(self):
        """Periodically flush inbound buffer to POST /ingest."""
        flush_interval = max(0.05, self.config.ingest_flush_ms / 1000.0)
        while self._running:
            try:
                await asyncio.sleep(flush_interval)
                await self.flush_ingest_buffer()
            except asyncio.CancelledError:
                break

    async def _heartbeat_loop(self):
        """Post a status-only heartbeat every HEARTBEAT_INTERVAL_SEC.

        The api refreshes its daemon-alive timestamp on every ingest,
        but ingest only happens when there is chat traffic or a
        membership change — so in a quiet channel the ui pill went
        stale after 60s and offline after 5 minutes while the daemon
        sat there perfectly alive and connected. The heartbeat decouples
        proof-of-life from traffic. It also carries the real nick and
        server, which the daemon never sent before: the stored status
        kept a stale placeholder server ("irc.example") forever because
        the api preserves nick/server from the last explicit status.
        Gated on the irc socket being up, so a disconnected daemon
        still shows as offline instead of heartbeating a lie.
        """
        while self._running:
            try:
                await asyncio.sleep(HEARTBEAT_INTERVAL_SEC)
                if not self.irc_client.is_connected:
                    continue
                await self.api_client.ingest([], status={
                    "nick": self.irc_client.nick,
                    "server": self.config.irc_server,
                })
            except asyncio.CancelledError:
                break
            except Exception as exc:
                logger.error("Error in heartbeat loop: %s", exc)
            except Exception as exc:
                logger.error("Error in ingest flush loop: %s", exc)

    async def flush_ingest_buffer(self):
        """Flush available events in buffer to API with bounded retry."""
        batch: List[Dict[str, Any]] = []
        users = None
        async with self._ingest_lock:
            if not self._ingest_buffer and not self._users_dirty:
                return
            # Extract up to 200 events at a time
            while self._ingest_buffer and len(batch) < 200:
                batch.append(self._ingest_buffer.popleft())
            # A membership change rides along even when there is no
            # chat traffic: without this, a join in a quiet channel
            # would never reach the ui, and the list would go stale.
            # The snapshot is the whole state, not a delta, so the ui
            # can replace its list wholesale and never drift.
            if self._users_dirty:
                users = self.channel_state.snapshot_all()

        if not batch and users is None:
            return

        success = await self.api_client.ingest(batch, users=users)
        if not success:
            # Re-queue failed batch at front of deque (up to maxlen)
            async with self._ingest_lock:
                for item in reversed(batch):
                    self._ingest_buffer.appendleft(item)
            logger.warning(
                "Ingest batch failed (%d events). Re-queued; buffer size now %d",
                len(batch),
                len(self._ingest_buffer),
            )
            return
        if users is not None:
            # Only clear the dirty flag on a successful post: a failed
            # snapshot stays dirty and goes out with the next flush,
            # so no membership change is ever silently dropped.
            self._users_dirty = False

    async def _handle_np_command(self, mid: str, channel: str, text: str):
        """Run a consumed /np command: fetch now-playing and send the line.

        The command message itself is acked so it leaves the outbox; the
        result line goes out as a fresh message (id "" so the queue never
        acks a phantom id). Nothing playing, or an unreachable endpoint,
        means silence — no message, no error.
        """
        try:
            with_link = parse_np_command(text)
            data = await fetch_now_playing()
            line = format_np(data, bool(with_link))
            if line:
                self.send_queue.enqueue(
                    OutboundMessage(id="", channel=channel, text=line, kind="privmsg")
                )
                logger.info("np: sent now-playing line to %s", channel)
            else:
                logger.info("np: nothing playing, staying silent")
        except Exception as exc:
            logger.warning("np: command failed: %s", exc)
        finally:
            try:
                await self.api_client.ack([mid])
            except Exception as exc:
                logger.warning("np: ack failed for %s: %s", mid, exc)
            self._in_flight_ids.discard(mid)

    async def _handle_ai_command(self, mid: str, channel: str, text: str):
        """Run a consumed /ai command: submit, ack, poll+post separately.

        The prompt never reaches IRC as chat. The worker only answers
        (details.answer/summary -- see ai_command); the daemon polls
        the job status and posts the echo line, a 2s pause, then the
        answer to the originating channel itself. That polling runs as
        its own task: the outbox item is acked (and dropped from
        in-flight) right after submit, not held for the ~10min poll.
        A failed submit is reported in channel the same way (echo,
        pause, failure line) instead of silence. A bare /ai (empty
        prompt) is still consumed silently and logged.
        """
        prompt = ""
        job_id = None
        submit_error = None
        try:
            prompt = parse_ai_command(text) or ""
            if not prompt:
                logger.info("ai: empty /ai prompt in %s, consumed silently", channel)
            elif not channel:
                logger.warning("ai: /ai with no channel, not submitting")
            else:
                job_id, submit_error = await submit_ai_task(
                    self.config.bidipoqo_api_base,
                    self.config.bidipoqo_submit_token,
                    channel,
                    prompt,
                )
                if job_id:
                    logger.info(
                        "ai: submitted /ai from %s as bidipoqo job %s",
                        channel,
                        job_id,
                    )
                else:
                    logger.warning(
                        "ai: submit failed for %s: %s", channel, submit_error
                    )
        except Exception as exc:
            logger.warning("ai: command failed: %s", exc)
            if prompt and channel and not job_id and submit_error is None:
                submit_error = f"couldn't submit that task: {exc}"
        finally:
            try:
                await self.api_client.ack([mid])
            except Exception as exc:
                logger.warning("ai: ack failed for %s: %s", mid, exc)
            self._in_flight_ids.discard(mid)
        # ack is done; reporting happens in a separate task so a long
        # poll never holds the outbox item.
        if prompt and channel and job_id:
            self._spawn_ai_task(self._poll_and_post_ai(channel, prompt, job_id))
        elif prompt and channel and submit_error:
            failure = submit_error
            if not failure.lower().startswith("couldn't"):
                failure = f"couldn't submit that task ({failure})"
            self._spawn_ai_task(self._post_ai_result(channel, prompt, failure))

    def _spawn_ai_task(self, coro):
        """Track an /ai poll/post task; it removes itself when done."""
        task = asyncio.create_task(coro)
        self._ai_tasks.add(task)
        task.add_done_callback(self._ai_tasks.discard)
        return task

    async def _poll_and_post_ai(self, channel: str, prompt: str, job_id: str):
        """Poll a submitted /ai job, then post echo + answer/failure."""
        try:
            answer = await poll_ai_answer(
                self.config.bidipoqo_api_base,
                self.config.bidipoqo_submit_token,
                job_id,
            )
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.warning("ai: polling job %s failed: %s", job_id, exc)
            answer = f"couldn't check on that task: {exc}"
        await self._post_ai_result(channel, prompt, answer)

    async def _post_ai_result(self, channel: str, prompt: str, answer: str):
        """Post "ai task: <prompt>", pause 2s, then the answer lines.

        The echo line carries no " -- tacitus" tag: it is oz's own
        query, not tacitus output (oz, dec 11 2026). Answer/failure
        lines keep the tag (tagged_line/split_answer_lines append it
        without doubling). Fresh messages (id "" so the queue never
        acks a phantom id), like /np.
        """
        try:
            self.send_queue.enqueue(
                OutboundMessage(
                    id="",
                    channel=channel,
                    text=echo_line(prompt),
                    kind="privmsg",
                )
            )
            await asyncio.sleep(AI_POST_GAP_SEC)
            lines = split_answer_lines(answer)
            if not lines:
                lines = [tagged_line("that task came back with no answer")]
            for line in lines:
                self.send_queue.enqueue(
                    OutboundMessage(id="", channel=channel, text=line, kind="privmsg")
                )
            logger.info(
                "ai: posted result to %s (%d line(s))", channel, len(lines)
            )
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.warning("ai: posting result to %s failed: %s", channel, exc)

    async def _outbox_poll_loop(self):
        """
        Poll GET /outbox activity-aware (see OUTBOX_* constants):
        fast interval (OUTBOX_POLL_MS, default 300ms) inside the
        activity window, ramping to the 2.5s idle ceiling outside it.
        Period-based: the interval is measured from poll start, so
        request time overlaps it instead of stacking on top -- the old
        sleep-then-poll serial loop made every cycle sleep + ~0.7s
        request, which is how a 1.5-3s cadence produced a ~4.5s leg.
        """
        fast_interval = max(0.1, self.config.outbox_poll_ms / 1000.0)
        idle_interval = fast_interval

        while self._running:
            cycle_start = time.monotonic()
            try:
                # Skip polling if IRC socket is not ready to send
                if not self.irc_client.is_connected:
                    await asyncio.sleep(fast_interval)
                    continue

                items = await self.outbox_client.get_outbox()
                if items:
                    # something was queued: oz is at the keyboard,
                    # keep the fast window open and reset the ramp.
                    self._last_activity = time.monotonic()
                    idle_interval = fast_interval
                    new_msgs: List[OutboundMessage] = []
                    for item in items:
                        mid = str(item.get("id", ""))
                        if not mid or mid in self._in_flight_ids:
                            continue

                        # slash commands are consumed here, never sent as chat
                        text = str(item.get("text") or "")
                        kind = str(item.get("kind") or "privmsg")
                        # the ui sends kind "message" for normal chat lines
                        # (and "privmsg" is accepted too); anything else
                        # (action/join/part/raw) is never a slash command.
                        if kind in ("privmsg", "message") and parse_np_command(text) is not None:
                            self._in_flight_ids.add(mid)
                            asyncio.create_task(
                                self._handle_np_command(
                                    mid, str(item.get("channel", "")), text
                                )
                            )
                            continue

                        # /ai is consumed too: relayed to a tacitus worker
                        # via bidipoqo, never sent to IRC as chat (the
                        # worker only answers; the daemon polls the job
                        # and posts "ai task: ..." + the answer itself).
                        if kind in ("privmsg", "message") and parse_ai_command(text) is not None:
                            self._in_flight_ids.add(mid)
                            asyncio.create_task(
                                self._handle_ai_command(
                                    mid, str(item.get("channel", "")), text
                                )
                            )
                            continue

                        self._in_flight_ids.add(mid)
                        new_msgs.append(
                            OutboundMessage(
                                id=mid,
                                channel=item.get("channel", ""),
                                text=item.get("text", ""),
                                kind=item.get("kind", "privmsg"),
                                ts=item.get("ts"),
                                extra=item,
                            )
                        )

                    if new_msgs:
                        logger.info("Enqueued %d messages from outbox", len(new_msgs))
                        self.send_queue.enqueue_many(new_msgs)
            except asyncio.CancelledError:
                break
            except Exception as exc:
                logger.error("Error in outbox poll loop: %s", exc)
                idle_interval = OUTBOX_IDLE_MAX_SEC

            interval = next_outbox_interval(
                time.monotonic(), self._last_activity,
                idle_interval, fast_interval,
            )
            if interval > fast_interval:
                idle_interval = interval
            elapsed = time.monotonic() - cycle_start
            await asyncio.sleep(max(0.0, interval - elapsed))

    async def _irc_supervisor_loop(self):
        """
        Maintains persistent IRC connection with exponential backoff + jitter.
        """
        backoff = 1.0
        max_backoff = 60.0

        while self._running:
            start_time = time.monotonic()
            # A fresh connection means a fresh membership picture: the
            # users from the last connection may have left while we
            # were away, and NAMES on rejoin rebuilds it from scratch.
            # Clearing first (and marking dirty, so the empty snapshot
            # goes out) beats showing a stale list as current.
            if self.channel_state.clear_all():
                self._users_dirty = True
            try:
                logger.info(
                    "Connecting to IRC %s:%d...",
                    self.config.irc_server,
                    self.config.irc_port,
                )
                await self.irc_client.connect()
                # Run read loop until socket disconnects
                await self.irc_client.run_read_loop()

            except asyncio.CancelledError:
                break
            except Exception as exc:
                logger.error("IRC connection failure: %s", exc)

            if not self._running:
                break

            # If connection stayed alive for over 30s, reset backoff
            uptime = time.monotonic() - start_time
            if uptime > 30:
                backoff = 1.0

            # Calculate exponential backoff with jitter
            jitter = random.uniform(0.1, 1.0)
            wait_time = min(max_backoff, backoff + jitter)
            logger.info("Reconnecting to IRC in %.2f seconds...", wait_time)
            backoff = min(max_backoff, backoff * 2.0)

            try:
                await asyncio.sleep(wait_time)
            except asyncio.CancelledError:
                break

    async def start(self):
        """Start all daemon services."""
        logger.info("Starting IRC Bouncer Daemon...")
        self._running = True

        # Start rate-limited outbound send queue
        self.send_queue.start()

        # Start Drive archiver if configured
        if self.drive_archiver:
            self.drive_archiver.start()

        # Start background workers
        self._tasks.append(asyncio.create_task(self._irc_supervisor_loop()))
        self._tasks.append(asyncio.create_task(self._ingest_flush_loop()))
        self._tasks.append(asyncio.create_task(self._outbox_poll_loop()))
        self._tasks.append(asyncio.create_task(self._heartbeat_loop()))

        logger.info("All daemon tasks started. Running.")

    async def stop(self):
        """Gracefully shut down daemon."""
        if not self._running:
            return

        logger.info("Graceful shutdown initiated...")
        self._running = False
        self._shutdown_event.set()

        # Cancel background tasks (including any /ai polls still
        # waiting on a worker -- shutdown does not wait out the poll)
        for task in list(self._tasks) + list(self._ai_tasks):
            if not task.done():
                task.cancel()

        await asyncio.gather(*self._tasks, return_exceptions=True)
        self._tasks.clear()
        await asyncio.gather(*list(self._ai_tasks), return_exceptions=True)

        # Stop send queue
        await self.send_queue.stop()

        # Flush any active burst buffers into the ingest buffer
        await self.burst_manager.flush_all()

        # Final flush of pending inbound events
        logger.info("Performing final flush of inbound events...")
        try:
            await self.flush_ingest_buffer()
        except Exception as exc:
            logger.warning("Error during final ingest flush: %s", exc)

        # Stop Drive archiver
        if self.drive_archiver:
            await self.drive_archiver.stop()

        # Disconnect IRC
        await self.irc_client.disconnect()
        logger.info("IRC Bouncer Daemon stopped cleanly.")

    async def run_forever(self):
        """Run until stop() is called or shutdown event is set."""
        await self.start()
        await self._shutdown_event.wait()
