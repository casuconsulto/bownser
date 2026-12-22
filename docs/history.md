# history / design notes

the pre-pass README, relocated verbatim during the newcomer readme
pass. it documents the original python daemon in full detail —
burst/art collapsing, the shadow art model, outbox long-poll
fallback cadence, slash commands, archive endpoints and migration
shapes, the kv stale-key prune policy, windows autorun — much of
which the go daemon carries forward. operational details (hosts,
dates, deploy state) may be stale; `../STATUS.md` and `../go/API.md`
are the current record.

---

# Bownser (`irc-bouncer`)

[![License: WTFPL](https://img.shields.io/badge/License-WTFPL-brightgreen.svg)](LICENSE)
[![Python 3.11+](https://img.shields.io/badge/Python-3.11%2B-blue.svg)]()
[![Zero External Dependencies](https://img.shields.io/badge/Dependencies-Zero%20(Stdlib)-success.svg)]()
[![Vercel KV](https://img.shields.io/badge/Sync-Vercel%20KV%20%2F%20Upstash-black.svg)]()

A resilient, zero-dependency Python 3.11+ daemon that maintains a persistent IRC connection, ingests incoming traffic to a Vercel serverless API backed by KV storage, and polls/consumes an outbound message queue with anti-flood rate pacing and command injection sanitization.

Decoupled from `extendobot` so it can run locally or be moved to a remote VM/container without code modifications.

## Web frontend

The browser UI for this daemon lives in `web/` in this repo: a static
client at `/hardchats` plus serverless API routes at `/api/bouncer/*`,
backed by Vercel KV / Upstash Redis. See `web/README.md` for the setup
(KV store, env vars, deploy) — the daemon talks to it over
`POST /ingest`, `GET /outbox`, and `POST /ack`.

---

## Architecture & Features

```
               +-------------------------------------------+
               |             IRC Network                   |
               | (Libera.Chat / OFTC / custom IRCd)        |
               +---------------------+---------------------+
                                     | TLS (SNI) + SASL
                                     v
                       +---------------------------+
                       |      irc-bouncer          |
                       |  - Reconnect Loop         |
                       |  - Ingest Batch Buffer    |
                       |  - Rate-Limited Outbox    |
                       |  - NDJSON Daily Logger    |
                       +-------+-----------+-------+
                               |           ^
            POST /ingest (Batch)|           | GET /outbox + POST /ack
                               v           |
                       +---------------------------+
                       | Vercel Serverless API     |
                       | (casuconsulto.click/api)  |
                       +---------------------------+
```

1. **Persistent Connection & Auto-Reconnect Loop:**
   - Native TLS socket with SNI (`ssl.create_default_context()`).
   - SASL PLAIN authentication handshake and NickServ support.
   - PING/PONG keepalive handling and channel auto-join on reconnect.
   - Exponential backoff with random jitter (`1s` -> `2s` -> `4s` ... up to `60s`), resetting after 30 seconds of stable uptime.

2. **Inbound Buffering, Burst Detection & Ingest (`POST /ingest`):**
   - Captures `PRIVMSG`, `NOTICE`, `JOIN`, `PART`, `QUIT`, `NICK`, `TOPIC` (and RPL_TOPIC `332`), and `MODE` events.
   - **Burst Detection & ANSI Art Collapsing**: Buffers rapid consecutive messages from a user within a configurable window (`BURST_WINDOW_SEC=1.5`). Detects Unicode block art (`[\u2500-\u259F\u25A0-\u25FF]`), dense mIRC color floods, repeated divider lines, and low-alpha ASCII art figures, collapsing the entire flood into a single summary line (`[ansi art block: N lines from user]`) before ingestion. The summary carries `is_art`, `burst_count` (the true line count), and `art_lines`: the collapsed lines raw as received, IRC codes/leading spaces/blank lines intact, capped at 100 lines / 600 chars per line / 32k chars total (truncated past the caps; `burst_count` is not). Single-line art keeps its own text with `is_art` set and no `art_lines`.
   - Raw full events remain preserved in local daily NDJSON cold storage while keeping Vercel KV and the web UI clean. The art summary is appended to the NDJSON log too (with daemon-internal `art_ids` naming the collapsed raw events, stripped before ingest), so the archive below can serve the same collapsed block in scrollback.
   - **Shadow Art Model**: A tiny logistic-regression classifier (`bouncer/art_model.py`, weights in `bouncer/art_model_weights.json`, trained by `tools/train_art_model.py`) scores every burst beside the rules and appends rule verdict, model score/verdict, agreement, and capped lines to `logs/art-model-shadow.ndjson` (10MB cap, one rotated generation). It decides nothing user-visible; disagreements accumulate there for review/labeling, and promotion to voting is a separate evidence-based call. Scoring failure disables shadow scoring for the process and classification proceeds rules-only. Disable instantly with `ART_MODEL_SHADOW_ENABLED=false`. Review disagreements with e.g. `jq 'select(.agree == false)' logs/art-model-shadow.ndjson`.
   - **ANSI Art Viewer (hardchats UI):** A summary carrying `art_lines` renders in hardchats as a link (`ansi art block: N lines`, 44px tap target) that opens an in-place overlay showing just the block — black ground, exact lines including blanks, full IRC color, fit-to-width sizing with an 8px floor (wide art scrolls sideways, tall art vertically), x/backdrop/esc to close. The same link works in archive scrollback and search results, since archive rows carry `is_art`/`burst_count`/`art_lines` through the hub archive proxy. Summaries from before `art_lines` existed degrade to plain text. UI details: `web/hardchats/README.md`.
   - Formats structured payloads `{ id, ts, type, channel, nick, target, text }`.
   - Batches events every `INGEST_FLUSH_MS` (default `300ms`).
   - Bounded in-memory retry buffer (capped at `MAX_INGEST_BUFFER_SIZE=5000` events) prevents memory exhaustion and drops oldest items only under sustained API outages without crashing the IRC socket.

3. **Outbound Queue Consumption (`GET /outbox` + `POST /ack`):**
   - Long-polls `GET ${BOUNCER_API_BASE}/outbox?wait=25` (go daemon, dec 18 2026 sweep item 8): the hardchats relay holds an empty outbox against its direct sqlite store and wakes the request the moment a send lands, so idle cost is one held request per 25s and send latency is network speed, not a poll interval. A relay that answers empty without holding (pre-long-poll / kv-rest fallback) is detected from the short hold and the daemon falls back to the old activity-aware cadence — every `OUTBOX_POLL_MS` (default `300ms`) for 180s after chat activity, ramping `+400ms`/poll to a `2500ms` idle ceiling — so deploy order does not matter and a short-answering server is never hammered. The outbox client holds a dedicated keep-alive connection (ingest/ack use another) with a 40s timeout sized past the 25s hold.
   - Handles payloads of `{ id, ts, channel, text, kind }` (`privmsg`, `action`, `join`, `part`, `raw`).
   - **Anti-Flood Rate Limiter:** Strictly paces commands according to `IRC_SEND_DELAY_MS` (default `700ms`) to avoid IRC `Excess Flood` server disconnects.
   - **Command Injection Prevention:** Strips null bytes, splits multi-line messages safely across distinct protocol lines, and prevents CRLF header injection.
   - **Acknowledgment & Echo:** Calls `POST ${BOUNCER_API_BASE}/ack` with sent IDs and mirrors confirmed sent messages back into the ingest buffer/log for optimistic UI synchronization.
   - **Slash Commands (consumed by the daemon, never sent as chat):** `/np [true]` sends the la.playa now-playing line. `/ai <prompt>` relays the plain prompt via bidipoqo (`POST ${BIDIPOQO_API_BASE}/submit-machine`, origin `hardchats`, native chaining with `chain: {turn_cap: 3}` -- a worker that hits something it cannot do returns a needs block bidipoqo routes to the main agent, who does it and submits the continuation; no return-contract templating in the payload). The daemon polls `GET ${BIDIPOQO_API_BASE}/status?id=<original job>` with the machine bearer, keys off `chain_state` (working/waiting-on-needs keep polling, post nothing; done posts the answer; failed posts the error naming the stall), and posts back in the same conversation (`ai task: <prompt>` with no tag -- it is oz's own query, not tacitus output -- a 2s pause, then the answer in <=450-char lines each ending ` -- tacitus`). The daemon wait (65m) outlasts the server chain deadline (3600s) so a stalled chain fails server-side with the stall named. Failures (submit, failed chain, poll, timeout) are reported in channel the same way; a bare `/ai` is consumed silently. See `bouncer/ai_command.py`.

4. **Cold Log Archival:**
   - Appends all events locally to daily NDJSON files (`logs/irc-YYYY-MM-DD.ndjson`).
   - When `ARCHIVE_TO_DRIVE=true`, a background task flushes closed daily snapshots to Google Drive on `ARCHIVE_FLUSH_INTERVAL_SEC` intervals in an isolated thread without stalling the event loop.

5. **Graceful Shutdown:**
   - Intercepts `SIGINT` and `SIGTERM` signals (compatible with Windows and Linux).
   - Drains the outbound send queue, performs a final flush of buffered inbound events to `/ingest`, and cleanly sends `QUIT :Bouncer disconnecting`.

---

## Configuration

Settings can be specified via environment variables or a `.env` file in the working directory (copy from `.env.example`).

| Variable | Default | Description |
|---|---|---|
| `IRC_SERVER` | `irc.libera.chat` | IRC server hostname |
| `IRC_PORT` | `6697` | Port (default 6697 for TLS) |
| `IRC_TLS` | `true` | Enable TLS (`true`/`false`) |
| `IRC_NICK` | `bouncer_bot` | IRC bot nickname |
| `IRC_USER` | `bouncer` | IRC ident/username |
| `IRC_REALNAME` | `IRC Bouncer Daemon` | IRC real name / GECOS |
| `IRC_SASL_USER` | `None` | Optional SASL PLAIN username |
| `IRC_SASL_PASS` | `None` | Optional SASL PLAIN password |
| `IRC_CHANNELS` | `#test` | Comma-separated list of channels |
| `BOUNCER_API_BASE` | `https://casuconsulto.click/api/bouncer` | Vercel API endpoint |
| `BOUNCER_API_TOKEN` | `""` | Shared Bearer token for authentication |
| `BIDIPOQO_API_BASE` | `https://api.casuconsulto.click/bidipoqo/api/bidipoqo` | bidipoqo API base for the `/ai` command |
| `BIDIPOQO_SUBMIT_TOKEN` | `None` | Machine bearer for bidipoqo submit + status polling (`/ai`); unset = `/ai` submit fails and the failure is posted in channel |
| `INGEST_FLUSH_MS` | `300` | Inbound batch flush interval (ms) |
| `OUTBOX_POLL_MS` | `300` | Fallback outbox poll interval (ms) when the relay does not hold long-polls; idle backoff to 2500ms after 180s without chat activity |
| `MAX_HISTORY_PER_CHAN` | `500` | Ingest history ceiling per channel |
| `MAX_INGEST_BUFFER_SIZE`| `5000` | Hard cap on in-memory retry buffer |
| `IRC_SEND_DELAY_MS` | `700` | Minimum delay between outbound IRC lines |
| `BURST_DETECTION_ENABLED` | `true` | Enable burst buffering and ANSI art detection |
| `BURST_WINDOW_SEC` | `1.5` | Inactivity window (seconds) to seal and classify a burst |
| `BURST_MAX_SIZE` | `100` | Maximum messages in a single burst before auto-flushing |
| `ART_MODEL_SHADOW_ENABLED` | `true` | Score bursts with the shadow art model and log disagreements; never affects emitted events |
| `ART_MODEL_SHADOW_LOG_PATH` | `logs/art-model-shadow.ndjson` | Shadow verdict JSONL log path |
| `ART_MODEL_SHADOW_MAX_BYTES` | `10485760` | Shadow log rotation cap (one `.1` generation kept) |
| `ARCHIVE_TO_DRIVE` | `false` | Enable Google Drive cold archival |
| `ARCHIVE_FLUSH_INTERVAL_SEC` | `3600` | Cold archival flush interval |
| `LOG_DIR` | `logs` | Directory for local daily NDJSON files |
| `DRIVE_FOLDER_ID` | `None` | Target Google Drive folder ID |

---

## Windows Desktop & Autorun Setup (No WSL Required)

You do **not** need WSL or an open terminal to run `irc-bouncer`.

### One-Click Controls (Double-Click in Windows Explorer)
- **`install-autorun.bat`** (or `install-irc-bouncer-autorun.bat` in the workspace root):
  Registers a silent Windows Startup shortcut. Once installed, `irc-bouncer` starts automatically every time you log on or turn on your laptop. Also starts it immediately.
- **`start-bouncer.bat`** (or `start-irc-bouncer.bat`):
  Launches the bouncer silently in the background via `pythonw.exe` (no black console window staying open).
- **`status-bouncer.bat`** (or `status-irc-bouncer.bat`):
  Checks if the daemon is currently running (shows PID, memory, uptime) and prints the last 15 lines of `logs\bouncer-daemon.log`.
- **`stop-bouncer.bat`** (or `stop-irc-bouncer.bat`):
  Gracefully terminates the background daemon.
- **`uninstall-autorun.bat`**:
  Removes the Windows Startup shortcut and stops the daemon.

---

## Quickstart

### 1. Configure `.env`
```bash
cp .env.example .env
# Edit .env with your credentials and channel list
```

### 2. Run the Daemon
```bash
python main.py
```

Or pass command-line overrides:
```bash
python main.py --server irc.libera.chat --port 6697 --nick casu_bouncer --channels "#casuconsulto,#bots" --verbose
```

### 3. Run Tests
The test suite utilizes mocked IRC server sockets and mocked HTTP layers with 100% standard library `unittest`:
```bash
python -m unittest discover -s tests -p "test_*.py" -v
```

---

## Archive (scrollback + search)

The daemon appends every enriched event to `logs/irc-YYYY-MM-DD.ndjson`
(flush + fsync per batch — that log is the source of truth). The KV hot
window only keeps 500 messages/channel, so `bouncer/archive_index.py`
builds a queryable SQLite copy at `archive/archive.db` (WAL, FTS5 when
the local sqlite build has it, LIKE fallback otherwise; not in git).

`archive_service.py` (systemd unit `deploy/archive.service`, user `oz`,
127.0.0.1:8014, token in `archive.env` as `ARCHIVE_TOKEN`, mode 600)
tails the logs every 5s (per-file byte offsets in the db make re-scans
nearly free; partial trailing lines are picked up next scan) and serves,
all behind `Authorization: Bearer <ARCHIVE_TOKEN>`:

- `GET /archive/history?channel=<chan>&before_ts=<float>&limit=<n<=200>`
  → `{ok, messages:[{id,ts,channel,nick,text,type,prefix,echo,is_art,
  burst_count,art_lines}]` ascending ts, strictly before `before_ts`
  (omit for latest), `has_more}`. Channel match is case-insensitive exact.
- `GET /archive/search?q=<text>&channel=<optional>&limit=<n<=100>&before_ts=<float>`
  → `{ok, results:[same shape, newest first], has_more}` (FTS5 prefix
  terms ANDed, safely quoted; LIKE fallback).
- `GET /archive/health` → `{ok, count, oldest_ts, newest_ts, fts5}`.

Art summaries in the archive: `art_lines` holds the collapsed raw lines
(same caps as ingest), `burst_count` the true count. Importing a summary
that carries `art_ids` deletes those raw rows from the SQLite index only
— the NDJSON log keeps them — so history shows the collapsed block, not
the flood plus its summary. Search matches the summary text as before
and also terms inside `art_lines`, so words in the art stay findable.
Summaries imported before `art_lines` existed return `art_lines: null`
(their `is_art`/`burst_count` are backfilled from the stored raw event
when the db migrates; the lines themselves are not reconstructed — the
raw flood rows from before this change remain in the index as-is). The
`is_art`/`burst_count`/`art_lines` columns are added in place on connect
(`ALTER TABLE ADD COLUMN`), so an existing `archive.db` migrates without
a rebuild and old code can still read it.

Public route: `https://cloud.casuconsulto.click/archive/*` (caddy →
127.0.0.1:8014). Note `api.casuconsulto.click` is the EC2 box, not this
one, so the archive does not live under it.

One-off imports: `python3 tools/import_archive.py` (all logs,
incremental). KV backfill exports (hub KV shape, ts in ms):
`python3 tools/import_archive.py --kv kv-export.jsonl` — full scan with
secondary dedup on (channel, ms-rounded ts, nick, type, +text for
non-system types), since KV ids/text don't always match the NDJSON
original (system-event text is synthesized in KV).

## KV stale-key prune

KV is the hot window only (500 messages/conversation); the archive
above is the safety net for old convo, so a conversation nobody has
in the ui and that has gone quiet can leave KV without losing
history. Policy (dec 11, 2026): a conversation is a prune candidate
iff it is **not** in `bouncer:ui-channels` (DMs land there too, so
they are protected the same way; `#tcpdirect` unconditionally) **and**
its newest stored message is older than 30 days, or its list is
empty. The decision + deletion live hub-side in
`POST /api/bouncer/prune` (daemon bearer only, `dry_run` defaults
true, live deletes `bouncer:msgs:<chan>` + `bouncer:users:<chan>`,
oldest first, cap 50/run).

This box just calls it weekly: `tools/prune_kv.py` (token from the
daemon `.env`, never logged) under `bouncer-prune.timer`
(`deploy/bouncer-prune.{service,timer}`, Mondays ~04:30 UTC +
jitter, results in `journalctl -u bouncer-prune`). It runs
**dry-run only** until oz flips it after reading the candidate
logs: add `--live` to the installed unit ExecStart
(`/etc/systemd/system/bouncer-prune.service`, source in `deploy/`),
`systemctl daemon-reload`, done. Tests: `tests/test_prune_kv.py`.

## License

This project is licensed under the **WTFPL** (Do What The Fuck You Want To Public License) - see the [LICENSE](LICENSE) file for details.

