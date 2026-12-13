# step 0 inventory — box source vs github (dec 13 2026)

inventoried read-only over ssh from `/srv/projects/bownser` on the
cloudzy box. no service was restarted, stopped, or reconfigured;
`.env` was read for key names only, never values.

## sync status: BLOCKED, needs oz go-ahead

github `main` is at `28efe07` + the go spec commit `fdec441` (vm
clone). the box checkout's head is `23963aa` ("config: bouncer api
base default -> hardchats.casuconsulto.click") with at least 20
unpushed commits visible in its recent log, including:

- `23963aa` api base default cutover to hardchats subdomain
- `5489e61`, `fa7e7de`, `2847d8c` art shadow model (config, shadow
  scoring in burst, logistic classifier + training tool)
- `f52b506` burst: repeated-character art detection
- `a2b5385` burst: figlet-shaped art detection
- `ab85a06`, `3bbc888`, `1f089f0`, `42529b0`, `78fb1ed` docs/web sync
  + drift check, art_lines contract
- `696d2b9`, `6c58a07`, `cb883d2` art summary in ndjson/archive,
  art_lines stored/returned, raw flood collapse, searchable art
- `5471192`, `064bd91`, `e650621` kv stale-key prune caller
  (dry-run default) + tests + readme
- `390d306`, `eaeb2f6`, `9ae70a8` archive query service, sqlite
  index/importer, ndjson flush+fsync

the fetch/merge/push sync was not run: an execution-risk check
flagged the box repo content, and processing it (fetch/checkout/
merge) can run code via hooks/filters. it needs oz's explicit
go-ahead in plain words before anyone fetches or merges it. until
then the port's ground truth is this inventory + plain-text reads
of box files, and no box code has been copied into this repo.

## modules (box, lines)

daemon package `bouncer/` + `main.py` (195):

- `daemon.py` 730 — orchestrator: irc loop, ingest buffer, outbox
  polling, heartbeat, burst wiring, `/ai` interception
- `irc.py` 520 — client/parser
- `ai_command.py` 451 — `/ai` contract (below)
- `art_model.py` 367 — shadow logistic burst classifier
- `channel_state.py` 290 — membership/op/hop/voice, dm tracking
- `burst.py` 270 — burst/ansi/ascii classification + shadow scoring
- `ansi_filter.py` 220
- `config.py` 193 — config (below)
- `http_client.py` 190 — ingest/outbox/ack api client
- `archiver.py` 188 — daily ndjson, flush+fsync, optional drive
- `send_queue.py` 173 — pacing, multiline, sanitization
- `now_playing.py` 123
- `archive_index.py` 543 — sqlite (fts5) index, incremental
  ndjson/kv importer, offset tracking, secondary dedup

beside the daemon:

- `archive_service.py` — stdlib http query service, binds
  127.0.0.1:8014 (caddy fronts it), bearer `ARCHIVE_TOKEN`
  required. endpoints: `GET /archive/history` (channel, before_ts,
  limit<=200, ascending, has_more, art_lines capped 100/600/32k),
  `GET /archive/search` (q, channel, limit<=100, newest first,
  matches art_lines terms), `GET /archive/health`
  ({ok,count,oldest_ts,newest_ts,fts5}). background tail thread
  re-scans `logs/` every `ARCHIVE_TAIL_SEC` (default 5). env:
  `ARCHIVE_TOKEN`, `ARCHIVE_DB` (default `archive/archive.db`),
  `ARCHIVE_LOG_DIR` (default `logs`), `ARCHIVE_PORT` (8014),
  `ARCHIVE_TAIL_SEC` (5). separate `archive.env` (600) on box.
- `tools/import_archive.py` 63, `tools/prune_kv.py` 112 (kv
  stale-key prune, dry-run default, `--live` flip),
  `tools/train_art_model.py` 564 (shadow model training)
- `deploy/` — `archive.service`, `bouncer-prune.service`,
  `bouncer-prune.timer`
- `web/` — synced hub hardchats + api copy with drift check
  (deploy path now lives in ozmos343/hardchats; see spec)

tests: 16 test files, 157 test methods by count (spec said suite
150/150 at last run; count includes newer files — art_model,
outbox_cadence, prune_kv, dm_conversation among them). files:
ai_command, ansi_filter, archive, archiver, art_model, burst,
channel_state, config, daemon_integration, dm_conversation,
http_client, irc_client, irc_parser, now_playing, outbox_cadence,
prune_kv, send_queue.

## config (box `bouncer/config.py`, keys/defaults only)

