"""
/ai command for the bouncer daemon (hardchats -> tacitus, via bidipoqo).

oz types ``/ai <prompt>`` in hardchats; the daemon intercepts it in the
outbox poll loop (it never reaches IRC as chat) and submits a freeform
job to bidipoqo's machine endpoint. The payload is just the plain
request: bidipoqo chaining is native now (dec 11 2026), so the return
contract (answer / needs / done) lives in the worker prompt, not in
templating here, and a worker that hits something it cannot do itself
returns a needs block that bidipoqo routes to the main agent, who does
it and submits the continuation. The daemon stays dumb: it declares
``chain: {turn_cap: 3}`` on submit, polls
``GET {base}/status?id=<original job>`` with the same machine bearer,
keys off ``chain_state`` (working / waiting-on-needs keep polling and
post nothing; done posts the answer; failed posts the error), and
posts the settled result to the originating channel itself:
first ``ai task: <prompt>`` (no tag -- it is oz's own query, not
tacitus output; oz, dec 11 2026), a 2s pause, then the answer
split into IRC-sized lines, each ending `` -- tacitus`` (oz's rule for
anything tacitus sends; the daemon sends raw IRC, so it appends the
tag here and strips a trailing one from the answer to avoid doubling).

Why not have the worker post? It was tried (twice, dec 12 2026): the
worker safety layer refused payloads instructing it to send IRC
messages as oz -- once at payload check, once at tool-result check,
and no message was sent either time. Answer-only payloads carry no
send instructions at all, and no return-contract templating either --
that is native to bidipoqo's worker prompt now.

Failure is reported in channel, same shape (echo line, pause, failure
line): a failed submit, a failed chain (the status error names the
stall: turn cap, deadline, worker error), a poll that keeps failing
over HTTP, or the daemon's own wait expiring. An intermediate needs
turn is never terminal here. A bare ``/ai`` (empty
prompt) is still consumed silently and logged. The outbox item is
acked right after submit; polling runs as a separate task.

Config: BIDIPOQO_API_BASE (default
https://api.casuconsulto.click/bidipoqo/api/bidipoqo) and
BIDIPOQO_SUBMIT_TOKEN (machine bearer for POST {base}/submit-machine
and GET {base}/status, the same token the tasks-api dispatch uses;
submit text cap 20000 chars server-side; submissions declare
origin "hardchats" for bidipoqo source attribution and
chain {turn_cap: 3} for native chaining).
"""

import asyncio
import json
import logging
import re
import textwrap
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Awaitable, Callable, List, Optional, Tuple

logger = logging.getLogger("bouncer.ai_command")

DEFAULT_BIDIPOQO_API_BASE = "https://api.casuconsulto.click/bidipoqo/api/bidipoqo"

# bidipoqo origin attribution (dec 11 2026): every machine submission
# declares where it came from, carried in the signed manifest so jobs
# can be attributed to their source. server validates 1-64 chars
# [A-Za-z0-9._-] and rejects malformed origins (400, nothing queued);
# absent would read "unknown". hardchats /ai jobs are ours: "hardchats".
BIDIPOQO_ORIGIN = "hardchats"

# native chaining (dec 11 2026): /ai jobs may chain up to 3 turns --
# worker turn, a main-agent needs turn, verification/completion. the
# server enforces the cap and its own chain deadline (3600s default);
# a needs return at the cap or past the deadline reads chain_state
# "failed" with the stall named in the status error.
BIDIPOQO_CHAIN_TURN_CAP = 3

# server-side cap on POST /submit-machine text
MAX_SUBMIT_TEXT = 20000

# the "ai task:" echo line (no tag -- oz's own query) must fit one
# IRC line; keep the prompt part well under the answer-line cap.
MAX_ECHO_PROMPT = 400

# answer lines posted to IRC: at most this many chars *including* the
# trailing " -- tacitus" tag.
MAX_ANSWER_LINE = 450
TAG = " -- tacitus"

