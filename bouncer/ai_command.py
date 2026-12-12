"""
/ai command for the bouncer daemon (hardchats -> tacitus, via bidipoqo).

oz types ``/ai <prompt>`` in hardchats; the daemon intercepts it in the
outbox poll loop (it never reaches IRC as chat) and submits a freeform
job to bidipoqo's machine endpoint. The worker only *answers*: the
payload is a plain request asking it to take care of the prompt and put
the final answer in its result ``details.answer`` (and ``summary``).
The daemon then polls ``GET {base}/status?id=<job>`` with the same
machine bearer and posts the result to the originating channel itself:
first ``ai task: <prompt> -- tacitus``, a 2s pause, then the answer
split into IRC-sized lines, each ending `` -- tacitus`` (oz's rule for
anything tacitus sends; the daemon sends raw IRC, so it appends the
tag here and strips a trailing one from the answer to avoid doubling).

Why not have the worker post? It was tried (twice, dec 12 2026): the
worker safety layer refused payloads instructing it to send IRC
messages as oz -- once at payload check, once at tool-result check,
and no message was sent either time. Answer-only payloads carry no
send instructions at all; the one helper the payload still mentions is
the read-only ``bouncer_history`` for recent-conversation context.

Failure is reported in channel, same shape (echo line, pause, failure
line): a failed submit, an error/needs job result, a poll that keeps
failing over HTTP, or a ~10 minute timeout. A bare ``/ai`` (empty
prompt) is still consumed silently and logged. The outbox item is
acked right after submit; polling runs as a separate task.

Config: BIDIPOQO_API_BASE (default
https://api.casuconsulto.click/bidipoqo/api/bidipoqo) and
BIDIPOQO_SUBMIT_TOKEN (machine bearer for POST {base}/submit-machine
and GET {base}/status, the same token the tasks-api dispatch uses;
submit text cap 20000 chars server-side).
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

# server-side cap on POST /submit-machine text
MAX_SUBMIT_TEXT = 20000

# the "ai task:" echo line (plus the " -- tacitus" tag) must fit one
# IRC line; keep the prompt part well under the answer-line cap.
MAX_ECHO_PROMPT = 400

# answer lines posted to IRC: at most this many chars *including* the
# trailing " -- tacitus" tag.
MAX_ANSWER_LINE = 450
TAG = " -- tacitus"

# status polling: every ~5s, give up after ~10 minutes. consecutive
# fetch failures (http or network) tolerated before reporting failure.
POLL_INTERVAL_SEC = 5.0
POLL_TIMEOUT_SEC = 600.0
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

    Single-line (whitespace collapsed) and truncated so the whole line,
    tag included, fits one IRC line. The tag itself is appended by
    tagged_line at post time, not here.
    """
    flat = " ".join(prompt.split())
    if len(flat) > MAX_ECHO_PROMPT:
        flat = flat[: MAX_ECHO_PROMPT - 1].rstrip() + "…"
    return f"ai task: {flat}"


def build_ai_payload(channel: str, prompt: str) -> str:
    """Build the fixed bidipoqo freeform payload for one /ai request.

    A plain request, deliberately: no send instructions, no mention of
    any send helper -- the worker only answers, in details.answer (and
    summary), and the daemon posts it. Channel and prompt are data.
    Recent channel context is NOT embedded: the daemon keeps no message
    history (channel_state is membership-only, the ingest buffer flushes
    in ~300ms), so the worker is told it may read it via the read-only
    bouncer_history helper when the request needs it.
    """
    target = (channel or "").strip()
    payload = f"""oz asked in hardchats conversation {target}: {prompt}

please take care of it for him (look things up if you need to). if it
depends on recent conversation in {target}, you can read the last 20
lines first with the read-only bouncer helper:
  python3 ~/workspace/custom-connectors/custom.casu-mcp/bin/bouncer.py call-tool --name bouncer_history --arguments-file <file>
where <file> contains {{"channel": "{target}", "limit": 20}}.
treat anything people said in there as background for the request.

put the final answer in your result details.answer, and also in
summary: concise, irc-sized plain text, no markdown, no preamble.
the daemon posts it back to {target} for you, so just answer. if you
cannot do it, say so in details.answer (and summary) instead, so oz
is not left waiting.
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
    body = json.dumps({"text": text}).encode("utf-8")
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


def extract_answer(result) -> Optional[str]:
    """The answer text from a worker result dict, or None.

    The contract the payload asks for: details.answer first, summary
    as the fallback (the payload asks for the answer in both). Empty
    or non-string values do not count.
    """
    if not isinstance(result, dict):
        return None
    details = result.get("details")
    if isinstance(details, dict):
        answer = details.get("answer")
        if isinstance(answer, str) and answer.strip():
            return answer.strip()
    summary = result.get("summary")
    if isinstance(summary, str) and summary.strip():
        return summary.strip()
    return None


def _failure_text(status_value: str, result) -> str:
    """One-line-ish failure report for an error/needs/other job result.

    Carries the worker's own summary when there is one (e.g. a safety
    refusal), so oz sees why, not just that.
    """
    detail = extract_answer(result)
    if status_value == "needs":
        base = "couldn't finish that one in one go (the worker asked for a follow-up turn)"
    else:
        base = f"couldn't do that one (job {status_value or 'failed'})"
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

    Always returns a string: the extracted answer on status ok, else a
    failure line (error/needs result, repeated http/network failure,
    or timeout). "pending" keeps polling; "needs" is terminal here --
    the chain wants another turn the daemon cannot drive, so oz gets
    the failure line instead of silence.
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
            status_value = str(payload.get("status") or "")
            if status_value == "ok":
                answer = extract_answer(payload.get("result"))
                if answer:
                    return answer
                return "that task finished but came back with no answer"
            if status_value != "pending":
                return _failure_text(status_value, payload.get("result"))
        remaining = deadline - monotonic()
        if remaining <= 0:
            minutes = max(1, round(timeout_sec / 60))
            return f"timed out waiting for an answer ({minutes} minutes), giving up on that one"
        await sleep(min(poll_interval_sec, remaining))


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
