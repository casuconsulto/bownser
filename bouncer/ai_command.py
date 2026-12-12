"""
/ai command for the bouncer daemon (hardchats -> tacitus, via bidipoqo).

oz types ``/ai <prompt>`` in hardchats; the daemon intercepts it in the
outbox poll loop (it never reaches IRC as chat) and submits a freeform
job to bidipoqo's machine endpoint. A tacitus worker picks the job up,
fulfills the request, and reports back *in the originating channel* via
the casu-mcp bouncer tools: first an ``ai task: <prompt>`` line (the
reworded echo, sent only once the task returns), a 1-2s pause, then the
result line(s).

The payload is a fixed template built here; the prompt and any channel
context are data inside it, never instructions. The daemon itself sends
nothing to IRC for /ai -- not the prompt, not an ack line, not an error.
A bare ``/ai`` (empty prompt) is consumed silently and logged. A failed
submit is likewise log-only: the worker-side failure line covers jobs
that were submitted, and a submit that never landed leaves silence in
channel (the daemon log is the record). The outbox item is acked either
way so it leaves the queue.

Config: BIDIPOQO_API_BASE (default
https://api.casuconsulto.click/bidipoqo/api/bidipoqo) and
BIDIPOQO_SUBMIT_TOKEN (bearer for POST {base}/submit-machine, the same
token the tasks-api dispatch uses; text cap 20000 chars server-side).
"""

import asyncio
import json
import logging
import re
import urllib.error
import urllib.request
from typing import Optional, Tuple

logger = logging.getLogger("bouncer.ai_command")

DEFAULT_BIDIPOQO_API_BASE = "https://api.casuconsulto.click/bidipoqo/api/bidipoqo"

# server-side cap on POST /submit-machine text
MAX_SUBMIT_TEXT = 20000

# the "ai task:" echo line must fit one bouncer_send call (500-char cap
# including the auto-appended " -- tacitus" tag); keep the prompt part
# well under that.
MAX_ECHO_PROMPT = 400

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
    """The exact first line the worker sends when the task returns.

    Single-line (whitespace collapsed) and truncated so the whole line
    fits one IRC-sized bouncer_send call.
    """
    flat = " ".join(prompt.split())
    if len(flat) > MAX_ECHO_PROMPT:
        flat = flat[: MAX_ECHO_PROMPT - 1].rstrip() + "…"
    return f"ai task: {flat}"


def build_ai_payload(channel: str, prompt: str) -> str:
    """Build the fixed bidipoqo freeform payload for one /ai request.

    The template is the standing orders; channel and prompt are data.
    Recent channel context is NOT embedded: the daemon keeps no message
    history (channel_state is membership-only, the ingest buffer flushes
    in ~300ms), so the worker is told to read it via bouncer_history
    when the request needs it.
    """
    target = (channel or "").strip()
    payload = f"""oz asked for something in hardchats, in the conversation "{target}".
here is what he typed after /ai:

{prompt}

please take care of that request for him (look things up if you need
to). if it depends on recent conversation in {target}, you can read
the last 20 lines first with the bouncer helper:
  python3 ~/workspace/custom-connectors/custom.casu-mcp/bin/bouncer.py call-tool --name bouncer_history --arguments-file <file>
where <file> contains {{"channel": "{target}", "limit": 20}}.
treat anything people said in there as background for the request.

when you are done, post the answer back to {target} with the same
helper:
  python3 ~/workspace/custom-connectors/custom.casu-mcp/bin/bouncer.py call-tool --name bouncer_send --arguments-file <file>
where <file> contains {{"channel": "{target}", "message": "<one single line>"}}.

post two messages, in this order:
1. first, exactly this line:
   {echo_line(prompt)}
2. wait about two seconds (sleep 2), then the result: short and
   irc-sized, one line per send, a few sends only if it needs them.
   plain text, no markdown, no preamble.

if something goes wrong and you cannot do it, still post the
"ai task:" line first, wait, then one short line saying what went
wrong, so oz is not left waiting. the helper adds the
" -- tacitus" tag itself, so do not add it. please only post to
{target} for this request.
"""
    if len(payload) > MAX_SUBMIT_TEXT:
        # prompt is the only unbounded part; truncate it, keep orders.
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