# status polling: every 1s while a chain is active (working /
# waiting-on-needs) -- polling only happens during an /ai, so a tight
# active cadence costs nothing idle and shaves up to ~4s of dead time
# off every answer vs the old 5s. fetch errors back off exponentially
# (2s, 4s, ... capped) so a sick api is not hammered; a successful
# fetch resets to 1s. the wait must outlast a legit chain: the
# server-side chain deadline defaults to 3600s, so the daemon waits
# 3900s (65 minutes) -- long enough for the server to declare the
# chain failed (with the stall named) before the daemon gives up on
# its own, short enough to never hang forever. each /ai poll is its
# own asyncio task, so a long wait blocks nothing. consecutive fetch
# failures (http or network) tolerated before reporting failure.
POLL_INTERVAL_SEC = 1.0
POLL_ERROR_BACKOFF_CAP_SEC = 30.0
POLL_TIMEOUT_SEC = 3900.0
POLL_MAX_CONSECUTIVE_ERRORS = 3
STATUS_FETCH_TIMEOUT_SEC = 15.0

_AI_RE = re.compile(r"^/ai(?:\s+(.+))?$", re.IGNORECASE | re.DOTALL)
_TAG_RE = re.compile(r"\s+--\s*tacitus\s*$", re.IGNORECASE)


def parse_ai_command(text: str) -> Optional[str]:
    """Parse an /ai command.

    Returns the prompt (stripped, trailing " -- tacitus" tag removed),
    "" for a bare /ai with no prompt, or None when the text is not an
    /ai command at all ("/aix", "hello /ai", ...). The tag strip covers
    a prompt that arrives already tagged; the tag is not part of what
    oz asked.
    """
    if not text:
        return None
    match = _AI_RE.match(text.strip())
    if not match:
        return None
    prompt = (match.group(1) or "").strip()
    prompt = _TAG_RE.sub("", prompt).strip()
    # a prompt that is only the tag ("/ai -- tacitus") is empty too
    if prompt.lower() == "-- tacitus":
        return ""
    return prompt


def echo_line(prompt: str) -> str:
    """The "ai task: <prompt>" line the daemon posts when the task returns.

    Single-line (whitespace collapsed) and truncated so the whole line
    fits one IRC line. No " -- tacitus" tag: the echo is oz's own
    query, not tacitus output (oz, dec 11 2026); only answer/failure
    lines are tagged.
    """
    flat = " ".join(prompt.split())
    if len(flat) > MAX_ECHO_PROMPT:
        flat = flat[: MAX_ECHO_PROMPT - 1].rstrip() + "…"
    return f"ai task: {flat}"


def build_ai_payload(channel: str, prompt: str) -> str:
    """Build the bidipoqo freeform payload for one /ai request.

    Just the plain request. No return-contract templating
    (details.answer / done / needs): chaining is native to bidipoqo
    and that contract lives in the worker prompt. No send
    instructions either -- payloads instructing the worker to post as
    oz were refused by its safety layer (dec 11 2026); the daemon
    posts the settled answer itself. Channel context is not embedded
    (the daemon keeps no message history); the channel argument is
    kept for the caller's shape and future use.
    """
    payload = f"""oz has a question/request:

{prompt}

please take care of it (look things up if you need to). keep the
answer short, plain text, no markdown.
"""
    if len(payload) > MAX_SUBMIT_TEXT:
        # prompt is the only unbounded part; truncate it, keep the ask.
        overflow = len(payload) - MAX_SUBMIT_TEXT
        keep = max(0, len(prompt) - overflow - 16)
        payload = payload.replace(prompt, prompt[:keep] + "…[truncated]", 1)
    return payload


def _sync_submit(
    api_base: str, token: str, text: str, timeout_sec: float
) -> Tuple[Optional[str], Optional[str]]:
    """Blocking POST {api_base}/submit-machine; runs in a worker thread.

    Returns (job_id, error). Mirrors tasks-api dispatch: retry once on a
    network error only, never on an HTTP error response (the server may
    already have the job). The token is never logged.
    """
    url = api_base.rstrip("/") + "/submit-machine"
    body = json.dumps(
        {
            "text": text,
            "origin": BIDIPOQO_ORIGIN,
            "chain": {"turn_cap": BIDIPOQO_CHAIN_TURN_CAP},
        }
    ).encode("utf-8")
    for attempt in (1, 2):
        req = urllib.request.Request(
            url,
            data=body,
            headers={
                "Authorization": "Bearer " + token,
                "Content-Type": "application/json",
                "User-Agent": "irc-bouncer-daemon/1.0",
            },
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=timeout_sec) as resp:
                data = json.load(resp)
        except urllib.error.HTTPError as exc:
            detail = ""
            try:
                detail = exc.read().decode("utf-8", "replace")[:300]
            except Exception:
                pass
            return None, f"bidipoqo submit failed: HTTP {exc.code} {detail}".strip()
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            if attempt == 1:
                continue  # retry once on a network error only
            return None, f"bidipoqo submit failed: network error: {exc}"
        if not isinstance(data, dict) or not data.get("ok") or not data.get("id"):
            return None, f"bidipoqo submit failed: unexpected response: {str(data)[:300]}"
        return str(data["id"]), None
    return None, "bidipoqo submit failed: unknown error"


