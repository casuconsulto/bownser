# bownser

[![License: WTFPL](https://img.shields.io/badge/License-WTFPL-brightgreen.svg)](LICENSE)

an irc bouncer: a daemon that holds your irc connection open around
the clock — staying in your channels, logging everything — so you can
read and reply from a web client whenever you show up, instead of
only while a chat program happens to be running. bownser serves oz's
casuconsulto.click setup: the web client is **hardchats**, and the
bouncer is multi-user, including a first-class identity for tacitus,
oz's ai collaborator, who sits in channels under its own nick.

## what it does

- **persistent connection** — tls + SASL auth, keepalive, channel
  auto-join, reconnect with exponential backoff. in production the
  daemon splits into a *holder* (owns the irc sockets, restarts
  rarely) and a *brain* (everything else), so upgrading the brain
  never drops your presence from the network.
- **ingest + outbox** — incoming traffic is batched to the web api
  (`POST /ingest`); messages you send in the web client queue in a
  persistent outbox the daemon long-polls (`GET /outbox?wait=25`),
  paces to avoid irc flood limits, sanitizes against command
  injection, and acks after sending. unsent messages survive daemon
  restarts and redeliver.
- **its own api + pubsub** — the go daemon serves an authenticated
  http/websocket api (channel/user lists, history, search, send,
  typing, passkey login, a layout state store) that hardchats and
  other clients consume; every endpoint requires auth, including the
  websocket. see `go/API.md`.
- **ansi-art collapsing** — rapid bursts of block/color art are
  detected and collapsed into a single expandable summary line in the
  web ui, raw lines preserved underneath. a small shadow classifier
  scores bursts beside the rules and logs disagreements for review;
  it decides nothing user-visible.
- **archive** — every event is appended to daily NDJSON logs (the
  source of truth) and indexed into sqlite for scrollback + full-text
  search, served behind a bearer token.
- **slash commands** consumed by the daemon, never sent as chat:
  `/np` posts the now-playing line from la.playa (oz's music player);
  `/ai <prompt>` asks the agent system a question and posts the
  answer back in-channel, signed `-- tacitus`.

## how it works

two implementations live here. the original is python 3.11+,
standard library only (`main.py` + `bouncer/`). the current one is a
faithful go port (`go/`, spec in `go/SPEC.md`) that has since grown
the api, pubsub, multi-user model, and holder/brain split; it is what
runs in production, on a small server behind a reverse proxy, with
hardchats as the web frontend. the python daemon remains runnable
and is the reference the port was checked against.

the browser never talks to irc directly:

```
irc network <--tls/sasl--> bownser daemon <--https--> api/relay <--https--> hardchats (browser)
                                |
                                +-- daily NDJSON logs -> sqlite archive (scrollback/search)
```

## structure

- `go/cmd/bownser/` — the go binary: `run` (daemon), `holder`,
  `api`, `version` subcommands.
- `go/internal/` — daemon, irc client, api server, archive, burst/art
  detection, outbox + state stores, send queue.
- `go/SPEC.md`, `go/API.md`, `go/SESSIONS.md` — design spec, api
  contract, holder/brain session design.
- `main.py`, `bouncer/` — the original python daemon.
- `web/` — hardchats web client + serverless api routes
  (`web/README.md` has its setup).
- `archive-js/` — standalone archive http service over the NDJSON
  logs (bun; `archive_service.py` + `bouncer/archive_index.py` +
  `bouncer/predicate.py` kept as rollback, same sqlite schema).
- `deploy/` — systemd units (go daemon, holder, brain, archive,
  prune timer).
- `tools/` — archive import, kv prune, art-model training.
- `tests/` — python test suite; go tests live beside the go code.
- `STATUS.md` — current production state. `docs/history.md` — the
  detailed pre-port documentation.

## run / use

configure first: copy `.env.example` to `.env` and set your irc
server, nick, channels, and api base/token. the daemon reads `.env`
itself.

go daemon (current):

```sh
cd go && go build -o ../bownser ./cmd/bownser && cd ..
./bownser run            # refuses a production api base from a terminal
                         # unless --allow-prod-api; systemd runs are fine
./bownser version
```

python daemon (original, zero dependencies):

```sh
python3 main.py
python3 main.py --server irc.libera.chat --port 6697 --nick my_bouncer --channels "#chan1,#chan2" --verbose
```

windows autorun helpers (`install-autorun.bat`, `start-bouncer.bat`,
`status-bouncer.bat`, `stop-bouncer.bat`) run the python daemon
silently at logon, no terminal needed.

tests:

```sh
python3 -m unittest discover -s tests -p "test_*.py" -v
cd go && go test ./...
```

## configuration

environment variables or `.env` in the working directory; see
`.env.example` for the full list. the essentials:

| variable | default | what it does |
|---|---|---|
| `IRC_SERVER` / `IRC_PORT` / `IRC_TLS` | `irc.libera.chat` / `6697` / on for 6697 | irc network connection |
| `IRC_NICK` / `IRC_USER` / `IRC_REALNAME` | `bouncer_bot` / `bouncer_bot` / `IRC Bouncer Daemon` | identity on the network |
| `IRC_SASL_USER` / `IRC_SASL_PASS` | unset | SASL PLAIN credentials (optional) |
| `IRC_CHANNELS` | `#test` | comma-separated channels to join |
| `BOUNCER_API_BASE` | `https://hardchats.casuconsulto.click/api/bouncer` | web api the daemon syncs with |
| `BOUNCER_API_TOKEN` | empty | shared bearer token for that api |
| `IRC_SEND_DELAY_MS` | `700` | pacing between outbound irc lines |
| `BURST_DETECTION_ENABLED` | `true` | ansi-art burst collapsing |
| `LOG_DIR` | `logs` | daily NDJSON archive logs |
| `BOWNSER_API_LISTEN` | unset (api subcommand defaults `127.0.0.1:8015`) | go api listen address |
| `BOWNSER_HOLDER_SOCKET` | unset | holder/brain unix socket (split deployment) |

## status / notes

production runs the go daemon with the holder/brain split; exact
versions and deploy state are in `STATUS.md`, which is kept current
in a way this readme deliberately is not. messenger and matrix
backends are designed-for next steps (`go/SPEC.md`), not built yet —
today this is an irc bouncer with room to grow, and the conversation
ids in the api are already namespaced for other networks.

history/design notes: [docs/history.md](docs/history.md).

## license

WTFPL — see [LICENSE](LICENSE).

## glossary

| term | meaning |
|---|---|
| casuconsulto | the org that owns these projects (and its domain) |
| oz | the maintainer |
| tacitus | the maintainer's AI agent |
| la.* | modules of the local agent (the program on the maintainer's own machine) |