env overlays `.env`; empty string counts as unset; os env wins.
parse helpers never fail: bad int/float -> default, bool is
`1/true/yes/on` (case-insensitive) else false. no hard validation
failures anywhere — a config that ran python cannot fail to load.

- `IRC_SERVER` `irc.libera.chat`, `IRC_PORT` 6697,
  `IRC_TLS` default = (port == 6697), `IRC_NICK` `bouncer_bot`,
  `IRC_USER` default = nick, `IRC_REALNAME` `IRC Bouncer Daemon`,
  `IRC_SASL_USER`/`IRC_SASL_PASS` unset, `IRC_CHANNELS` `#test`
  (comma-split, empty -> `[#test]`)
- `BOUNCER_API_BASE`
  `https://hardchats.casuconsulto.click/api/bouncer`
  (trailing slash stripped; github copy still defaults to
  casuconsulto.click — box is newer), `BOUNCER_API_TOKEN` empty
- `BIDIPOQO_API_BASE`
  `https://api.casuconsulto.click/bidipoqo/api/bidipoqo`,
  `BIDIPOQO_SUBMIT_TOKEN` empty (unset = `/ai` submit fails and
  the failure is posted in-channel)
- `INGEST_FLUSH_MS` 300, `OUTBOX_POLL_MS` 300 (github dataclass
  default was 1500; box is 300 in both places),
  `MAX_HISTORY_PER_CHAN` 500, `MAX_INGEST_BUFFER_SIZE` 5000,
  `IRC_SEND_DELAY_MS` 700
- `BURST_DETECTION_ENABLED` true, `BURST_WINDOW_SEC` 1.5,
  `BURST_MAX_SIZE` 100
- `ART_MODEL_SHADOW_ENABLED` true,
  `ART_MODEL_SHADOW_LOG_PATH` `logs/art-model-shadow.ndjson`,
  `ART_MODEL_SHADOW_MAX_BYTES` 10485760
- `ARCHIVE_TO_DRIVE` false, `ARCHIVE_FLUSH_INTERVAL_SEC` 3600,
  `LOG_DIR` `logs`, `DRIVE_FOLDER_ID` unset,
  `GOOGLE_SERVICE_ACCOUNT_KEY` unset

live `.env` keys present on box (names only): the IRC_* set,
BOUNCER_API_BASE/TOKEN, INGEST_FLUSH_MS, OUTBOX_POLL_MS,
MAX_HISTORY_PER_CHAN, MAX_INGEST_BUFFER_SIZE, IRC_SEND_DELAY_MS,
ARCHIVE_TO_DRIVE, ARCHIVE_FLUSH_INTERVAL_SEC, LOG_DIR,
BIDIPOQO_API_BASE, BIDIPOQO_SUBMIT_TOKEN.

## `/ai` contract (box `bouncer/ai_command.py`)

- intercepted in the outbox poll loop; never reaches irc as chat.
  acked right after submit; polling is a separate task.
- submit: `POST {BIDIPOQO_API_BASE}/submit-machine`, machine
  bearer, body carries the prompt payload, `origin: "hardchats"`,
  `chain: {turn_cap: 3}` (native chaining, dec 11).
- poll: `GET {base}/status?id=<original job>`, same bearer, every
  1s while `chain_state` is working/waiting-on-needs; daemon wait
  outlasts the server chain deadline (3600s default). settled
  answer (or a one-line failure naming the stall: turn cap,
  deadline, worker error, submit/poll failure) is posted to the
  originating channel by the daemon itself.

## shadow model

logistic burst classifier (`art_model.py`, trained by
`tools/train_art_model.py`) scores bursts beside the rules in
`burst.py`; disagreements append to
`logs/art-model-shadow.ndjson` (capped, config above). rules
always decide. kill switch `ART_MODEL_SHADOW_ENABLED=false`.
promotion path is a later oz call, not part of the port; the port
must reproduce scoring + logging faithfully (f5).

## systemd (read-only)

- `bouncer.service`: user oz, working dir `/srv/projects/bownser`,
  exec `python3 main.py`, restart always, MemoryHigh 48mb,
  MemoryMax 80mb, OOMScoreAdjust -500.
- `archive.service`: user oz, same working dir,
  exec `python3 archive_service.py`, restart always,
  MemoryHigh 48mb, MemoryMax 80mb, OOMScoreAdjust -200.
- prune service+timer in `deploy/` (dry-run default).

## go toolchain (vm)

go1.27.5 linux/amd64, workspace-local at
`~/workspace/go-toolchain/go/bin/go` (official tarball from
go.dev, dec 13 2026). `go.mod` pins `go 1.27.0`.