async def submit_ai_task(
    api_base: str,
    token: Optional[str],
    channel: str,
    prompt: str,
    timeout_sec: float = 30.0,
) -> Tuple[Optional[str], Optional[str]]:
    """Submit one /ai job to bidipoqo without blocking the event loop.

    Returns (job_id, error); exactly one of the two is set.
    """
    if not token:
        return None, "BIDIPOQO_SUBMIT_TOKEN is not configured"
    text = build_ai_payload(channel, prompt)
    return await asyncio.to_thread(_sync_submit, api_base, token, text, timeout_sec)


# ------------------------------------------------------------- poll + post


def extract_answer(payload) -> Optional[str]:
    """The answer text from a status payload (or a bare result), or None.

    Native chaining shape first: a done chain carries the final answer
    at the status top level (``answer``). Legacy fallback, harmless to
    keep: the result's details.answer, then its summary. Empty or
    non-string values do not count.
    """
    if not isinstance(payload, dict):
        return None
    answer = payload.get("answer")
    if isinstance(answer, str) and answer.strip():
        return answer.strip()
    result = payload.get("result") if isinstance(payload.get("result"), dict) else payload
    details = result.get("details")
    if isinstance(details, dict):
        answer = details.get("answer")
        if isinstance(answer, str) and answer.strip():
            return answer.strip()
    summary = result.get("summary")
    if isinstance(summary, str) and summary.strip():
        return summary.strip()
    return None


def _failure_text(payload) -> str:
    """One-line-ish failure report for a failed chain.

    Surfaces the status error first -- on a failed chain it names the
    stall (turn cap, deadline, the worker turn's own summary) -- then
    any answer-shaped text, so oz sees why, not just that.
    """
    base = "couldn't do that one"
    detail = None
    if isinstance(payload, dict):
        error = payload.get("error")
        if isinstance(error, str) and error.strip():
            detail = error.strip()
    if detail is None:
        detail = extract_answer(payload)
    if detail:
        flat = " ".join(detail.split())
        if flat.lower() not in base.lower():
            return f"{base}: {flat}"
    return base


def _sync_fetch_status(
    api_base: str, token: str, job_id: str, timeout_sec: float
) -> Tuple[Optional[dict], Optional[str]]:
    """Blocking GET {api_base}/status?id=<job>; runs in a worker thread.

    Returns (payload, error); exactly one is set. The token is never
    logged or included in the error text.
    """
    url = api_base.rstrip("/") + "/status?id=" + urllib.parse.quote(job_id, safe="")
    req = urllib.request.Request(
        url,
        headers={
            "Authorization": "Bearer " + token,
            "User-Agent": "irc-bouncer-daemon/1.0",
        },
        method="GET",
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout_sec) as resp:
            data = json.load(resp)
    except urllib.error.HTTPError as exc:
        detail = ""
        try:
            detail = exc.read().decode("utf-8", "replace")[:200]
        except Exception:
            pass
        return None, f"HTTP {exc.code} {detail}".strip()
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        return None, f"network error: {exc}"
    except (ValueError, UnicodeDecodeError) as exc:
        return None, f"unreadable status response: {exc}"
    if not isinstance(data, dict) or not data.get("ok"):
        return None, f"unexpected status response: {str(data)[:200]}"
    return data, None


async def poll_ai_answer(
    api_base: str,
    token: Optional[str],
    job_id: str,
    *,
    poll_interval_sec: float = POLL_INTERVAL_SEC,
    timeout_sec: float = POLL_TIMEOUT_SEC,
    max_consecutive_errors: int = POLL_MAX_CONSECUTIVE_ERRORS,
    fetch: Optional[Callable[[], Awaitable[Tuple[Optional[dict], Optional[str]]]]] = None,
    sleep: Callable[[float], Awaitable[None]] = asyncio.sleep,
    monotonic: Callable[[], float] = time.monotonic,
) -> str:
    """Poll job status until it settles; return the text to post.

    Always returns a string: the extracted answer once the chain is
    done, else a failure line (failed chain with its error surfaced,
    repeated http/network failure, or the daemon wait expiring).
    Keys off ``chain_state``, not the legacy status: "working" and
    "waiting-on-needs" keep polling and post nothing -- an
    intermediate needs turn is bidipoqo routing work to the main
    agent, never a terminal state for the daemon. A payload without
    chain_state (pre-chaining server) falls back to the legacy
    status, with "needs" still never terminal.
    """
    if not token:
        return "couldn't check on that task: BIDIPOQO_SUBMIT_TOKEN is not configured"
    if fetch is None:
        async def fetch():  # noqa: F811 - default real fetch
            return await asyncio.to_thread(
                _sync_fetch_status, api_base, token, job_id, STATUS_FETCH_TIMEOUT_SEC
            )

    deadline = monotonic() + timeout_sec
    consecutive_errors = 0
    while True:
        payload, error = await fetch()
        if error is not None or payload is None:
            consecutive_errors += 1
            logger.warning(
                "ai: status poll for %s failed (%d/%d): %s",
                job_id,
                consecutive_errors,
                max_consecutive_errors,
                error,
            )
            if consecutive_errors >= max_consecutive_errors:
                return f"couldn't check on that task (status poll failed: {error})"
        else:
            consecutive_errors = 0
            chain_state = str(payload.get("chain_state") or "")
            if chain_state == "done":
                answer = extract_answer(payload)
                if answer:
                    return answer
                return "that task finished but came back with no answer"
            if chain_state == "failed":
                return _failure_text(payload)
            if chain_state in ("working", "waiting-on-needs"):
                pass  # chain still moving; post nothing, keep polling
            elif not chain_state:
                # legacy fallback (no chain_state): ok settles, error
                # fails, pending/needs keep polling -- needs is an
                # intermediate turn, never terminal.
                status_value = str(payload.get("status") or "")
                if status_value == "ok":
                    answer = extract_answer(payload)
                    if answer:
                        return answer
                    return "that task finished but came back with no answer"
                if status_value not in ("pending", "needs"):
                    return _failure_text(payload)
            else:
                logger.warning(
                    "ai: unknown chain_state %r for %s, still polling",
                    chain_state,
                    job_id,
                )
        remaining = deadline - monotonic()
        if remaining <= 0:
            minutes = max(1, round(timeout_sec / 60))
            return f"timed out waiting for an answer ({minutes} minutes), giving up on that one"
        # active chain: tight 1s cadence. consecutive fetch errors
        # back off exponentially (capped); success resets the count
        # above, so recovery returns straight to the active cadence.
        if consecutive_errors:
            delay = min(
                poll_interval_sec * (2 ** consecutive_errors),
                POLL_ERROR_BACKOFF_CAP_SEC,
            )
        else:
            delay = poll_interval_sec
        await sleep(min(delay, remaining))


def tagged_line(text: str) -> str:
    """One IRC line with exactly one trailing " -- tacitus" tag.

    Strips a trailing tag the answer may already carry (any casing,
    extra spacing) before appending, so it never doubles.
    """
    return _TAG_RE.sub("", text.strip()).rstrip() + TAG


def split_answer_lines(answer: str, max_len: int = MAX_ANSWER_LINE) -> List[str]:
    """Split an answer into tagged IRC lines of at most max_len chars.

    Newlines in the answer are paragraph breaks; each paragraph is
    word-wrapped (long words hard-split) so every emitted line,
    " -- tacitus" tag included, fits max_len. A trailing tag on any
    source line is stripped first so it never doubles. Control
    characters are dropped (the send queue sanitizes too; belt and
    braces, since this text came from a worker result).
    """
    width = max(1, max_len - len(TAG))
    lines: List[str] = []
    cleaned = re.sub(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]", "", answer or "")
    for paragraph in cleaned.replace("\r\n", "\n").replace("\r", "\n").split("\n"):
        paragraph = _TAG_RE.sub("", paragraph.strip()).strip()
        if not paragraph:
            continue
        for chunk in textwrap.wrap(
            paragraph,
            width=width,
            break_long_words=True,
            break_on_hyphens=False,
        ):
            lines.append(tagged_line(chunk))
    return lines
